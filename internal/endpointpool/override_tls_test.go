package endpointpool

import (
	"context"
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
	"sync"
	"testing"
	"time"

	pkg_flags "github.com/komari-monitor/komari-agent/cmd/flags"
)

func testSelfSignedCert(t *testing.T, dnsName string) tls.Certificate {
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
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestProbeUsesHostAndSNIOverride(t *testing.T) {
	cert := testSelfSignedCert(t, "panel.example")
	var mu sync.Mutex
	var hosts, snis []string
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hosts = append(hosts, r.Host)
		sni := ""
		if r.TLS != nil {
			sni = r.TLS.ServerName
		}
		snis = append(snis, sni)
		mu.Unlock()
		if r.Host != "panel.example" {
			// Wrong-host behaviour of the real panel: empty 200.
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"success","message":"","data":{"version":"v-test","hash":"h"}}`))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	srv.StartTLS()
	defer srv.Close()

	oldUnsafe := pkg_flags.GlobalConfig.IgnoreUnsafeCert
	pkg_flags.GlobalConfig.IgnoreUnsafeCert = true // self-signed test cert
	defer func() { pkg_flags.GlobalConfig.IgnoreUnsafeCert = oldUnsafe }()

	p, err := New(srv.URL + "?host=panel.example&sni=panel.example")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.probe(context.Background(), p.Endpoints()[0]); err != nil {
		t.Fatalf("probe with Host/SNI override failed: %v", err)
	}
	mu.Lock()
	if len(hosts) != 1 || hosts[0] != "panel.example" || snis[0] != "panel.example" {
		mu.Unlock()
		t.Fatalf("probe saw hosts=%v snis=%v, want panel.example/panel.example", hosts, snis)
	}
	mu.Unlock()

	// Without the override the URL host is sent as Host; the wrong-host empty
	// 200 must be rejected by the payload check.
	plain, err := New(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := plain.probe(context.Background(), plain.Endpoints()[0]); err == nil {
		t.Fatal("probe without Host override accepted wrong-host empty 200")
	}
}
