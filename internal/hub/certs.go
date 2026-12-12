package hub

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// hostnamePattern is what a certificate file may be named after. Every name
// that reaches the filesystem is checked against it first, because the SNI a
// client sends is arbitrary text.
var hostnamePattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}$`)

func validHostname(name string) bool {
	return len(name) <= 253 && hostnamePattern.MatchString(name)
}

// certStore serves the main certificate plus one per extra domain, chosen by
// the name the client asks for. Files are re-read when they change, so a
// renewal by acme.sh takes effect without restarting the hub.
type certStore struct {
	mainCert string
	mainKey  string
	dir      string

	mu    sync.Mutex
	cache map[string]*cachedCert
}

type cachedCert struct {
	cert      *tls.Certificate
	modTime   time.Time
	checkedAt time.Time
}

// certRecheck bounds how often a cached file is stat'ed; handshakes are far
// more frequent than renewals.
const certRecheck = 30 * time.Second

func newCertStore(mainCert, mainKey, dir string) *certStore {
	return &certStore{mainCert: mainCert, mainKey: mainKey, dir: dir, cache: map[string]*cachedCert{}}
}

// domainCertPaths is where an issued certificate for one extra domain lives.
func (c *certStore) domainCertPaths(host string) (string, string) {
	return filepath.Join(c.dir, host+".crt"), filepath.Join(c.dir, host+".key")
}

// getCertificate picks the domain's own certificate when one exists and falls
// back to the main one, which is exactly what every agent got before.
func (c *certStore) getCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	name := strings.ToLower(strings.TrimSuffix(hello.ServerName, "."))
	if validHostname(name) {
		certPath, keyPath := c.domainCertPaths(name)
		if cert, err := c.load(name, certPath, keyPath); err == nil {
			return cert, nil
		}
	}
	return c.load("", c.mainCert, c.mainKey)
}

func (c *certStore) load(key, certPath, keyPath string) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	entry := c.cache[key]
	if entry != nil && time.Since(entry.checkedAt) < certRecheck {
		return entry.cert, nil
	}

	info, err := os.Stat(certPath)
	if err != nil {
		// A vanished file must not take the main certificate down with it.
		if entry != nil && key == "" {
			return entry.cert, nil
		}
		delete(c.cache, key)
		return nil, err
	}
	if entry != nil && info.ModTime().Equal(entry.modTime) {
		entry.checkedAt = time.Now()
		return entry.cert, nil
	}

	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		// Mid-renewal the two files can briefly disagree; keep serving the old pair.
		if entry != nil {
			entry.checkedAt = time.Now()
			return entry.cert, nil
		}
		return nil, err
	}
	c.cache[key] = &cachedCert{cert: &cert, modTime: info.ModTime(), checkedAt: time.Now()}
	return &cert, nil
}

// certSummary describes the certificate the hub would present for a host.
type certSummary struct {
	Source   string   `json:"source"` // "own", "main" or "none"
	Names    []string `json:"names,omitempty"`
	NotAfter int64    `json:"notAfter,omitempty"`
	DaysLeft int      `json:"daysLeft"`
	Matches  bool     `json:"matches"`
}

func (c *certStore) summary(host string) certSummary {
	if validHostname(host) {
		certPath, keyPath := c.domainCertPaths(host)
		if cert, err := c.load(host, certPath, keyPath); err == nil {
			return describeCert(cert, host, "own")
		}
	}
	cert, err := c.load("", c.mainCert, c.mainKey)
	if err != nil {
		return certSummary{Source: "none"}
	}
	return describeCert(cert, host, "main")
}

func describeCert(cert *tls.Certificate, host, source string) certSummary {
	leaf := cert.Leaf
	if leaf == nil && len(cert.Certificate) > 0 {
		leaf, _ = x509.ParseCertificate(cert.Certificate[0])
	}
	if leaf == nil {
		return certSummary{Source: "none"}
	}
	return certSummary{
		Source:   source,
		Names:    leaf.DNSNames,
		NotAfter: leaf.NotAfter.Unix(),
		DaysLeft: int(time.Until(leaf.NotAfter).Hours() / 24),
		Matches:  leaf.VerifyHostname(host) == nil,
	}
}
