package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func testRelayCert(t *testing.T, dnsName string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dnsName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// TestEndpointHostSNIOverrideThroughRelay simulates a layer-4 relay: the TCP
// destination is 127.0.0.1:<port>, but the endpoint must present the panel's
// HTTP Host and TLS ServerName so TLS identity and routing match the real panel.
func TestEndpointHostSNIOverrideThroughRelay(t *testing.T) {
	cert := testRelayCert(t, "panel.example")
	var mu sync.Mutex
	var hosts, snis []string
	upgrader := websocket.Upgrader{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts = append(hosts, r.Host)
		sni := ""
		if r.TLS != nil {
			sni = r.TLS.ServerName
		}
		snis = append(snis, sni)
		mu.Unlock()
		if r.Host != "panel.example" {
			// The real panel returns an empty 200 for an unknown Host.
			w.WriteHeader(http.StatusOK)
			return
		}
		switch r.URL.Path {
		case "/api/clients/v2/rpc":
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				for {
					if _, _, err := conn.ReadMessage(); err != nil {
						return
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"result":{"status":"success"}}`))
		case "/api/version":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"success","message":"","data":{"version":"v-test","hash":"h"}}`))
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	override := srv.URL + "?host=panel.example&sni=panel.example"
	oldEndpoint, oldToken, oldUnsafe := flags.Endpoint, flags.Token, flags.IgnoreUnsafeCert
	flags.Endpoint, flags.Token, flags.IgnoreUnsafeCert = override, "test-token", true
	defer func() { flags.Endpoint, flags.Token, flags.IgnoreUnsafeCert = oldEndpoint, oldToken, oldUnsafe }()

	// HTTP RPC (basic-info) through the relay endpoint.
	if err := tryUploadData(map[string]interface{}{"version": "test"}); err != nil {
		t.Fatalf("basic-info over relay endpoint: %v", err)
	}

	// WebSocket through the relay endpoint (main v2 connection).
	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/api/clients/v2/rpc?token=test-token"
	conn, err := connectWebSocketWithOverride(wsURL, "panel.example", "panel.example")
	if err != nil {
		t.Fatalf("websocket over relay endpoint: %v", err)
	}
	_ = conn.Close()

	mu.Lock()
	defer mu.Unlock()
	if len(hosts) < 2 {
		t.Fatalf("expected HTTP + WS requests, got hosts=%v", hosts)
	}
	for i, h := range hosts {
		if h != "panel.example" {
			t.Fatalf("request %d Host = %q, want panel.example", i, h)
		}
	}
	for i, sni := range snis {
		if sni != "panel.example" {
			t.Fatalf("request %d SNI = %q, want panel.example", i, sni)
		}
	}
}
