// Package endpointpool maintains a list of panel endpoints (domains or IPs)
// with round-robin selection, passive failure marking, and periodic TCP/TLS
// health probes.
package endpointpool

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	pkg_flags "github.com/komari-monitor/komari-agent/cmd/flags"
	"github.com/komari-monitor/komari-agent/dnsresolver"
)

const (
	DefaultProbeInterval = 15 * time.Second
	DefaultProbeTimeout  = 5 * time.Second
	maxProbeBody         = 64 * 1024
)

type entry struct {
	base      string
	static    bool
	healthy   bool
	failures  int
	lastError string
	lastCheck time.Time
	latency   time.Duration
}

// Entry is a read-only snapshot of one endpoint's state.
type Entry struct {
	Base      string
	Healthy   bool
	Failures  int
	LastError string
	LastCheck time.Time
	Latency   time.Duration
}

type Pool struct {
	raw   string
	mu    sync.Mutex
	items []*entry
	next  int

	probeInterval time.Duration
	probeTimeout  time.Duration
	startOnce     sync.Once
}

var (
	defaultMu   sync.Mutex
	defaultPool *Pool
)

// New parses a comma/semicolon/newline-separated endpoint list. Entries may be
// full URLs with a domain or IP host; a bare host/IP defaults to https://.
func New(raw string) (*Pool, error) {
	parts := splitEndpointList(raw)
	if len(parts) == 0 {
		return nil, fmt.Errorf("no endpoints configured")
	}
	p := &Pool{
		raw:           raw,
		probeInterval: DefaultProbeInterval,
		probeTimeout:  DefaultProbeTimeout,
	}
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		normalized, err := Normalize(part)
		if err != nil {
			return nil, err
		}
		if _, ok := seen[normalized]; ok {
			continue
		}
		seen[normalized] = struct{}{}
		p.items = append(p.items, &entry{base: normalized, static: true, healthy: true})
	}
	if len(p.items) == 0 {
		return nil, fmt.Errorf("no endpoints configured")
	}
	return p, nil
}

func splitEndpointList(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		switch r {
		case ',', ';', '\n', '\r', '\t':
			return true
		}
		return false
	})
}

// Normalize validates and canonicalizes one endpoint URL.
func Normalize(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("empty endpoint")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid endpoint %q: %w", raw, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("unsupported endpoint scheme %q in %q", u.Scheme, raw)
	}
	if u.Hostname() == "" {
		return "", fmt.Errorf("endpoint %q has no host", raw)
	}
	if u.User != nil {
		return "", fmt.Errorf("endpoint must not contain userinfo credentials")
	}
	u.Scheme = scheme
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// Init replaces the process-wide default pool from a raw endpoint list.
func Init(raw string) error {
	p, err := New(raw)
	if err != nil {
		return err
	}
	defaultMu.Lock()
	defaultPool = p
	defaultMu.Unlock()
	return nil
}

// InitEmpty initializes an empty default pool for bootstrap-only mode.
func InitEmpty() {
	defaultMu.Lock()
	defaultPool = &Pool{raw: "", probeInterval: DefaultProbeInterval, probeTimeout: DefaultProbeTimeout}
	defaultMu.Unlock()
}

// Default returns the process-wide pool, lazily initialized from
// flags.Endpoint (also keeps tests that assign GlobalConfig.Endpoint working).
func Default() *Pool {
	defaultMu.Lock()
	defer defaultMu.Unlock()
	if defaultPool == nil || defaultPool.raw != pkg_flags.GlobalConfig.Endpoint {
		p, err := New(pkg_flags.GlobalConfig.Endpoint)
		if err != nil {
			// Callers should have validated via Init; keep an empty pool rather
			// than panicking so the normal connect error path can report it.
			p = &Pool{raw: pkg_flags.GlobalConfig.Endpoint, probeInterval: DefaultProbeInterval, probeTimeout: DefaultProbeTimeout}
		}
		defaultPool = p
	}
	return defaultPool
}

// Start launches background health probes. Safe to call multiple times.
func (p *Pool) Start(ctx context.Context) {
	p.startOnce.Do(func() {
		go func() {
			p.probeAll(ctx)
			ticker := time.NewTicker(p.probeInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					p.probeAll(ctx)
				}
			}
		}()
	})
}

func (p *Pool) probeAll(ctx context.Context) {
	bases := p.Endpoints()
	var wg sync.WaitGroup
	for _, base := range bases {
		wg.Add(1)
		go func(base string) {
			defer wg.Done()
			started := time.Now()
			if err := p.probe(ctx, base); err != nil {
				p.MarkFailure(base, err)
				return
			}
			p.MarkSuccess(base, time.Since(started))
		}(base)
	}
	wg.Wait()
}

func (p *Pool) probe(ctx context.Context, base string) error {
	// Probe /api/version without following redirects:
	//   - direct HTTPS panel -> 200
	//   - HTTP:80 relay (only /api/clients* proxied) -> 301 to HTTPS, still reachable
	//   - Cloudflare-proxied origin down -> CF returns 5xx, mark unhealthy
	//   - 4xx (WAF challenge, auth failure, missing route) is not usable either
	//   - wrong-host / SPA fallback 200 is not a usable panel endpoint
	probeCtx, cancel := context.WithTimeout(ctx, p.probeTimeout)
	defer cancel()
	baseClient := dnsresolver.GetHTTPClientWithPreference(p.probeTimeout, pkg_flags.GlobalConfig.PreferIPVersion)
	client := &http.Client{
		Transport: baseClient.Transport,
		Timeout:   p.probeTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(base, "/")+"/api/version", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("HTTP %s", resp.Status)
	}
	// Keep the HTTP:80 relay case working: it redirects /api/version to HTTPS.
	if resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, resp.Body)
		return fmt.Errorf("unexpected probe status %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody+1))
	if err != nil {
		return fmt.Errorf("read probe response: %w", err)
	}
	if len(body) > maxProbeBody {
		return fmt.Errorf("probe response exceeds %d bytes", maxProbeBody)
	}
	var payload struct {
		Status string `json:"status"`
		Data   struct {
			Version string `json:"version"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("probe returned non-JSON response")
	}
	if payload.Status != "success" || payload.Data.Version == "" {
		return fmt.Errorf("probe returned unexpected payload")
	}
	return nil
}

// Endpoints returns the configured base URLs in input order.
// Contains reports whether base (normalized) is currently in the pool.
func (p *Pool) Contains(base string) bool {
	normalized, err := Normalize(base)
	if err != nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, item := range p.items {
		if item.base == normalized {
			return true
		}
	}
	return false
}

func (p *Pool) Endpoints() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.items))
	for _, item := range p.items {
		out = append(out, item.base)
	}
	return out
}

// SetDynamic atomically replaces the dynamic endpoint set while keeping all
// static -e endpoints and preserving health state for unchanged URLs.
func (p *Pool) SetDynamic(bases []string) {
	normalized := make([]string, 0, len(bases))
	seen := make(map[string]struct{}, len(bases))
	for _, raw := range bases {
		base, err := Normalize(raw)
		if err != nil {
			log.Printf("[bootstrap] ignoring invalid endpoint %q: %v", SanitizeText(raw), err)
			continue
		}
		if _, ok := seen[base]; ok {
			continue
		}
		seen[base] = struct{}{}
		normalized = append(normalized, base)
	}
	p.mu.Lock()
	old := make(map[string]*entry, len(p.items))
	static := make([]*entry, 0, len(p.items))
	for _, item := range p.items {
		old[item.base] = item
		if item.static {
			static = append(static, item)
		}
	}
	staticSet := make(map[string]struct{}, len(static))
	for _, item := range static {
		staticSet[item.base] = struct{}{}
	}
	items := append([]*entry{}, static...)
	for _, base := range normalized {
		if _, ok := staticSet[base]; ok {
			continue
		}
		if existing := old[base]; existing != nil {
			existing.static = false
			items = append(items, existing)
			continue
		}
		// A newly announced endpoint stays unhealthy until the background probe
		// (or a successful request) confirms it, so an untested/bad entry is not
		// preferred over already healthy endpoints.
		items = append(items, &entry{base: base, healthy: false})
	}
	oldCount := 0
	for _, item := range p.items {
		if !item.static {
			oldCount++
		}
	}
	p.items = items
	p.next = 0
	p.mu.Unlock()
	log.Printf("[bootstrap] endpoint pool updated: %d static, %d dynamic (was %d dynamic)", len(static), len(items)-len(static), oldCount)
}

func (p *Pool) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.items)
}

// Pick returns the next healthy endpoint in round-robin order, or the next
// endpoint overall when every endpoint is currently marked unhealthy.
func (p *Pool) Pick() (string, bool) {
	return p.PickExcluding(nil)
}

// PickExcluding returns the next endpoint not present in tried, preferring
// healthy entries. Callers mark failures so subsequent retries move on.
func (p *Pool) PickExcluding(tried map[string]bool) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.items)
	if n == 0 {
		return "", false
	}
	for pass := 0; pass < 2; pass++ {
		for i := 0; i < n; i++ {
			idx := (p.next + i) % n
			item := p.items[idx]
			if tried != nil && tried[item.base] {
				continue
			}
			if pass == 0 && !item.healthy {
				continue
			}
			p.next = (idx + 1) % n
			return item.base, true
		}
	}
	return "", false
}

func (p *Pool) findLocked(base string) *entry {
	for _, item := range p.items {
		if item.base == base {
			return item
		}
	}
	return nil
}

var (
	credentialQueryRE = regexp.MustCompile(`(?i)([?&](?:token|authorization|transfer_token|key|access_token)=)[^&\s"']+`)
	urlUserInfoRE     = regexp.MustCompile(`(?i)(https?://)[^/@\s]+@`)
)

// SanitizeText removes credentials commonly carried in request URLs or
// response snippets before they reach logs or endpoint diagnostics.
func SanitizeText(text string) string {
	text = credentialQueryRE.ReplaceAllString(text, "${1}<redacted>")
	text = urlUserInfoRE.ReplaceAllString(text, "${1}<redacted>@")
	if len(text) > 240 {
		text = text[:240] + "..."
	}
	return text
}

// SanitizeError returns a log-safe error string (no URL query token/userinfo,
// no full HTTP response body).
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if idx := strings.Index(msg, "status code:"); idx >= 0 {
		rest := msg[idx+len("status code:"):]
		if comma := strings.Index(rest, ","); comma >= 0 {
			msg = msg[:idx] + "status code:" + rest[:comma]
		}
	}
	return SanitizeText(msg)
}

func (p *Pool) MarkSuccess(base string, latency time.Duration) {
	p.mu.Lock()
	item := p.findLocked(base)
	if item == nil {
		p.mu.Unlock()
		return
	}
	wasHealthy := item.healthy
	item.healthy = true
	item.failures = 0
	item.lastError = ""
	item.lastCheck = time.Now()
	item.latency = latency
	p.mu.Unlock()
	if !wasHealthy {
		log.Printf("[endpoint] %s is healthy again", base)
	}
}

func (p *Pool) MarkFailure(base string, err error) {
	p.mu.Lock()
	item := p.findLocked(base)
	if item == nil {
		p.mu.Unlock()
		return
	}
	wasHealthy := item.healthy
	item.healthy = false
	item.failures++
	item.lastCheck = time.Now()
	if err != nil {
		item.lastError = SanitizeError(err)
	} else {
		item.lastError = "request failed"
	}
	lastErr := item.lastError
	p.mu.Unlock()
	if wasHealthy {
		log.Printf("[endpoint] %s marked unhealthy: %s", base, lastErr)
	}
}

// Snapshot returns a copy of endpoint states for diagnostics/tests.
func (p *Pool) Snapshot() []Entry {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]Entry, 0, len(p.items))
	for _, item := range p.items {
		out = append(out, Entry{
			Base:      item.base,
			Healthy:   item.healthy,
			Failures:  item.failures,
			LastError: item.lastError,
			LastCheck: item.lastCheck,
			Latency:   item.latency,
		})
	}
	return out
}
