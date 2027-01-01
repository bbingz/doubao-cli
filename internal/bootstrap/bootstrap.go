// Package bootstrap implements the periodic, passive endpoint-manifest fetch
// ("OTA-lite"): fetch a JSON list of panel endpoints from a stable URL, merge
// it into endpointpool as dynamic entries, and cache the last good manifest.
package bootstrap

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	pkg_flags "github.com/komari-monitor/komari-agent/cmd/flags"
	"github.com/komari-monitor/komari-agent/dnsresolver"
	"github.com/komari-monitor/komari-agent/internal/brand"
	"github.com/komari-monitor/komari-agent/internal/endpointpool"
)

const (
	DefaultInterval = 12 * time.Hour
	MinInterval     = time.Minute
	MaxInterval     = 7 * 24 * time.Hour
	maxManifestSize = 64 * 1024
	maxEndpoints    = 64
	fetchTimeout    = 15 * time.Second
	// SignatureHeader carries the base64 Ed25519 signature of the exact
	// manifest response body when manifest signing is enabled.
	SignatureHeader = "X-Komari-Signature"
)

// Config describes one bootstrap manager.
type Config struct {
	URLs      []string
	Interval  time.Duration
	CachePath string
	// PubKey is the Ed25519 public key (base64 or hex) used to verify
	// manifests. Empty keeps signature verification optional.
	PubKey string
}

// ParseInterval accepts Go durations ("8h", "12h", "24h", "30m") and bare
// integers as hours ("8" => 8h).
func ParseInterval(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultInterval, nil
	}
	var d time.Duration
	if hours, err := strconv.Atoi(raw); err == nil {
		d = time.Duration(hours) * time.Hour
	} else {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			return 0, fmt.Errorf("invalid bootstrap interval %q: %w", raw, err)
		}
		d = parsed
	}
	if d < MinInterval {
		return 0, fmt.Errorf("bootstrap interval %s is below minimum %s", d, MinInterval)
	}
	if d > MaxInterval {
		return 0, fmt.Errorf("bootstrap interval %s exceeds maximum %s", d, MaxInterval)
	}
	return d, nil
}

// ParseURLs splits and validates comma/semicolon/newline-separated bootstrap URLs.
func ParseURLs(raw string) ([]string, error) {
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', ';', '\n', '\r', '\t':
			return true
		}
		return false
	})
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "://") {
			part = "https://" + part
		}
		u, err := url.Parse(part)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return nil, fmt.Errorf("invalid bootstrap URL %q", part)
		}
		// Manifest URLs are authoritative endpoint input: plain HTTP is only
		// tolerated for loopback test servers.
		if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
			return nil, fmt.Errorf("bootstrap URL %q must use https", part)
		}
		out = append(out, u.String())
	}
	if len(out) == 0 {
		return nil, errors.New("no bootstrap URLs configured")
	}
	return out, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkBootstrapRedirect rejects redirects that would downgrade a manifest
// fetch to plain HTTP before the request is sent to the insecure target.
// Loopback HTTP stays allowed for local test servers.
func checkBootstrapRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if req.URL.Scheme != "https" && !isLoopbackHost(req.URL.Hostname()) {
		return fmt.Errorf("bootstrap redirect to insecure URL %s", endpointpool.SanitizeText(req.URL.String()))
	}
	return nil
}

// ParsePublicKey accepts an Ed25519 public key as 64 hex characters or as
// base64 (standard or URL-safe, padded or not).
func ParsePublicKey(raw string) (ed25519.PublicKey, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("empty public key")
	}
	if len(raw) == ed25519.PublicKeySize*2 {
		if b, err := hex.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(raw); err == nil && len(b) == ed25519.PublicKeySize {
			return ed25519.PublicKey(b), nil
		}
	}
	return nil, errors.New("public key must be an Ed25519 key encoded as base64 or 64 hex characters")
}

type manifest struct {
	Version         int             `json:"version"`
	IssuedAt        string          `json:"issued_at,omitempty"`
	ExpiresAt       string          `json:"expires_at,omitempty"`
	IntervalSeconds int             `json:"interval_seconds,omitempty"`
	Endpoints       json.RawMessage `json:"endpoints"`
}

type cacheFile struct {
	Version         int      `json:"version"`
	IssuedAt        string   `json:"issued_at,omitempty"`
	ExpiresAt       string   `json:"expires_at,omitempty"`
	IntervalSeconds int      `json:"interval_seconds,omitempty"`
	Endpoints       []string `json:"endpoints"`
	ETag            string   `json:"etag,omitempty"`
	FetchedAt       string   `json:"fetched_at,omitempty"`
	Body            string   `json:"body,omitempty"`
	Signature       string   `json:"signature,omitempty"`
}

type Manager struct {
	cfg            Config
	client         *http.Client
	rand           *rand.Rand
	interval       time.Duration
	lastVer        int
	etag           string
	pubKey         ed25519.PublicKey
	warnedUnsigned bool
}

// Start loads the last cached manifest synchronously, then launches the
// periodic fetch loop in the background.
func Start(ctx context.Context, cfg Config) error {
	if len(cfg.URLs) == 0 {
		return errors.New("no bootstrap URLs configured")
	}
	if cfg.Interval == 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.Interval < MinInterval || cfg.Interval > MaxInterval {
		return fmt.Errorf("bootstrap interval %s out of range", cfg.Interval)
	}
	var pubKey ed25519.PublicKey
	if strings.TrimSpace(cfg.PubKey) != "" {
		parsed, err := ParsePublicKey(cfg.PubKey)
		if err != nil {
			return fmt.Errorf("bootstrap public key: %w", err)
		}
		pubKey = parsed
	}
	baseClient := dnsresolver.GetHTTPClientWithPreference(fetchTimeout, pkg_flags.GlobalConfig.PreferIPVersion)
	m := &Manager{
		cfg: cfg,
		client: &http.Client{
			Transport:     baseClient.Transport,
			Timeout:       fetchTimeout,
			CheckRedirect: checkBootstrapRedirect,
		},
		rand:     rand.New(rand.NewSource(time.Now().UnixNano())),
		interval: cfg.Interval,
		pubKey:   pubKey,
	}
	if err := m.loadCache(); err != nil {
		log.Printf("[bootstrap] no usable cache: %v", err)
	}
	go m.loop(ctx)
	return nil
}

func (m *Manager) loop(ctx context.Context) {
	delay := time.Duration(0)
	failures := 0
	for {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
		err := m.fetchOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			failures++
			log.Printf("[bootstrap] fetch failed: %s", endpointpool.SanitizeError(err))
			backoff := time.Minute
			for i := 1; i < failures && backoff < time.Hour; i++ {
				backoff *= 2
			}
			if backoff > time.Hour {
				backoff = time.Hour
			}
			if backoff > m.interval {
				backoff = m.interval
			}
			delay = m.jitter(backoff)
			continue
		}
		failures = 0
		delay = m.jitter(m.interval)
	}
}

func (m *Manager) jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return d
	}
	factor := 0.9 + m.rand.Float64()*0.2
	return time.Duration(float64(d) * factor)
}

func (m *Manager) loadCache() error {
	if m.cfg.CachePath == "" {
		return errors.New("cache path is empty")
	}
	data, err := os.ReadFile(m.cfg.CachePath)
	if err != nil {
		return err
	}
	var c cacheFile
	if err := json.Unmarshal(data, &c); err != nil {
		return fmt.Errorf("parse cache: %w", err)
	}
	if m.pubKey != nil {
		if strings.TrimSpace(c.Signature) == "" || c.Body == "" {
			return errors.New("cached manifest is not signed")
		}
		if err := verifyManifestSignature(m.pubKey, []byte(c.Body), c.Signature); err != nil {
			return fmt.Errorf("cached manifest signature: %w", err)
		}
	}
	if c.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339, c.ExpiresAt)
		if err != nil {
			return fmt.Errorf("cached manifest has invalid expires_at: %w", err)
		}
		if !time.Now().Before(t) {
			return fmt.Errorf("cached manifest expired at %s", c.ExpiresAt)
		}
	}
	if c.Version > 0 && c.Version < m.lastVer {
		return fmt.Errorf("cached version %d is older than current %d", c.Version, m.lastVer)
	}
	endpoints := make([]string, 0, len(c.Endpoints))
	for _, raw := range c.Endpoints {
		base, err := endpointpool.Normalize(raw)
		if err != nil {
			log.Printf("[bootstrap] ignoring invalid cached endpoint %q: %v", endpointpool.SanitizeText(raw), err)
			continue
		}
		endpoints = append(endpoints, base)
	}
	endpointpool.Default().SetDynamic(endpoints)
	m.lastVer = c.Version
	m.etag = c.ETag
	if c.IntervalSeconds > 0 {
		m.interval, _ = intervalFromSeconds(c.IntervalSeconds)
	}
	log.Printf("[bootstrap] loaded %d cached endpoints (version %d) from %s", len(endpoints), c.Version, m.cfg.CachePath)
	return nil
}

func (m *Manager) fetchOnce(ctx context.Context) error {
	var lastErr error
	for _, rawURL := range m.cfg.URLs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		status, body, etag, signature, err := m.fetchURL(ctx, rawURL)
		if err != nil {
			lastErr = err
			log.Printf("[bootstrap] %s failed: %s", endpointpool.SanitizeText(rawURL), endpointpool.SanitizeError(err))
			continue
		}
		if status == http.StatusNotModified {
			log.Printf("[bootstrap] %s not modified (304)", endpointpool.SanitizeText(rawURL))
			return nil
		}
		if err := m.applyManifest(body, etag, signature, rawURL); err != nil {
			lastErr = err
			log.Printf("[bootstrap] %s invalid manifest: %s", endpointpool.SanitizeText(rawURL), endpointpool.SanitizeError(err))
			continue
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("no bootstrap URL succeeded")
	}
	return lastErr
}

func (m *Manager) fetchURL(ctx context.Context, rawURL string) (int, []byte, string, string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, nil, "", "", err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", brand.UserAgent)
	if m.etag != "" {
		req.Header.Set("If-None-Match", m.etag)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, nil, "", "", err
	}
	defer resp.Body.Close()
	// Refuse a redirect that downgrades an HTTPS manifest URL to plain HTTP.
	if resp.Request != nil && resp.Request.URL != nil {
		final := resp.Request.URL
		if final.Scheme != "https" && !isLoopbackHost(final.Hostname()) {
			return 0, nil, "", "", fmt.Errorf("bootstrap redirect to insecure URL %s", endpointpool.SanitizeText(final.String()))
		}
	}
	if resp.StatusCode == http.StatusNotModified {
		return resp.StatusCode, nil, resp.Header.Get("ETag"), "", nil
	}
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return resp.StatusCode, nil, "", "", fmt.Errorf("HTTP %s: %s", resp.Status, endpointpool.SanitizeText(string(snippet)))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestSize+1))
	if err != nil {
		return 0, nil, "", "", err
	}
	if len(data) > maxManifestSize {
		return 0, nil, "", "", fmt.Errorf("manifest exceeds %d bytes", maxManifestSize)
	}
	return resp.StatusCode, data, resp.Header.Get("ETag"), resp.Header.Get(SignatureHeader), nil
}

func decodeSignature(sig string) ([]byte, error) {
	sig = strings.TrimSpace(sig)
	if sig == "" {
		return nil, errors.New("missing signature")
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(sig); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("signature is not valid base64")
}

func verifyManifestSignature(pub ed25519.PublicKey, body []byte, sig string) error {
	raw, err := decodeSignature(sig)
	if err != nil {
		return err
	}
	if len(raw) != ed25519.SignatureSize {
		return fmt.Errorf("signature must be %d bytes, got %d", ed25519.SignatureSize, len(raw))
	}
	if !ed25519.Verify(pub, body, raw) {
		return errors.New("signature verification failed")
	}
	return nil
}

func clampInterval(d time.Duration) time.Duration {
	if d < MinInterval {
		return MinInterval
	}
	if d > MaxInterval {
		return MaxInterval
	}
	return d
}

// intervalFromSeconds converts a manifest/cache interval in seconds to a
// clamped duration without overflowing time.Duration for huge values. The
// boolean reports whether clamping was applied.
func intervalFromSeconds(seconds int) (time.Duration, bool) {
	if seconds <= 0 {
		return 0, false
	}
	if int64(seconds) > int64(MaxInterval/time.Second) {
		return MaxInterval, true
	}
	d := time.Duration(seconds) * time.Second
	clamped := clampInterval(d)
	return clamped, clamped != d
}

func (m *Manager) applyManifest(body []byte, etag, signature, sourceURL string) error {
	if m.pubKey != nil {
		if err := verifyManifestSignature(m.pubKey, body, signature); err != nil {
			return fmt.Errorf("manifest signature: %w", err)
		}
	} else if !m.warnedUnsigned {
		m.warnedUnsigned = true
		log.Printf("[bootstrap] warning: manifest signature not verified (set --bootstrap-pubkey to enforce)")
	}
	var mf manifest
	if err := json.Unmarshal(body, &mf); err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	if mf.Version < m.lastVer {
		return fmt.Errorf("manifest version rollback: got %d, current %d", mf.Version, m.lastVer)
	}
	if mf.ExpiresAt != "" {
		t, err := time.Parse(time.RFC3339, mf.ExpiresAt)
		if err != nil {
			return fmt.Errorf("invalid expires_at %q: %w", mf.ExpiresAt, err)
		}
		if !time.Now().Before(t) {
			return fmt.Errorf("manifest expired at %s", mf.ExpiresAt)
		}
	}
	rawEndpoints, err := parseManifestEndpoints(mf.Endpoints)
	if err != nil {
		return err
	}
	if len(rawEndpoints) > maxEndpoints {
		return fmt.Errorf("manifest has %d endpoints, maximum is %d", len(rawEndpoints), maxEndpoints)
	}
	endpoints := make([]string, 0, len(rawEndpoints))
	seen := make(map[string]struct{}, len(rawEndpoints))
	for _, raw := range rawEndpoints {
		base, err := endpointpool.Normalize(raw)
		if err != nil {
			return fmt.Errorf("invalid endpoint %q: %w", endpointpool.SanitizeText(raw), err)
		}
		if _, ok := seen[base]; ok {
			continue
		}
		seen[base] = struct{}{}
		endpoints = append(endpoints, base)
	}
	if mf.IntervalSeconds > 0 {
		next, clamped := intervalFromSeconds(mf.IntervalSeconds)
		m.interval = next
		if clamped {
			log.Printf("[bootstrap] interval_seconds %d out of range; clamped to %s", mf.IntervalSeconds, m.interval)
		}
	}
	endpointpool.Default().SetDynamic(endpoints)
	m.lastVer = mf.Version
	if etag != "" {
		m.etag = etag
	}
	if err := m.saveCache(cacheFile{
		Version:         mf.Version,
		IssuedAt:        mf.IssuedAt,
		ExpiresAt:       mf.ExpiresAt,
		IntervalSeconds: int(m.interval / time.Second),
		Endpoints:       endpoints,
		ETag:            m.etag,
		FetchedAt:       time.Now().UTC().Format(time.RFC3339),
		Body:            string(body),
		Signature:       signature,
	}); err != nil {
		log.Printf("[bootstrap] warning: could not save cache: %v", err)
	}
	log.Printf("[bootstrap] loaded %d dynamic endpoints (version %d) from %s; next fetch in ~%s", len(endpoints), mf.Version, endpointpool.SanitizeText(sourceURL), m.interval)
	return nil
}

func parseManifestEndpoints(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, errors.New("manifest is missing endpoints")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("endpoints must be an array: %w", err)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		var s string
		if err := json.Unmarshal(item, &s); err == nil {
			out = append(out, s)
			continue
		}
		var obj struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(item, &obj); err != nil || strings.TrimSpace(obj.URL) == "" {
			return nil, errors.New("each endpoint must be a URL string or {\"url\":\"...\"}")
		}
		out = append(out, obj.URL)
	}
	return out, nil
}

func (m *Manager) saveCache(c cacheFile) error {
	if m.cfg.CachePath == "" {
		return errors.New("cache path is empty")
	}
	dir := filepath.Dir(m.cfg.CachePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".endpoints-cache-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, m.cfg.CachePath); err != nil {
		return err
	}
	cleanup = false
	return nil
}
