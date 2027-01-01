package server

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func okRPCResponse(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"result":{"status":"success"}}`))
}

func TestPostV2RPCFailsOverToHealthyEndpoint(t *testing.T) {
	var badHits, goodHits atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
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
		t.Fatalf("hits bad=%d good=%d, want 1/1", badHits.Load(), goodHits.Load())
	}
}

func TestPostV2RPCRoundRobinsAcrossHealthyEndpoints(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		okRPCResponse(w, r)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		okRPCResponse(w, r)
	}))
	defer b.Close()

	oldEndpoint, oldToken := flags.Endpoint, flags.Token
	flags.Endpoint, flags.Token = a.URL+","+b.URL, "test-token"
	defer func() { flags.Endpoint, flags.Token = oldEndpoint, oldToken }()

	payload := map[string]interface{}{"jsonrpc": "2.0", "method": "agent.pingResult", "params": map[string]interface{}{}}
	for i := 0; i < 2; i++ {
		if err := postV2RPC(payload); err != nil {
			t.Fatalf("postV2RPC #%d: %v", i, err)
		}
	}
	if hitsA.Load() != 1 || hitsB.Load() != 1 {
		t.Fatalf("hits A=%d B=%d, want 1/1 (round-robin)", hitsA.Load(), hitsB.Load())
	}
}

func TestBasicInfoFailsOverFromHangingEndpoint(t *testing.T) {
	var badHits, goodHits atomic.Int32
	done := make(chan struct{})
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		select {
		case <-r.Context().Done():
		case <-done:
		}
	}))
	defer bad.Close()
	defer close(done)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		okRPCResponse(w, r)
	}))
	defer good.Close()

	oldEndpoint, oldToken := flags.Endpoint, flags.Token
	flags.Endpoint, flags.Token = bad.URL+","+good.URL, "test-token"
	defer func() { flags.Endpoint, flags.Token = oldEndpoint, oldToken }()

	started := time.Now()
	if err := tryUploadData(map[string]interface{}{"version": "test"}); err != nil {
		t.Fatalf("tryUploadData: %v", err)
	}
	elapsed := time.Since(started)
	if badHits.Load() != 1 || goodHits.Load() != 1 {
		t.Fatalf("hits bad=%d good=%d, want 1/1", badHits.Load(), goodHits.Load())
	}
	if elapsed > basicInfoAttemptTimeout+3*time.Second {
		t.Fatalf("failover took %s, want bounded near %s", elapsed, basicInfoAttemptTimeout)
	}
}
