package bootstrap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pkg_flags "github.com/komari-monitor/komari-agent/cmd/flags"
	"github.com/komari-monitor/komari-agent/internal/endpointpool"
)

func TestParseInterval(t *testing.T) {
	cases := map[string]time.Duration{
		"":    12 * time.Hour,
		"8":   8 * time.Hour,
		"8h":  8 * time.Hour,
		"12h": 12 * time.Hour,
		"24h": 24 * time.Hour,
		"30m": 30 * time.Minute,
	}
	for raw, want := range cases {
		got, err := ParseInterval(raw)
		if err != nil || got != want {
			t.Fatalf("ParseInterval(%q) = %s, %v; want %s", raw, got, err, want)
		}
	}
	for _, raw := range []string{"0", "30s", "999h", "nonsense"} {
		if _, err := ParseInterval(raw); err == nil {
			t.Fatalf("ParseInterval(%q) succeeded, want error", raw)
		}
	}
}

func TestParseURLs(t *testing.T) {
	got, err := ParseURLs("panel.example.com/api/bootstrap, https://backup.example.com/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://panel.example.com/api/bootstrap", "https://backup.example.com/manifest.json"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("ParseURLs = %v, want %v", got, want)
	}
	if _, err := ParseURLs("ftp://example.com/x"); err == nil {
		t.Fatal("ftp bootstrap URL accepted")
	}
}

func TestApplyManifestMergeCacheAndRollback(t *testing.T) {
	oldEndpoint := pkg_flags.GlobalConfig.Endpoint
	pkg_flags.GlobalConfig.Endpoint = "https://static.example.com"
	defer func() { pkg_flags.GlobalConfig.Endpoint = oldEndpoint }()
	if err := endpointpool.Init("https://static.example.com"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	m := &Manager{
		cfg:      Config{CachePath: filepath.Join(dir, "cache.json")},
		interval: 12 * time.Hour,
	}
	body := []byte(`{
		"version": 2,
		"issued_at": "2027-01-01T00:00:00Z",
		"expires_at": "2099-01-01T00:00:00Z",
		"interval_seconds": 28800,
		"endpoints": [
			"https://panel.example.com",
			{"url": "http://203.0.113.10:80"},
			"https://panel.example.com"
		]
	}`)
	if err := m.applyManifest(body, `"etag-2"`, "https://bootstrap.example.com/manifest.json"); err != nil {
		t.Fatalf("applyManifest: %v", err)
	}
	if m.lastVer != 2 || m.interval != 12*time.Hour {
		t.Fatalf("manager state version=%d interval=%s", m.lastVer, m.interval)
	}
	got := endpointpool.Default().Endpoints()
	want := []string{"https://static.example.com", "https://panel.example.com", "http://203.0.113.10:80"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("pool endpoints = %v, want %v", got, want)
	}
	data, err := os.ReadFile(m.cfg.CachePath)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	var c cacheFile
	if err := json.Unmarshal(data, &c); err != nil || c.Version != 2 || len(c.Endpoints) != 2 || c.ETag != `"etag-2"` {
		t.Fatalf("cache = %+v, err=%v", c, err)
	}
	// Version rollback must be rejected.
	if err := m.applyManifest([]byte(`{"version":1,"endpoints":["https://old.example.com"]}`), "", "x"); err == nil {
		t.Fatal("version rollback accepted")
	}
	if got := endpointpool.Default().Endpoints(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("rollback changed pool: %v", got)
	}
	// Empty dynamic list clears dynamic entries but keeps static.
	if err := m.applyManifest([]byte(`{"version":3,"endpoints":[]}`), "", "x"); err != nil {
		t.Fatalf("empty manifest: %v", err)
	}
	if got := endpointpool.Default().Endpoints(); len(got) != 1 || got[0] != "https://static.example.com" {
		t.Fatalf("empty manifest pool = %v", got)
	}
}

func TestFetchOnceETagAndCacheReload(t *testing.T) {
	oldEndpoint := pkg_flags.GlobalConfig.Endpoint
	pkg_flags.GlobalConfig.Endpoint = "https://static.example.com"
	defer func() { pkg_flags.GlobalConfig.Endpoint = oldEndpoint }()
	if err := endpointpool.Init("https://static.example.com"); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("If-None-Match") == `"etag-1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-1"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":1,"endpoints":["https://dynamic.example.com"]}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "cache.json")
	m := &Manager{
		cfg:      Config{URLs: []string{srv.URL}, CachePath: cachePath, Interval: 12 * time.Hour},
		client:   srv.Client(),
		interval: 12 * time.Hour,
	}
	ctx := context.Background()
	if err := m.fetchOnce(ctx); err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if err := m.fetchOnce(ctx); err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if hits.Load() != 2 {
		t.Fatalf("server hits = %d, want 2", hits.Load())
	}
	// New manager loads cache before any network fetch.
	if err := endpointpool.Init("https://static.example.com"); err != nil {
		t.Fatal(err)
	}
	m2 := &Manager{cfg: Config{URLs: []string{srv.URL}, CachePath: cachePath, Interval: 12 * time.Hour}, interval: 12 * time.Hour}
	if err := m2.loadCache(); err != nil {
		t.Fatalf("loadCache: %v", err)
	}
	got := endpointpool.Default().Endpoints()
	if len(got) != 2 || got[1] != "https://dynamic.example.com" {
		t.Fatalf("cached pool = %v", got)
	}
}

func TestStartFetchesInBackground(t *testing.T) {
	oldEndpoint := pkg_flags.GlobalConfig.Endpoint
	pkg_flags.GlobalConfig.Endpoint = "https://static.example.com"
	defer func() { pkg_flags.GlobalConfig.Endpoint = oldEndpoint }()
	if err := endpointpool.Init("https://static.example.com"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":1,"endpoints":["https://dynamic.example.com"]}`))
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := Start(ctx, Config{URLs: []string{srv.URL}, Interval: time.Minute, CachePath: filepath.Join(t.TempDir(), "cache.json")}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got := endpointpool.Default().Endpoints()
		if len(got) == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("bootstrap did not apply dynamic endpoint; pool=%v", endpointpool.Default().Endpoints())
}
