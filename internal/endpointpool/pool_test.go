package endpointpool

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestNewParsesMixedDomainIPAndDeduplicates(t *testing.T) {
	p, err := New("https://panel.example.com, http://1.2.3.4:8080/; 5.6.7.8\nhttps://panel.example.com")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	want := []string{"https://panel.example.com", "http://1.2.3.4:8080", "https://5.6.7.8"}
	if got := p.Endpoints(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Endpoints() = %#v, want %#v", got, want)
	}
}

func TestNewRejectsInvalidEndpoints(t *testing.T) {
	for _, raw := range []string{"", "   ", "ftp://example.com", "https://"} {
		if _, err := New(raw); err == nil {
			t.Fatalf("New(%q) succeeded, want error", raw)
		}
	}
}

func TestRoundRobinAndUnhealthySkipping(t *testing.T) {
	p, err := New("https://a.example,https://b.example,https://c.example")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Pick(); got != "https://a.example" {
		t.Fatalf("first Pick = %q", got)
	}
	p.MarkFailure("https://b.example", errors.New("down"))
	if got, _ := p.Pick(); got != "https://c.example" {
		t.Fatalf("Pick after b failure = %q, want c", got)
	}
	if got, _ := p.Pick(); got != "https://a.example" {
		t.Fatalf("next Pick = %q, want a", got)
	}
	if got, _ := p.Pick(); got != "https://c.example" {
		t.Fatalf("unhealthy b was not skipped, got %q", got)
	}
	p.MarkSuccess("https://b.example", time.Millisecond)
	seen := map[string]bool{}
	for i := 0; i < 3; i++ {
		base, _ := p.Pick()
		seen[base] = true
	}
	if !seen["https://b.example"] {
		t.Fatal("recovered b was not selected again")
	}
}

func TestAllUnhealthyFallsBackAndExclusion(t *testing.T) {
	p, err := New("https://a.example,https://b.example")
	if err != nil {
		t.Fatal(err)
	}
	p.MarkFailure("https://a.example", errors.New("down"))
	p.MarkFailure("https://b.example", errors.New("down"))
	tried := map[string]bool{}
	for i := 0; i < 2; i++ {
		base, ok := p.PickExcluding(tried)
		if !ok {
			t.Fatalf("PickExcluding failed on attempt %d", i)
		}
		tried[base] = true
	}
	if _, ok := p.PickExcluding(tried); ok {
		t.Fatal("PickExcluding returned an endpoint after all were tried")
	}
}

func TestProbeReachability(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","message":"","data":{"version":"v1.7.11","hash":"abc"}}`))
	}))
	defer srv.Close()
	p, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.probe(context.Background(), srv.URL); err != nil {
		t.Fatalf("probe reachable server: %v", err)
	}
	srv.Close()
	if err := p.probe(context.Background(), srv.URL); err == nil {
		t.Fatal("probe closed server succeeded, want error")
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "origin down", http.StatusBadGateway)
	}))
	defer bad.Close()
	if err := p.probe(context.Background(), bad.URL); err == nil {
		t.Fatal("probe 502 server succeeded, want error")
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.invalid/api/version", http.StatusMovedPermanently)
	}))
	defer redirect.Close()
	if err := p.probe(context.Background(), redirect.URL); err != nil {
		t.Fatalf("probe redirecting HTTP relay should be healthy: %v", err)
	}
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		rejected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "not usable", status)
		}))
		if err := p.probe(context.Background(), rejected.URL); err == nil {
			rejected.Close()
			t.Fatalf("probe %d server succeeded, want unhealthy", status)
		}
		rejected.Close()
	}
}

func TestProbeRejectsWrongHostFallback200(t *testing.T) {
	fallback := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<!doctype html><html><body>SPA fallback</body></html>`))
	}))
	defer fallback.Close()

	p, err := New(fallback.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.probe(context.Background(), fallback.URL); err == nil {
		t.Fatal("probe accepted a 200 SPA fallback as a healthy panel endpoint")
	}
}

func TestProbeRejectsUnexpectedJSONPayload(t *testing.T) {
	cases := []string{
		`{"status":"error","message":"not a panel"}`,
		`{"status":"success","message":"","data":{"hash":"abc"}}`,
		`{"status":"success","message":"","data":{"version":""}}`,
	}
	for _, body := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		}))
		p, err := New(srv.URL)
		if err != nil {
			srv.Close()
			t.Fatal(err)
		}
		if err := p.probe(context.Background(), srv.URL); err == nil {
			srv.Close()
			t.Fatalf("probe accepted unexpected payload %q", body)
		}
		srv.Close()
	}
}

func TestContainsReflectsDynamicUpdates(t *testing.T) {
	p, err := New("https://a.example")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Contains("https://a.example") || p.Contains("https://b.example") {
		t.Fatal("Contains mismatch for initial static endpoint")
	}
	p.SetDynamic([]string{"https://b.example"})
	if !p.Contains("https://a.example") {
		t.Fatal("static endpoint was dropped from pool")
	}
	if !p.Contains("https://b.example") {
		t.Fatal("dynamic endpoint missing after SetDynamic")
	}
	p.SetDynamic(nil)
	if p.Contains("https://b.example") {
		t.Fatal("removed dynamic endpoint still reported as present")
	}
	if !p.Contains("https://a.example") {
		t.Fatal("static endpoint lost after clearing dynamic set")
	}
}

func TestSanitizeErrorRedactsCredentials(t *testing.T) {
	cases := []string{
		`Post "https://panel.example.com/api/clients/v2/rpc?token=SECRET123": dial tcp: i/o timeout`,
		`Get "http://user:pass@panel.example.com/api/clients/v2/rpc?token=SECRET123&x=1": refused`,
	}
	for _, raw := range cases {
		got := SanitizeError(errors.New(raw))
		if strings.Contains(got, "SECRET123") || strings.Contains(got, "user:pass") {
			t.Fatalf("SanitizeError leaked credentials: %q", got)
		}
	}
	if got := SanitizeError(errors.New("status code: 503,secret body token=SECRET123")); strings.Contains(got, "SECRET123") {
		t.Fatalf("SanitizeError leaked response body: %q", got)
	}
}

func TestSetDynamicNewEntriesStartUnhealthyUntilProbed(t *testing.T) {
	p, err := New("https://static.example")
	if err != nil {
		t.Fatal(err)
	}
	p.SetDynamic([]string{"https://dyn.example"})
	snap := p.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("snapshot entries = %d, want 2", len(snap))
	}
	if !snap[0].Healthy || snap[1].Healthy {
		t.Fatalf("after SetDynamic static healthy=%v dynamic healthy=%v, want true/false", snap[0].Healthy, snap[1].Healthy)
	}
	// Even when the round-robin cursor points at the new dynamic entry, Pick
	// must prefer the already-healthy static endpoint.
	p.next = 1
	if got, _ := p.Pick(); got != "https://static.example" {
		t.Fatalf("Pick = %q, want healthy static endpoint while dynamic is unprobed", got)
	}
	// A successful probe promotes it, and later refreshes keep that state.
	p.MarkSuccess("https://dyn.example", time.Millisecond)
	if snap := p.Snapshot(); !snap[1].Healthy {
		t.Fatalf("dynamic endpoint not healthy after MarkSuccess: %+v", snap[1])
	}
	p.SetDynamic([]string{"https://dyn.example"})
	if snap := p.Snapshot(); !snap[1].Healthy {
		t.Fatalf("refresh reset health of existing dynamic endpoint: %+v", snap[1])
	}
}
