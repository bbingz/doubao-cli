package bootstrap

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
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
	if _, err := ParseURLs("http://bootstrap.example.com/manifest.json"); err == nil {
		t.Fatal("plain HTTP bootstrap URL accepted")
	}
	if got, err := ParseURLs("http://127.0.0.1:8080/manifest.json"); err != nil || len(got) != 1 {
		t.Fatalf("loopback HTTP bootstrap URL rejected: %v %v", got, err)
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
	if err := m.applyManifest(body, `"etag-2"`, "", "https://bootstrap.example.com/manifest.json"); err != nil {
		t.Fatalf("applyManifest: %v", err)
	}
	// interval_seconds (28800 = 8h) from the manifest overrides the configured default.
	if m.lastVer != 2 || m.interval != 8*time.Hour {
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
	if err := json.Unmarshal(data, &c); err != nil || c.Version != 2 || len(c.Endpoints) != 2 || c.ETag != `"etag-2"` || c.IntervalSeconds != 28800 {
		t.Fatalf("cache = %+v, err=%v", c, err)
	}
	// Version rollback must be rejected.
	if err := m.applyManifest([]byte(`{"version":1,"endpoints":["https://old.example.com"]}`), "", "", "x"); err == nil {
		t.Fatal("version rollback accepted")
	}
	if got := endpointpool.Default().Endpoints(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("rollback changed pool: %v", got)
	}
	// Empty dynamic list clears dynamic entries but keeps static.
	if err := m.applyManifest([]byte(`{"version":3,"endpoints":[]}`), "", "", "x"); err != nil {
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

func freshStaticPool(t *testing.T) {
	t.Helper()
	oldEndpoint := pkg_flags.GlobalConfig.Endpoint
	pkg_flags.GlobalConfig.Endpoint = "https://static.example.com"
	t.Cleanup(func() { pkg_flags.GlobalConfig.Endpoint = oldEndpoint })
	if err := endpointpool.Init("https://static.example.com"); err != nil {
		t.Fatal(err)
	}
}

func TestParsePublicKeyForms(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	forms := []string{
		hex.EncodeToString(pub),
		base64.StdEncoding.EncodeToString(pub),
		base64.RawStdEncoding.EncodeToString(pub),
		base64.URLEncoding.EncodeToString(pub),
		base64.RawURLEncoding.EncodeToString(pub),
	}
	for _, raw := range forms {
		got, err := ParsePublicKey(raw)
		if err != nil || !got.Equal(pub) {
			t.Fatalf("ParsePublicKey(%q) = %v, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"", "abc", strings.Repeat("00", 31), "not-base64!!"} {
		if _, err := ParsePublicKey(raw); err == nil {
			t.Fatalf("ParsePublicKey(%q) accepted", raw)
		}
	}
}

func TestApplyManifestSignaturePolicy(t *testing.T) {
	freshStaticPool(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"version":1,"expires_at":"2099-01-01T00:00:00Z","endpoints":["https://dynamic.example.com"]}`)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, body))
	dir := t.TempDir()
	m := &Manager{cfg: Config{CachePath: filepath.Join(dir, "cache.json")}, interval: 12 * time.Hour, pubKey: pub}

	// Unsigned, malformed and tampered manifests are rejected before touching the pool.
	for name, tc := range map[string]struct {
		body []byte
		sig  string
	}{
		"missing":  {body, ""},
		"garbage":  {body, "not-base64!!"},
		"wrong":    {body, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte("other")))},
		"tampered": {append(append([]byte{}, body...), ' '), sig},
	} {
		if err := m.applyManifest(tc.body, "", tc.sig, "https://bootstrap.example.com/manifest.json"); err == nil {
			t.Fatalf("%s signature accepted", name)
		}
	}
	if got := endpointpool.Default().Endpoints(); len(got) != 1 || got[0] != "https://static.example.com" {
		t.Fatalf("rejected manifests changed pool: %v", got)
	}

	if err := m.applyManifest(body, `"etag-s"`, sig, "https://bootstrap.example.com/manifest.json"); err != nil {
		t.Fatalf("valid signed manifest rejected: %v", err)
	}
	got := endpointpool.Default().Endpoints()
	if len(got) != 2 || got[1] != "https://dynamic.example.com" {
		t.Fatalf("signed manifest not applied: %v", got)
	}

	// Signed cache reloads only while its stored body still matches the signature.
	freshStaticPool(t)
	m2 := &Manager{cfg: Config{CachePath: filepath.Join(dir, "cache.json")}, interval: 12 * time.Hour, pubKey: pub}
	if err := m2.loadCache(); err != nil {
		t.Fatalf("loadCache signed: %v", err)
	}
	if got := endpointpool.Default().Endpoints(); len(got) != 2 {
		t.Fatalf("signed cache not applied: %v", got)
	}
	data, err := os.ReadFile(m.cfg.CachePath)
	if err != nil {
		t.Fatal(err)
	}
	var c cacheFile
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	c.Body += " "
	tampered, _ := json.MarshalIndent(c, "", "  ")
	if err := os.WriteFile(m.cfg.CachePath, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	freshStaticPool(t)
	m3 := &Manager{cfg: Config{CachePath: filepath.Join(dir, "cache.json")}, interval: 12 * time.Hour, pubKey: pub}
	if err := m3.loadCache(); err == nil {
		t.Fatal("tampered signed cache accepted")
	}
	if got := endpointpool.Default().Endpoints(); len(got) != 1 {
		t.Fatalf("tampered cache changed pool: %v", got)
	}
}

func TestApplyManifestRejectsExpiredOrMalformedExpiry(t *testing.T) {
	freshStaticPool(t)
	m := &Manager{cfg: Config{CachePath: filepath.Join(t.TempDir(), "cache.json")}, interval: 12 * time.Hour}
	for name, body := range map[string]string{
		"expired":   `{"version":1,"expires_at":"2020-01-01T00:00:00Z","endpoints":["https://dynamic.example.com"]}`,
		"malformed": `{"version":1,"expires_at":"tomorrow","endpoints":["https://dynamic.example.com"]}`,
	} {
		if err := m.applyManifest([]byte(body), "", "", "https://bootstrap.example.com/manifest.json"); err == nil {
			t.Fatalf("%s expires_at accepted", name)
		}
	}
	if got := endpointpool.Default().Endpoints(); len(got) != 1 {
		t.Fatalf("rejected manifest changed pool: %v", got)
	}
	if err := m.applyManifest([]byte(`{"version":1,"expires_at":"2099-01-01T00:00:00Z","endpoints":["https://dynamic.example.com"]}`), "", "", "x"); err != nil {
		t.Fatalf("future expires_at rejected: %v", err)
	}
}

func TestApplyManifestIntervalSecondsAppliedAndClamped(t *testing.T) {
	freshStaticPool(t)
	m := &Manager{cfg: Config{CachePath: filepath.Join(t.TempDir(), "cache.json")}, interval: 12 * time.Hour}
	if err := m.applyManifest([]byte(`{"version":1,"interval_seconds":1,"endpoints":["https://a.example.com"]}`), "", "", "x"); err != nil {
		t.Fatal(err)
	}
	if m.interval != MinInterval {
		t.Fatalf("interval_seconds=1 -> %s, want clamped %s", m.interval, MinInterval)
	}
	if err := m.applyManifest([]byte(`{"version":2,"interval_seconds":999999999,"endpoints":["https://a.example.com"]}`), "", "", "x"); err != nil {
		t.Fatal(err)
	}
	if m.interval != MaxInterval {
		t.Fatalf("huge interval_seconds -> %s, want clamped %s", m.interval, MaxInterval)
	}
	if err := m.applyManifest([]byte(`{"version":3,"interval_seconds":1800,"endpoints":["https://a.example.com"]}`), "", "", "x"); err != nil {
		t.Fatal(err)
	}
	if m.interval != 30*time.Minute {
		t.Fatalf("interval_seconds=1800 -> %s, want 30m", m.interval)
	}
	// Values that would overflow time.Duration must clamp, not wrap around.
	if err := m.applyManifest([]byte(`{"version":4,"interval_seconds":2147483647,"endpoints":["https://a.example.com"]}`), "", "", "x"); err != nil {
		t.Fatal(err)
	}
	if m.interval != MaxInterval {
		t.Fatalf("int32-max interval_seconds -> %s, want clamped %s", m.interval, MaxInterval)
	}
	if got, clamped := intervalFromSeconds(int(^uint(0) >> 1)); got != MaxInterval || !clamped {
		t.Fatalf("intervalFromSeconds(maxInt) = %s, %v; want %s, true", got, clamped, MaxInterval)
	}
}

func TestCheckBootstrapRedirectRejectsDowngrade(t *testing.T) {
	cases := []struct {
		raw     string
		wantErr bool
	}{
		{"https://bootstrap.example.com/manifest.json", false},
		{"http://bootstrap.example.com/manifest.json", true},
		{"http://127.0.0.1:8080/manifest.json", false},
		{"http://[::1]:8080/manifest.json", false},
		{"ftp://bootstrap.example.com/manifest.json", true},
	}
	for _, tc := range cases {
		req, err := http.NewRequest(http.MethodGet, tc.raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := checkBootstrapRedirect(req, []*http.Request{{URL: req.URL}})
		if (got != nil) != tc.wantErr {
			t.Fatalf("checkBootstrapRedirect(%s) = %v, wantErr=%v", tc.raw, got, tc.wantErr)
		}
	}
}

func TestLoadCacheRejectsExpiredManifest(t *testing.T) {
	freshStaticPool(t)
	path := filepath.Join(t.TempDir(), "cache.json")
	expired, _ := json.Marshal(cacheFile{Version: 1, ExpiresAt: "2020-01-01T00:00:00Z", Endpoints: []string{"https://dynamic.example.com"}})
	if err := os.WriteFile(path, expired, 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Manager{cfg: Config{CachePath: path}, interval: 12 * time.Hour}
	if err := m.loadCache(); err == nil {
		t.Fatal("expired cached manifest accepted")
	}
	if got := endpointpool.Default().Endpoints(); len(got) != 1 || got[0] != "https://static.example.com" {
		t.Fatalf("expired cache changed pool: %v", got)
	}
}

func TestFetchOnceVerifiesSignatureHeader(t *testing.T) {
	freshStaticPool(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"version":1,"expires_at":"2099-01-01T00:00:00Z","endpoints":["https://dynamic.example.com"]}`)
	var tamper atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := body
		if tamper.Load() {
			payload = append(append([]byte{}, body...), ' ')
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(SignatureHeader, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, body)))
		_, _ = w.Write(payload)
	}))
	defer srv.Close()
	m := &Manager{
		cfg:      Config{URLs: []string{srv.URL}, CachePath: filepath.Join(t.TempDir(), "cache.json"), Interval: 12 * time.Hour},
		client:   srv.Client(),
		interval: 12 * time.Hour,
		pubKey:   pub,
	}
	if err := m.fetchOnce(context.Background()); err != nil {
		t.Fatalf("signed fetch failed: %v", err)
	}
	if got := endpointpool.Default().Endpoints(); len(got) != 2 {
		t.Fatalf("signed manifest not applied: %v", got)
	}
	tamper.Store(true)
	freshStaticPool(t)
	m2 := &Manager{
		cfg:      Config{URLs: []string{srv.URL}, CachePath: filepath.Join(t.TempDir(), "cache2.json"), Interval: 12 * time.Hour},
		client:   srv.Client(),
		interval: 12 * time.Hour,
		pubKey:   pub,
	}
	if err := m2.fetchOnce(context.Background()); err == nil {
		t.Fatal("manifest with signature mismatch accepted")
	}
	if got := endpointpool.Default().Endpoints(); len(got) != 1 {
		t.Fatalf("rejected manifest changed pool: %v", got)
	}
}
