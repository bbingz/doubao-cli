package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari-agent/internal/endpointpool"
)

const probeOKBody = `{"status":"success","message":"","data":{"version":"v1.7.12","hash":"test"}}`

// poolTestEndpoint is a fake panel endpoint whose WebSocket and /api/version
// behaviour can be flipped at runtime.
type poolTestEndpoint struct {
	srv      *httptest.Server
	serving  atomic.Bool
	wsHits   atomic.Int32
	probeHit atomic.Int32
}

func newPoolTestEndpoint(t *testing.T, serving bool) *poolTestEndpoint {
	t.Helper()
	e := &poolTestEndpoint{}
	e.serving.Store(serving)
	upgrader := websocket.Upgrader{}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/version" {
			e.probeHit.Add(1)
			if !e.serving.Load() {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(probeOKBody))
			return
		}
		e.wsHits.Add(1)
		if !e.serving.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		go func() {
			defer conn.Close()
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					return
				}
			}
		}()
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// setPoolEndpoints points the process-wide pool at the given endpoints for the
// duration of the test.
func setPoolEndpoints(t *testing.T, endpoints ...string) *endpointpool.Pool {
	t.Helper()
	oldEndpoint, oldToken := flags.Endpoint, flags.Token
	flags.Token = "test-token"
	raw := ""
	for i, ep := range endpoints {
		if i > 0 {
			raw += ","
		}
		raw += ep
	}
	flags.Endpoint = raw
	t.Cleanup(func() { flags.Endpoint, flags.Token = oldEndpoint, oldToken })
	return endpointpool.Default()
}

func TestDialWebSocketFromPoolFailsOverToHealthyEndpoint(t *testing.T) {
	bad := newPoolTestEndpoint(t, false)
	good := newPoolTestEndpoint(t, true)
	pool := setPoolEndpoints(t, bad.srv.URL, good.srv.URL)

	attempts := 0
	conn, base, exhausted := dialWebSocketFromPool(pool, 1, 1, &attempts)
	if conn == nil {
		t.Fatalf("dial returned no connection (base=%q exhausted=%v attempts=%d)", base, exhausted, attempts)
	}
	defer conn.Close()

	if base != good.srv.URL {
		t.Fatalf("connected via %q, want %q", base, good.srv.URL)
	}
	if exhausted {
		t.Fatal("exhausted=true after a successful dial, want false")
	}
	if attempts != 0 {
		t.Fatalf("reconnectAttempts=%d, want 0 (no backoff sleep needed)", attempts)
	}
	if got := bad.wsHits.Load(); got != 1 {
		t.Fatalf("failing endpoint ws hits=%d, want 1", got)
	}
	if got := good.wsHits.Load(); got != 1 {
		t.Fatalf("healthy endpoint ws hits=%d, want 1", got)
	}

	snap := pool.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("pool snapshot has %d entries, want 2", len(snap))
	}
	if snap[0].Healthy {
		t.Fatalf("failing endpoint still marked healthy: %+v", snap[0])
	}
	if !snap[1].Healthy {
		t.Fatalf("connected endpoint not marked healthy: %+v", snap[1])
	}
}

func TestDialWebSocketFromPoolRecoversEndpointAfterProbe(t *testing.T) {
	// A is down first, B serves; then B goes away and A comes back.
	a := newPoolTestEndpoint(t, false)
	b := newPoolTestEndpoint(t, true)
	pool := setPoolEndpoints(t, a.srv.URL, b.srv.URL)

	attempts := 0
	conn, base, exhausted := dialWebSocketFromPool(pool, 1, 1, &attempts)
	if conn == nil || exhausted {
		t.Fatalf("first dial failed: base=%q exhausted=%v attempts=%d", base, exhausted, attempts)
	}
	if base != b.srv.URL {
		t.Fatalf("first dial via %q, want %q", base, b.srv.URL)
	}
	conn.Close()

	// B drops off the network; A starts serving again.
	b.serving.Store(false)
	a.serving.Store(true)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool.Start(ctx) // runs an immediate probe round, then ticks

	deadline := time.Now().Add(3 * time.Second)
	for {
		snap := pool.Snapshot()
		if len(snap) == 2 && snap[0].Healthy && !snap[1].Healthy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("probe did not mark recovered endpoint healthy / failed endpoint unhealthy: %+v", snap)
		}
		time.Sleep(20 * time.Millisecond)
	}

	attempts = 0
	conn, base, exhausted = dialWebSocketFromPool(pool, 1, 1, &attempts)
	if conn == nil || exhausted {
		t.Fatalf("dial after recovery failed: base=%q exhausted=%v attempts=%d", base, exhausted, attempts)
	}
	defer conn.Close()
	if base != a.srv.URL {
		t.Fatalf("dial after recovery via %q, want recovered endpoint %q", base, a.srv.URL)
	}
	if got := a.probeHit.Load(); got == 0 {
		t.Fatal("recovered endpoint was never probed")
	}
}

func TestDialWebSocketFromPoolExhaustsWhenAllEndpointsDown(t *testing.T) {
	a := newPoolTestEndpoint(t, false)
	b := newPoolTestEndpoint(t, false)
	pool := setPoolEndpoints(t, a.srv.URL, b.srv.URL)

	attempts := 0
	conn, base, exhausted := dialWebSocketFromPool(pool, 1, 1, &attempts)
	if conn != nil {
		conn.Close()
		t.Fatalf("dial unexpectedly succeeded via %q", base)
	}
	if !exhausted {
		t.Fatal("exhausted=false when every endpoint is down, want true to enter POST fallback")
	}
	if attempts != 1 {
		t.Fatalf("reconnectAttempts=%d, want 1 backoff step", attempts)
	}
	snap := pool.Snapshot()
	for _, entry := range snap {
		if entry.Healthy {
			t.Fatalf("endpoint still marked healthy after failed dial: %+v", entry)
		}
	}
}

// TestRunWebSocketLoopSendsReportsAfterConnect guards the reconnect path: the
// connection returned by dialWebSocketFromPool must land in the outer conn
// variable, otherwise the loop reconnects every tick and never reports.
func TestRunWebSocketLoopSendsReportsAfterConnect(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var got atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			mt, _, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if mt == websocket.TextMessage {
				got.Add(1)
			}
		}
	}))
	defer srv.Close()

	oldEndpoint, oldToken := flags.Endpoint, flags.Token
	oldInterval, oldMaxRetries, oldReconnect := flags.Interval, flags.MaxRetries, flags.ReconnectInterval
	flags.Endpoint, flags.Token = srv.URL, "test-token"
	flags.Interval, flags.MaxRetries, flags.ReconnectInterval = 1, 1, 1
	oldGenerateReport := generateReport
	generateReport = func() []byte { return []byte(`{}`) }
	defer func() {
		flags.Endpoint, flags.Token = oldEndpoint, oldToken
		flags.Interval, flags.MaxRetries, flags.ReconnectInterval = oldInterval, oldMaxRetries, oldReconnect
		generateReport = oldGenerateReport
	}()

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		runWebSocketLoop(stop, nil)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for got.Load() == 0 {
		if time.Now().After(deadline) {
			close(stop)
			<-done
			t.Fatal("no report was sent after the WebSocket connected (conn likely shadowed)")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(stop)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("runWebSocketLoop did not stop after stop was closed")
	}
}
