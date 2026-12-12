package hub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeCert writes a self-signed pair for names, valid for the given days.
func writeCert(t *testing.T, certPath, keyPath string, days int, names ...string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: names[0]},
		DNSNames:     names,
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Duration(days) * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func servedName(t *testing.T, store *certStore, sni string) string {
	t.Helper()
	cert, err := store.getCertificate(&tls.ClientHelloInfo{ServerName: sni})
	if err != nil {
		t.Fatalf("SNI %q: %v", sni, err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.Subject.CommonName
}

func TestCertStoreServesDomainCertAndFallsBackToMain(t *testing.T) {
	dir := t.TempDir()
	certDir := filepath.Join(dir, "certs")
	if err := os.MkdirAll(certDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mainCert, mainKey := filepath.Join(dir, "main.crt"), filepath.Join(dir, "main.key")
	writeCert(t, mainCert, mainKey, 90, "monitor.example.ir")
	// A file named like a traversal target must never be reachable through SNI.
	writeCert(t, filepath.Join(dir, "secret.crt"), filepath.Join(dir, "secret.key"), 90, "secret")

	store := newCertStore(mainCert, mainKey, certDir)
	ownCert, ownKey := store.domainCertPaths("cf-domain.com")
	writeCert(t, ownCert, ownKey, 60, "cf-domain.com")

	cases := []struct {
		sni  string
		want string
	}{
		{"monitor.example.ir", "monitor.example.ir"},
		{"", "monitor.example.ir"}, // agents configured with a bare IP send no SNI
		{"CF-Domain.com.", "cf-domain.com"},
		{"arvan-domain.com", "monitor.example.ir"},
		{"../secret", "monitor.example.ir"},
		{"certs/../../secret", "monitor.example.ir"},
	}
	for _, tc := range cases {
		if got := servedName(t, store, tc.sni); got != tc.want {
			t.Errorf("SNI %q served %q, want %q", tc.sni, got, tc.want)
		}
	}
}

func TestCertStorePicksUpRenewedFiles(t *testing.T) {
	dir := t.TempDir()
	mainCert, mainKey := filepath.Join(dir, "main.crt"), filepath.Join(dir, "main.key")
	writeCert(t, mainCert, mainKey, 5, "monitor.example.ir")
	store := newCertStore(mainCert, mainKey, dir)

	if got := store.summary("monitor.example.ir").DaysLeft; got != 4 {
		t.Fatalf("days left before renewal = %d, want 4", got)
	}
	writeCert(t, mainCert, mainKey, 90, "monitor.example.ir")
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(mainCert, later, later); err != nil {
		t.Fatal(err)
	}
	store.cache[""].checkedAt = time.Time{} // skip the recheck interval

	if got := store.summary("monitor.example.ir").DaysLeft; got != 89 {
		t.Errorf("days left after renewal = %d, want 89 without a restart", got)
	}
}

func TestNormalizeHubURL(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"cf-domain.com:2083", "https://cf-domain.com:2083", true},
		{"https://CF-Domain.com:2083/", "https://cf-domain.com:2083", true},
		{"http://10.0.0.5:8080", "http://10.0.0.5:8080", true},
		{"ftp://cf-domain.com", "", false},
		{"https://cf-domain.com/panel", "", false},
		{"https://user:pw@cf-domain.com", "", false},
		{"https://bad_name.com", "", false},
		{"  ", "", false},
	}
	for _, tc := range cases {
		got, err := normalizeHubURL(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("normalizeHubURL(%q) = %q, %v; want %q, ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
	}
}

func TestRouteOfMatchesThePushedHost(t *testing.T) {
	addresses := []hubAddress{
		{ID: 0, URL: "https://monitor.example.ir:2083", Primary: true},
		{ID: 1, Label: "Cloudflare", URL: "https://cf-domain.com:2083"},
		{ID: 2, Label: "Arvan", URL: "https://arvan-domain.com"},
	}
	cases := []struct {
		host        string
		wantLabel   string
		wantPrimary bool
	}{
		{"monitor.example.ir:2083", "", true},
		{"cf-domain.com:2083", "Cloudflare", false},
		{"arvan-domain.com", "Arvan", false},   // default port is absent from Host
		{"cf-domain.com", "Cloudflare", false}, // a CDN that drops the edge port
		{"91.107.0.1:2083", "91.107.0.1:2083", false},
	}
	for _, tc := range cases {
		label, primary := routeOf(addresses, tc.host)
		if label != tc.wantLabel || primary != tc.wantPrimary {
			t.Errorf("routeOf(%q) = %q, %v; want %q, %v", tc.host, label, primary, tc.wantLabel, tc.wantPrimary)
		}
	}
}

func TestPortMismatch(t *testing.T) {
	cases := []struct {
		listen, address string
		wantPort        string
		wantWrong       bool
	}{
		{":2083", "https://cdn.example.com:2083", "2083", false},
		{":2083", "https://cdn.example.com:2096", "2096", true},
		{":2083", "https://cdn.example.com", "443", true}, // no port means 443
		{":443", "https://cdn.example.com", "443", false},
		{"0.0.0.0:8080", "http://cdn.example.com", "80", true},
		{"", "https://cdn.example.com:2096", "", false}, // unknown listen port: no claim
	}
	for _, tc := range cases {
		port, _, wrong := portMismatch(tc.listen, tc.address)
		if wrong != tc.wantWrong || (tc.wantWrong && port != tc.wantPort) {
			t.Errorf("portMismatch(%q, %q) = %q, %v; want %q, %v", tc.listen, tc.address, port, wrong, tc.wantPort, tc.wantWrong)
		}
	}
}
