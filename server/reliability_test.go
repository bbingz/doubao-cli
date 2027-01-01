package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari-agent/internal/endpointpool"
)

func TestPostV2RPCFailsOverOn4xx(t *testing.T) {
	var badHits, goodHits atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		http.Error(w, "blocked by waf", http.StatusForbidden)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		okRPCResponse(w, r)
	}))
	defer good.Close()

	oldEndpoint, oldToken := flags.Endpoint, flags.Token
	flags.Endpoint, flags.Token = bad.URL+","+good.URL, "test-token"
	defer func() { flags.Endpoint, flags.Token = oldEndpoint, oldToken }()

	if err := postV2RPC(map[string]interface{}{"jsonrpc": "2.0", "method": "agent.pingResult", "params": map[string]interface{}{}}); err != nil {
		t.Fatalf("postV2RPC: %v", err)
	}
	if badHits.Load() != 1 || goodHits.Load() != 1 {
		t.Fatalf("hits bad=%d good=%d, want 1/1 (4xx must fail over)", badHits.Load(), goodHits.Load())
	}
}

func TestRunV2PullLoopDoesNotBusySpinOnFastSuccess(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"status":"success","events":[]}}`))
	}))
	defer srv.Close()

	oldEndpoint, oldToken := flags.Endpoint, flags.Token
	flags.Endpoint, flags.Token = srv.URL, "test-token"
	defer func() { flags.Endpoint, flags.Token = oldEndpoint, oldToken }()

	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	runV2PullLoop(ctx, nil)

	if got := hits.Load(); got != 1 {
		t.Fatalf("pull loop made %d requests in 350ms, want 1 (paced by v2PullMinInterval)", got)
	}
}

func TestReconnectDelayBackoffWithJitter(t *testing.T) {
	const maxDelay = 5 * time.Minute
	for attempt := 0; attempt < 10; attempt++ {
		expected := 5 * time.Second
		for i := 0; i < attempt && expected < maxDelay; i++ {
			expected *= 2
		}
		if expected > maxDelay {
			expected = maxDelay
		}
		lo := time.Duration(float64(expected)*0.75) - time.Millisecond
		hi := time.Duration(float64(expected)*1.25) + time.Millisecond
		for i := 0; i < 20; i++ {
			d := reconnectDelay(5, attempt)
			if d < lo || d > hi {
				t.Fatalf("attempt %d delay %s outside [%s, %s]", attempt, d, lo, hi)
			}
		}
	}
	if d := reconnectDelay(0, 0); d <= 0 {
		t.Fatalf("reconnectDelay(0, 0) = %s, want positive", d)
	}
}

func TestWebSocketReadDeadlineDetectsHalfOpenConnection(t *testing.T) {
	oldWait := wsPongWait
	wsPongWait = 150 * time.Millisecond
	defer func() { wsPongWait = oldWait }()

	upgrader := websocket.Upgrader{}
	serverDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		<-serverDone // silent peer: never reads, never sends pong
	}))
	defer func() {
		close(serverDone)
		srv.Close()
	}()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/clients/v2/rpc?token=test"
	conn, err := connectWebSocket(wsURL)
	if err != nil {
		t.Fatalf("connectWebSocket: %v", err)
	}
	defer conn.Close()

	done := make(chan struct{})
	go handleWebSocketMessages(conn, done, nil)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("read loop did not detect a silent/half-open WebSocket")
	}
}

func TestWebSocketPongExtendsReadDeadline(t *testing.T) {
	oldWait := wsPongWait
	wsPongWait = 200 * time.Millisecond
	defer func() { wsPongWait = oldWait }()

	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			// Reading processes control frames and makes gorilla answer pings with pongs.
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/clients/v2/rpc?token=test"
	conn, err := connectWebSocket(wsURL)
	if err != nil {
		t.Fatalf("connectWebSocket: %v", err)
	}
	defer conn.Close()

	done := make(chan struct{})
	go handleWebSocketMessages(conn, done, nil)

	until := time.Now().Add(700 * time.Millisecond)
	for time.Now().Before(until) {
		if err := conn.WriteMessage(websocket.PingMessage, nil); err != nil {
			t.Fatalf("write ping: %v", err)
		}
		time.Sleep(80 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("connection was closed while pongs were still flowing")
	default:
	}

	// Stop pinging: with no pongs the read deadline must fire.
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("read loop did not time out after pongs stopped")
	}
}

func TestSendDownloadStreamRetriesNextEndpoint(t *testing.T) {
	data := []byte("raw download stream")
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var badHits, goodHits atomic.Int32
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				badHits.Add(1)
				http.Error(w, "endpoint unavailable", status)
			}))
			defer bad.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				goodHits.Add(1)
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"received":true}`))
			}))
			defer good.Close()

			preserveAgentConfig(t, bad.URL+","+good.URL)
			path := filepath.Join(t.TempDir(), "source.bin")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			raw, err := sendDownloadStream(map[string]interface{}{
				"transfer_id":    "transfer-id",
				"transfer_token": "relay-token",
				"path":           path,
				"offset":         int64(0),
				"length":         int64(len(data)),
				"file_size":      int64(len(data)),
			})
			if err != nil {
				t.Fatalf("sendDownloadStream: %v", err)
			}
			if !strings.Contains(string(raw), `"sent"`) {
				t.Fatalf("unexpected result: %s", raw)
			}
			if badHits.Load() != 1 || goodHits.Load() != 1 {
				t.Fatalf("hits bad=%d good=%d, want 1/1", badHits.Load(), goodHits.Load())
			}
		})
	}
}

func TestRunV2PullLoopToleratesLongPollWait(t *testing.T) {
	// The panel's POST agent.pull waits up to 25s for events. The pull request
	// must use pullRequestTimeout, not the shorter rpcRequestTimeout, or every
	// idle pull times out and marks the endpoint unhealthy.
	oldRPC, oldPull := rpcRequestTimeout, pullRequestTimeout
	rpcRequestTimeout = 100 * time.Millisecond
	pullRequestTimeout = 2 * time.Second
	defer func() { rpcRequestTimeout, pullRequestTimeout = oldRPC, oldPull }()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		// Longer than rpcRequestTimeout, shorter than pullRequestTimeout.
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"1","result":{"status":"success","events":[]}}`))
	}))
	defer srv.Close()

	oldEndpoint, oldToken := flags.Endpoint, flags.Token
	flags.Endpoint, flags.Token = srv.URL, "test-token"
	defer func() { flags.Endpoint, flags.Token = oldEndpoint, oldToken }()

	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()
	runV2PullLoop(ctx, nil)

	if hits.Load() != 1 {
		t.Fatalf("pull loop made %d requests, want 1", hits.Load())
	}
	snap := endpointpool.Default().Snapshot()
	if len(snap) != 1 || !snap[0].Healthy {
		t.Fatalf("endpoint snapshot = %+v, want healthy after successful long-poll pull", snap)
	}
}
