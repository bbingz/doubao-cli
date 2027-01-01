package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari-agent/dnsresolver"
	"github.com/komari-monitor/komari-agent/internal/endpointpool"
	"github.com/komari-monitor/komari-agent/monitoring"
	v2 "github.com/komari-monitor/komari-agent/protocol/v2"
	"github.com/komari-monitor/komari-agent/terminal"
	"github.com/komari-monitor/komari-agent/utils"
	"github.com/komari-monitor/komari-agent/ws"
)

var (
	// rpcRequestTimeout bounds one POST /api/clients/v2/rpc attempt for small
	// RPCs such as reports.
	rpcRequestTimeout = 20 * time.Second
	// pullRequestTimeout must stay above the panel's 25s POST long-poll wait
	// for agent.pull (allowWait=true); otherwise every idle pull times out and
	// marks the endpoint unhealthy. A shorter caller context still wins.
	pullRequestTimeout = 35 * time.Second
)

var (
	v2AckMu        sync.Mutex
	v2AckEventIDs  []string
	v2SeenEvents   = make(map[string]time.Time)
	terminalDialMu sync.Mutex
	terminalDials  = make(map[string]struct{})
)

const (
	v2SeenEventTTL    = 10 * time.Minute
	v2SeenEventLimit  = 4096
	v2PullMinInterval = time.Second
)

// generateReport is a seam so tests can skip real system-metric collection
// (which can take hundreds of ms to seconds on some platforms); production
// keeps using monitoring.GenerateReport.
var generateReport = monitoring.GenerateReport

// wsPongWait is the read deadline for the v2 WebSocket. The client pings every
// 30s; a pong (or any inbound frame) extends the deadline, so a silently
// dropped NAT/firewall mapping is detected within wsPongWait.
var wsPongWait = 75 * time.Second

// minPositiveInterval 将定时器间隔钳制为至少 1（单位由调用方决定：秒或分钟），
// 避免配置为 0 或负数时 time.NewTicker / time.NewTimer 对非正 Duration panic。
func minPositiveInterval(v int) int {
	if v <= 0 {
		return 1
	}
	return v
}

// reconnectDelay returns exponential backoff with +/-25% jitter for WebSocket
// reconnect attempts, capped at 5 minutes, so a fleet of agents does not
// reconnect in lockstep after a panel or network outage.
func reconnectDelay(baseSeconds, attempt int) time.Duration {
	base := time.Duration(baseSeconds) * time.Second
	if base <= 0 {
		base = time.Second
	}
	const maxDelay = 5 * time.Minute
	delay := base
	for i := 0; i < attempt && delay < maxDelay; i++ {
		delay *= 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
	factor := 0.75 + rand.Float64()*0.5
	return time.Duration(float64(delay) * factor)
}

func EstablishWebSocketConnection(onRestartRequired func()) {
	runWebSocketLoop(nil, onRestartRequired)
}

// runWebSocketLoop is the body of EstablishWebSocketConnection. A non-nil
// stop channel makes the loop return, which tests use to tear it down.
func runWebSocketLoop(stop <-chan struct{}, onRestartRequired func()) {
	var conn *ws.SafeConn
	defer func() {
		if conn != nil {
			conn.Close()
		}
	}()
	var err error
	interval := math.Max(1, flags.Interval)

	// Connection recovery must not wait for the (possibly much longer) report
	// interval. Poll the connection frequently and gate reports separately.
	dataTicker := time.NewTicker(time.Second)
	defer dataTicker.Stop()
	reportInterval := time.Duration(interval * float64(time.Second))
	nextReportAt := time.Now()

	heartbeatTicker := time.NewTicker(30 * time.Second)
	defer heartbeatTicker.Stop()

	var readDone <-chan struct{}
	currentBase := ""
	reconnectAttempts := 0

	for {
		select {
		case <-stop:
			return
		case <-dataTicker.C:
			if conn == nil {
				log.Println("Attempting to connect to WebSocket...")
				var base string
				var exhausted bool
				// Assign to the outer conn: declaring a new conn here with :=
				// would shadow it, leaving the report/heartbeat path with nil.
				conn, base, exhausted = dialWebSocketFromPool(endpointpool.Default(), flags.MaxRetries, flags.ReconnectInterval, &reconnectAttempts)
				if conn != nil {
					currentBase = base
					reconnectAttempts = 0
					log.Printf("WebSocket connected using v2 protocol via %s", base)
					done := make(chan struct{})
					readDone = done
					go handleWebSocketMessages(conn, done, onRestartRequired)
				} else if exhausted {
					log.Println("Max retries reached.")
					var recoveredBase string
					conn, recoveredBase, err = runPostFallback("", interval, onRestartRequired)
					if err != nil {
						log.Println("POST fallback stopped:", endpointpool.SanitizeError(err))
						return
					}
					currentBase = recoveredBase
					reconnectAttempts = 0
					log.Println("WebSocket recovered from POST fallback")
					done := make(chan struct{})
					readDone = done
					go handleWebSocketMessages(conn, done, onRestartRequired)
				}
			}
			if conn == nil || time.Now().Before(nextReportAt) {
				continue
			}
			nextReportAt = time.Now().Add(reportInterval)

			data := v2.BuildReportPayload(generateReport())
			err = conn.WriteMessage(websocket.TextMessage, data)
			if err != nil {
				log.Println("Failed to send WebSocket message:", endpointpool.SanitizeError(err))
				conn.Close()
				conn = nil // Mark connection as dead
				readDone = nil
				currentBase = ""
				continue
			}
		case <-heartbeatTicker.C:
			if conn != nil {
				pool := endpointpool.Default()
				if currentBase != "" && !pool.Contains(currentBase) {
					// The endpoint was removed from the pool (e.g. a bootstrap
					// manifest refresh dropped it); stop using the old socket.
					log.Printf("WebSocket endpoint %s is no longer in the pool; reconnecting", currentBase)
					conn.Close()
					conn = nil
					readDone = nil
					currentBase = ""
					continue
				}
				err := conn.WriteMessage(websocket.PingMessage, nil)
				if err != nil {
					log.Println("Failed to send heartbeat:", endpointpool.SanitizeError(err))
					conn.Close()
					conn = nil // Mark connection as dead
					readDone = nil
					currentBase = ""
				}
			}
		case <-readDone:
			log.Println("WebSocket disconnected")
			if conn != nil {
				conn.Close()
				conn = nil
			}
			readDone = nil
			currentBase = ""
		}
	}
}

// dialWebSocketFromPool attempts to open a v2 WebSocket through the endpoint
// pool. Each pass tries every endpoint at most once; failed endpoints are
// marked unhealthy so later picks prefer healthy ones, and a successful dial
// marks its endpoint healthy again. Between passes it sleeps with exponential
// backoff driven by reconnectAttempts.
//
// exhausted is true only when the retry budget ran out, which is the caller's
// signal to enter POST fallback mode. An empty pool returns exhausted=false.
func dialWebSocketFromPool(pool *endpointpool.Pool, maxRetries int, reconnectInterval int, reconnectAttempts *int) (conn *ws.SafeConn, base string, exhausted bool) {
	tried := make(map[string]bool)
	attemptedInRound := 0
	retry := 0
	for retry <= maxRetries {
		if retry > 0 {
			log.Println("Retrying websocket connection, attempt:", retry)
		}
		base, ok := pool.PickExcluding(tried)
		if !ok {
			tried = make(map[string]bool)
			attemptedInRound = 0
			base, ok = pool.Pick()
		}
		if !ok {
			return nil, "", false
		}
		tried[base] = true
		attemptedInRound++
		ep := endpointpool.Resolve(base)
		websocketEndpoint := buildWebSocketEndpointForEndpoint(ep)
		started := time.Now()
		conn, err := connectWebSocketWithOverride(websocketEndpoint, ep.Host, ep.SNI)
		if err == nil {
			pool.MarkSuccess(base, time.Since(started))
			return conn, base, false
		}
		// Any HTTP status (including 4xx from a WAF challenge or a
		// misrouted endpoint) means this endpoint is not usable for
		// this node; fail over instead of pinning to it.
		pool.MarkFailure(base, err)
		log.Printf("Failed to connect to WebSocket via %s: %s", base, endpointpool.SanitizeError(err))
		retry++
		if retry <= maxRetries && attemptedInRound < pool.Len() {
			continue
		}
		time.Sleep(reconnectDelay(minPositiveInterval(reconnectInterval), *reconnectAttempts))
		*reconnectAttempts++
	}
	return nil, "", true
}

func buildWebSocketEndpointFor(base string) string {
	return buildWebSocketEndpointForEndpoint(endpointpool.Resolve(base))
}

func buildWebSocketEndpointForEndpoint(ep endpointpool.Endpoint) string {
	websocketEndpoint := strings.TrimSuffix(ep.URL, "/") + "/api/clients/v2/rpc?token=" + flags.Token
	websocketEndpoint = "ws" + strings.TrimPrefix(websocketEndpoint, "http")
	if convertedEndpoint, err := utils.ConvertIDNToASCII(websocketEndpoint); err == nil {
		return convertedEndpoint
	} else {
		log.Printf("Warning: Failed to convert WebSocket IDN to ASCII: %v", err)
	}
	return websocketEndpoint
}

func buildWebSocketEndpoint() string {
	base, ok := endpointpool.Default().Pick()
	if !ok || base == "" {
		base = strings.TrimSuffix(flags.Endpoint, "/")
	}
	return buildWebSocketEndpointFor(base)
}

func runPostFallback(websocketEndpoint string, interval float64, onRestartRequired func()) (*ws.SafeConn, string, error) {
	log.Println("Entering v2 POST fallback mode")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go runV2PullLoop(ctx, onRestartRequired)

	reportTicker := time.NewTicker(time.Duration(interval * float64(time.Second)))
	defer reportTicker.Stop()
	reconnectFailures := 0
	reconnectTimer := time.NewTimer(reconnectDelay(minPositiveInterval(flags.ReconnectInterval), reconnectFailures))
	defer reconnectTimer.Stop()

	for {
		select {
		case <-reportTicker.C:
			reportID := fmt.Sprintf("report-%d", time.Now().UnixNano())
			ackIDs := snapshotV2AckEventIDs()
			resp, err := postV2Request(v2.BuildReportRequest(reportID, generateReport(), ackIDs))
			if err != nil {
				log.Println("Failed to POST v2 report:", endpointpool.SanitizeError(err))
				continue
			}
			clearV2AckEventIDs(ackIDs)
			processV2ResponseEvents(resp, onRestartRequired)
		case <-reconnectTimer.C:
			pool := endpointpool.Default()
			base, ok := pool.Pick()
			if !ok {
				log.Println("POST fallback WebSocket recovery failed: no endpoints configured")
				reconnectFailures++
				reconnectTimer.Reset(reconnectDelay(minPositiveInterval(flags.ReconnectInterval), reconnectFailures))
				continue
			}
			ep := endpointpool.Resolve(base)
			target := websocketEndpoint
			if target == "" {
				target = buildWebSocketEndpointForEndpoint(ep)
			}
			started := time.Now()
			conn, err := connectWebSocketWithOverride(target, ep.Host, ep.SNI)
			if err == nil {
				pool.MarkSuccess(base, time.Since(started))
				return conn, base, nil
			}
			pool.MarkFailure(base, err)
			log.Printf("POST fallback WebSocket recovery failed via %s: %s", base, endpointpool.SanitizeError(err))
			reconnectFailures++
			reconnectTimer.Reset(reconnectDelay(minPositiveInterval(flags.ReconnectInterval), reconnectFailures))
		}
	}
}

func runV2PullLoop(ctx context.Context, onRestartRequired func()) {
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		pullID := fmt.Sprintf("pull-%d", time.Now().UnixNano())
		ackIDs := snapshotV2AckEventIDs()
		payload := v2.NewRequest(pullID, v2.MethodAgentPull, map[string]interface{}{
			"capabilities":  []string{"exec", "ping", "message", "event", "terminal", "file", "startup_config", "switch_version"},
			"ack_event_ids": ackIDs,
		})
		resp, err := postV2PullRequestContext(ctx, payload)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Println("Failed to POST v2 pull:", endpointpool.SanitizeError(err))
			timer := time.NewTimer(reconnectDelay(minPositiveInterval(flags.ReconnectInterval), failures))
			failures++
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		failures = 0
		clearV2AckEventIDs(ackIDs)
		processV2ResponseEvents(resp, onRestartRequired)
		// A successful pull can return immediately (queued events, or a panel
		// that does not long-poll). Pace the loop so it cannot hammer the API.
		timer := time.NewTimer(v2PullMinInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func postV2Request(payload []byte) (*v2.Response, error) {
	return postV2RequestContext(context.Background(), payload)
}

func postV2RequestContext(ctx context.Context, payload []byte) (*v2.Response, error) {
	return postV2RequestContextWithTimeout(ctx, payload, rpcRequestTimeout)
}

// postV2PullRequestContext uses the longer long-poll timeout for agent.pull.
func postV2PullRequestContext(ctx context.Context, payload []byte) (*v2.Response, error) {
	return postV2RequestContextWithTimeout(ctx, payload, pullRequestTimeout)
}

func postV2RequestContextWithTimeout(ctx context.Context, payload []byte, timeout time.Duration) (*v2.Response, error) {
	body := payload
	compressed := false
	if !flags.DisableCompression {
		if gz, err := gzipBytes(payload); err == nil {
			body = gz
			compressed = true
		}
	}
	pool := endpointpool.Default()
	tried := make(map[string]bool)
	var lastErr error
	for {
		base, ok := pool.PickExcluding(tried)
		if !ok {
			break
		}
		tried[base] = true
		ep := endpointpool.Resolve(base)
		endpoint := ep.URL + "/api/clients/v2/rpc?token=" + flags.Token
		req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(body))
		if err != nil {
			lastErr = err
			continue
		}
		if ep.Host != "" {
			req.Host = ep.Host
		}
		req.Header.Set("Content-Type", "application/json")
		if compressed {
			req.Header.Set("Content-Encoding", "gzip")
		}
		started := time.Now()
		resp, err := ep.HTTPClient(timeout, flags.PreferIPVersion, true).Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			pool.MarkFailure(base, err)
			lastErr = fmt.Errorf("%s", endpointpool.SanitizeError(err))
			continue
		}
		bytesBody, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			pool.MarkFailure(base, readErr)
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			err := &httpStatusError{StatusCode: resp.StatusCode, Status: resp.Status, Body: string(bytesBody)}
			// Treat every non-200 status (4xx WAF/auth/misroute as well as 5xx)
			// as an endpoint failure so we fail over instead of pinning to a
			// falsely healthy endpoint.
			pool.MarkFailure(base, err)
			lastErr = err
			continue
		}
		rpcResp, parseErr := parseV2Response(bytesBody)
		if parseErr != nil {
			pool.MarkFailure(base, parseErr)
			lastErr = parseErr
			continue
		}
		pool.MarkSuccess(base, time.Since(started))
		return rpcResp, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no endpoints available")
	}
	return nil, lastErr
}

func processV2ResponseEvents(resp *v2.Response, onRestartRequired func()) {
	if resp == nil || resp.Result == nil {
		return
	}
	var result v2.EventResult
	if err := v2.BindResult(resp.Result, &result); err != nil {
		log.Println("Failed to bind v2 event result:", err)
		return
	}
	for _, event := range result.Events {
		if processV2Event(nil, event.Method, event.Params, event.ID, onRestartRequired) {
			addV2AckEventID(event.ID)
		}
	}
}

func snapshotV2AckEventIDs() []string {
	v2AckMu.Lock()
	defer v2AckMu.Unlock()
	return append([]string{}, v2AckEventIDs...)
}

func clearV2AckEventIDs(sent []string) {
	if len(sent) == 0 {
		return
	}
	sentSet := make(map[string]struct{}, len(sent))
	for _, id := range sent {
		sentSet[id] = struct{}{}
	}
	v2AckMu.Lock()
	defer v2AckMu.Unlock()
	remaining := v2AckEventIDs[:0]
	for _, id := range v2AckEventIDs {
		if _, ok := sentSet[id]; !ok {
			remaining = append(remaining, id)
		}
	}
	v2AckEventIDs = remaining
}

func addV2AckEventID(id string) {
	if id == "" {
		return
	}
	v2AckMu.Lock()
	defer v2AckMu.Unlock()
	v2AckEventIDs = append(v2AckEventIDs, id)
}

func markV2EventSeen(id string) bool {
	if id == "" {
		return true
	}
	v2AckMu.Lock()
	defer v2AckMu.Unlock()
	now := time.Now()
	for eventID, seenAt := range v2SeenEvents {
		if now.Sub(seenAt) > v2SeenEventTTL {
			delete(v2SeenEvents, eventID)
		}
	}
	if _, ok := v2SeenEvents[id]; ok {
		return false
	}
	if len(v2SeenEvents) >= v2SeenEventLimit {
		var oldestID string
		var oldest time.Time
		for eventID, seenAt := range v2SeenEvents {
			if oldestID == "" || seenAt.Before(oldest) {
				oldestID, oldest = eventID, seenAt
			}
		}
		if oldestID != "" {
			delete(v2SeenEvents, oldestID)
		}
	}
	v2SeenEvents[id] = now
	return true
}

func connectWebSocket(websocketEndpoint string) (*ws.SafeConn, error) {
	return connectWebSocketWithOverride(websocketEndpoint, "", "")
}

// connectWebSocketWithOverride dials a WebSocket, optionally overriding the
// HTTP Host header and TLS ServerName for endpoints reached through an L4
// relay that forwards to the real panel.
func connectWebSocketWithOverride(websocketEndpoint, hostOverride, sni string) (*ws.SafeConn, error) {
	dialer := newWSDialerFor(sni)
	var header http.Header
	if hostOverride != "" {
		header = http.Header{"Host": []string{hostOverride}}
	}

	conn, resp, err := dialer.Dial(websocketEndpoint, header)
	if err != nil {
		if resp != nil && resp.StatusCode != 101 {
			return nil, &httpStatusError{StatusCode: resp.StatusCode, Status: resp.Status}
		}
		return nil, err
	}

	safeConn := ws.NewSafeConn(conn)
	_ = safeConn.SetReadDeadline(time.Now().Add(wsPongWait))
	safeConn.SetPongHandler(func(string) error {
		return safeConn.SetReadDeadline(time.Now().Add(wsPongWait))
	})
	return safeConn, nil
}

func handleWebSocketMessages(conn *ws.SafeConn, done chan<- struct{}, onRestartRequired func()) {
	defer close(done)
	for {
		_, message_raw, err := conn.ReadMessage()
		if err != nil {
			log.Println("WebSocket read error:", err)
			return
		}
		var message v2.Request
		err = json.Unmarshal(message_raw, &message)
		if err != nil {
			log.Println("Bad ws message:", err)
			continue
		}
		if message.JSONRPC != v2.Version {
			log.Printf("Bad v2 ws message version %q", message.JSONRPC)
			continue
		}
		processV2Event(conn, message.Method, message.Params, "", onRestartRequired)
	}
}

func processV2Event(conn *ws.SafeConn, method string, params interface{}, eventID string, onRestartRequired func()) bool {
	if !markV2EventSeen(eventID) {
		return true
	}
	switch method {
	case v2.MethodAgentExec:
		var p struct {
			TaskID  string `json:"task_id"`
			Command string `json:"command"`
		}
		if err := v2.BindParams(params, &p); err == nil {
			go NewTask(p.TaskID, p.Command)
			return true
		} else {
			log.Printf("bad v2 exec params: %v", err)
		}
	case v2.MethodAgentPing:
		var p struct {
			TaskID uint   `json:"ping_task_id"`
			Type   string `json:"ping_type"`
			Target string `json:"ping_target"`
		}
		if err := v2.BindParams(params, &p); err == nil {
			go NewPingTask(conn, p.TaskID, p.Type, p.Target)
			return true
		} else {
			log.Printf("bad v2 ping params: %v", err)
		}
	case v2.MethodAgentTerminal:
		var p struct {
			RequestID        string `json:"request_id"`
			ShellIntegration *bool  `json:"shell_integration,omitempty"`
			RetentionSeconds int    `json:"retention_seconds,omitempty"`
			Cwd              string `json:"cwd,omitempty"`
		}
		if err := v2.BindParams(params, &p); err == nil {
			// 空 request_id 会绕过 terminalDials 去重且无法定位会话，拒绝以防 DoS。
			if strings.TrimSpace(p.RequestID) == "" {
				log.Print("bad v2 terminal params: empty request_id")
				return false
			}
			shellIntegration := true
			if p.ShellIntegration != nil {
				shellIntegration = *p.ShellIntegration
			}
			retention := parseTerminalRetentionSeconds(p.RetentionSeconds)
			go establishTerminalConnectionWithCwd(flags.Token, p.RequestID, "", shellIntegration, retention, p.Cwd)
			return true
		} else {
			log.Printf("bad v2 terminal params: %v", err)
		}
	case v2.MethodAgentMessage, v2.MethodAgentEvent:
		log.Printf("received v2 %s: %+v", method, params)
		return true
	case v2.MethodAgentFile:
		var operation v2.FileOperation
		if err := v2.BindParams(params, &operation); err == nil {
			go handleFileOperation(operation)
			return true
		} else {
			log.Printf("bad v2 file params: %v", err)
		}
	case v2.MethodAgentStartupConfig:
		var p v2.StartupConfigParams
		if err := v2.BindParams(params, &p); err == nil && p.RequestID != "" {
			go handleStartupConfig(p)
			return true
		}
		log.Print("bad v2 startup configuration params")
	case v2.MethodAgentSwitchVersion:
		var p v2.SwitchVersionParams
		if err := v2.BindParams(params, &p); err != nil {
			log.Printf("bad v2 switch version params: %v", err)
		} else {
			go switchAgentVersion(p.Version, onRestartRequired)
			return true
		}
	default:
		log.Printf("unknown v2 event method %s", method)
	}
	return false
}

// connectWebSocket attempts to establish a WebSocket connection and upload basic info

const defaultTerminalRetryWindow = 30 * time.Minute

func parseTerminalRetentionSeconds(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	d := time.Duration(seconds) * time.Second
	if d < 10*time.Second {
		return 10 * time.Second
	}
	if d > 24*time.Hour {
		return 24 * time.Hour
	}
	return d
}

// establishTerminalConnection 建立终端连接并使用terminal包处理终端操作
func establishTerminalConnection(token, id, endpoint string) {
	establishTerminalConnectionWithRetention(token, id, endpoint, true, 0)
}

func establishTerminalConnectionWithOptions(token, id, endpoint string, shellIntegration bool) {
	establishTerminalConnectionWithRetention(token, id, endpoint, shellIntegration, 0)
}

func establishTerminalConnectionWithRetention(token, id, endpoint string, shellIntegration bool, retention time.Duration) {
	establishTerminalConnectionWithCwd(token, id, endpoint, shellIntegration, retention, "")
}

func establishTerminalConnectionWithCwd(token, id, endpoint string, shellIntegration bool, retention time.Duration, cwd string) {
	// 空 request_id 无法定位会话且会绕过拨号去重，直接拒绝。
	if strings.TrimSpace(id) == "" {
		return
	}
	terminalDialMu.Lock()
	if _, active := terminalDials[id]; active {
		terminalDialMu.Unlock()
		return
	}
	terminalDials[id] = struct{}{}
	terminalDialMu.Unlock()
	defer func() {
		terminalDialMu.Lock()
		delete(terminalDials, id)
		terminalDialMu.Unlock()
	}()

	usePool := strings.TrimSpace(endpoint) == ""
	pool := endpointpool.Default()
	tried := make(map[string]bool)
	attemptedInRound := 0

	// 会话保留期间持续重试，避免一次临时网络失败让终端请求永久丢失。
	retryWindow := defaultTerminalRetryWindow
	if retention > 0 {
		retryWindow = retention
	}
	deadline := time.Now().Add(retryWindow)
	established := false
	for time.Now().Before(deadline) {
		base := endpoint
		if usePool {
			var ok bool
			base, ok = pool.PickExcluding(tried)
			if !ok {
				tried = make(map[string]bool)
				attemptedInRound = 0
				base, ok = pool.Pick()
			}
			if !ok {
				log.Printf("Terminal session %s: no endpoints configured", id)
				return
			}
			tried[base] = true
			attemptedInRound++
		}
		ep := endpointpool.Resolve(base)
		target := strings.TrimSuffix(ep.URL, "/") + "/api/clients/terminal?token=" + token + "&id=" + url.QueryEscape(id)
		target = "ws" + strings.TrimPrefix(target, "http")
		if convertedEndpoint, err := utils.ConvertIDNToASCII(target); err == nil {
			target = convertedEndpoint
		} else {
			log.Printf("Warning: Failed to convert Terminal WebSocket IDN to ASCII: %v", err)
		}
		dialer := newWSDialerFor(ep.SNI)
		var header http.Header
		if ep.Host != "" {
			header = http.Header{"Host": []string{ep.Host}}
		}
		started := time.Now()
		conn, resp, err := dialer.Dial(target, header)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			if usePool {
				if resp == nil {
					pool.MarkFailure(base, err)
				} else if resp.StatusCode >= 500 {
					pool.MarkFailure(base, fmt.Errorf("HTTP %s", resp.Status))
				}
			}
			if resp != nil && isTerminalPermanentReject(resp.StatusCode) {
				log.Printf("Terminal session %s rejected by server (%s), closing local session", id, resp.Status)
				terminal.CloseSession(id)
				return
			}
			if flags.DisableWebSsh {
				// 远程控制已禁用：首个拨号失败即退出，绝不进入 5 分钟重试风暴。
				return
			}
			if established && !terminal.HasSession(id) {
				return
			}
			if usePool && attemptedInRound < pool.Len() {
				log.Printf("Failed to establish terminal connection via %s, trying next endpoint: %s", base, endpointpool.SanitizeError(err))
				continue
			}
			log.Printf("Failed to establish terminal connection via %s, retrying in 15s: %s", base, endpointpool.SanitizeError(err))
			wait := 15 * time.Second
			if remaining := time.Until(deadline); remaining < wait {
				wait = remaining
			}
			if wait > 0 {
				time.Sleep(wait)
			}
			continue
		}
		if usePool {
			pool.MarkSuccess(base, time.Since(started))
		}

		if flags.DisableWebSsh {
			// 远程控制已禁用：至多单次拨号交付 terminate 后立刻退出，
			// 绝不进入循环重试；非 101 状态由上层 err 分支处理。
			terminal.StartTerminal(conn, id)
			_ = conn.Close()
			return
		}

		var retry bool
		if established {
			retry = terminal.ReattachTerminal(conn, id)
		} else {
			established = true
			retry = terminal.StartTerminalWithOptions(conn, id, terminal.StartOptions{
				ShellIntegration: shellIntegration,
				Retention:        retention,
				Cwd:              cwd,
			})
		}
		_ = conn.Close()
		if !retry {
			break
		}
		// 严格对齐本地会话的保留截止时间：若会话处于浏览器挂起倒计时中，不因
		// 反复断连而无限延长重试窗口；正常活跃连接断线则获得完整 5 分钟窗口。
		if sessionDeadline, ok := terminal.SessionDeadline(id); ok {
			deadline = sessionDeadline
		} else if !terminal.HasSession(id) {
			shortDeadline := time.Now().Add(5 * time.Second)
			if shortDeadline.Before(deadline) {
				deadline = shortDeadline
			}
		} else {
			deadline = time.Now().Add(retryWindow)
		}
		// 会话已建连后因对端断线返回 retry，短暂间隔后即可重连，不必等满 15s。
		wait := 2 * time.Second
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		if wait > 0 {
			time.Sleep(wait)
		}
	}
}

func isTerminalPermanentReject(statusCode int) bool {
	switch statusCode {
	case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden, http.StatusGone:
		return true
	default:
		return false
	}
}

// newWSDialer 构造统一的 WebSocket 拨号器（自定义解析、IPv4/IPv6 动态排序、可选 TLS 忽略）
func newWSDialer() *websocket.Dialer {
	return newWSDialerFor("")
}

// newWSDialerFor builds a dialer that verifies TLS against sni when set (used
// for endpoints reached through an L4 relay whose TCP address differs from the
// panel identity).
func newWSDialerFor(sni string) *websocket.Dialer {
	d := &websocket.Dialer{
		HandshakeTimeout:  15 * time.Second,
		NetDialContext:    dnsresolver.GetDialContextWithPreference(15*time.Second, flags.PreferIPVersion),
		Proxy:             http.ProxyFromEnvironment,
		EnableCompression: !flags.DisableCompression,
	}
	if flags.IgnoreUnsafeCert || sni != "" {
		d.TLSClientConfig = &tls.Config{InsecureSkipVerify: flags.IgnoreUnsafeCert, ServerName: sni}
	}
	return d
}
