package hub

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// renewWindowDays is when the SSL button turns on for a domain that already
// has a certificate. Earlier than that a re-issue only burns Let's Encrypt's
// weekly quota, and acme.sh's cron renews at 30 days left anyway.
const renewWindowDays = 30

type domainView struct {
	ID      int64       `json:"id"`
	Label   string      `json:"label"`
	URL     string      `json:"url"`
	Host    string      `json:"host"`
	Primary bool        `json:"primary"`
	Cert    certSummary `json:"cert"`
	Issuing bool        `json:"issuing"`
	Error   string      `json:"error,omitempty"`
	CanSSL  bool        `json:"canSsl"`
	Why     string      `json:"why,omitempty"`
	// WrongPort is the address's port when the hub does not listen on it, which
	// a CDN in front cannot fix: it forwards to the origin on that same port.
	WrongPort string `json:"wrongPort,omitempty"`
	HubPort   string `json:"hubPort,omitempty"`
}

// hubAddress is one place agents can reach the hub at: the primary address
// (id 0) followed by the operator's extra domains.
type hubAddress struct {
	ID      int64
	Label   string
	URL     string
	Primary bool
}

func (h *Hub) addresses(r *http.Request) []hubAddress {
	out := []hubAddress{{ID: 0, Label: "", URL: h.baseURL(r), Primary: true}}
	domains, err := h.store.ListDomains()
	if err != nil {
		return out
	}
	for _, d := range domains {
		out = append(out, hubAddress{ID: d.ID, Label: d.Label, URL: d.URL})
	}
	return out
}

// normalizeHubURL accepts what an operator types ("cdn.example.com:2083",
// "https://cdn.example.com:2083/") and returns scheme://host[:port].
func normalizeHubURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("address is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return "", errors.New("not a valid address")
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return "", errors.New("the address must start with https:// or http://")
	}
	if strings.Trim(parsed.Path, "/") != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("give only the domain and port, without a path")
	}
	host := strings.ToLower(parsed.Hostname())
	if !validHostname(host) && net.ParseIP(host) == nil {
		return "", errors.New("not a valid domain name")
	}
	out := parsed.Scheme + "://" + host
	if port := parsed.Port(); port != "" {
		out += ":" + port
	}
	return out, nil
}

// hostOf is the "host[:port]" an agent's request carries for this address, the
// form servers.last_host is stored in, with the scheme's default port dropped.
func hostOf(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	host := strings.ToLower(parsed.Host)
	if (parsed.Scheme == "https" && parsed.Port() == "443") || (parsed.Scheme == "http" && parsed.Port() == "80") {
		host = strings.ToLower(parsed.Hostname())
	}
	return host
}

func (h *Hub) handleListDomains(w http.ResponseWriter, r *http.Request) {
	out := []domainView{}
	for _, address := range h.addresses(r) {
		out = append(out, h.domainViewOf(address))
	}
	writeJSON(w, http.StatusOK, map[string]any{"domains": out, "tls": h.certs != nil})
}

func (h *Hub) domainViewOf(address hubAddress) domainView {
	parsed, _ := url.Parse(address.URL)
	host := ""
	if parsed != nil {
		host = strings.ToLower(parsed.Hostname())
	}
	view := domainView{ID: address.ID, Label: address.Label, URL: address.URL, Host: host, Primary: address.Primary}
	if h.certs != nil {
		view.Cert = h.certs.summary(host)
	}
	view.Issuing, view.Error = h.acme.state(host)
	view.CanSSL, view.Why = h.sslAllowed(view)
	if port, hubPort, wrong := portMismatch(h.cfg.Addr, address.URL); wrong {
		view.WrongPort, view.HubPort = port, hubPort
	}
	return view
}

// portMismatch compares the port an address implies with the hub's listen
// port. An address without one means 443 (or 80), which is the usual mistake.
func portMismatch(listenAddr, address string) (string, string, bool) {
	_, hubPort, err := net.SplitHostPort(listenAddr)
	if err != nil || hubPort == "" {
		return "", "", false
	}
	parsed, err := url.Parse(address)
	if err != nil {
		return "", "", false
	}
	port := parsed.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[parsed.Scheme]
	}
	return port, hubPort, port != hubPort
}

// sslAllowed decides whether the SSL button is live for a domain, and says why
// not otherwise so the panel can explain instead of failing on click.
func (h *Hub) sslAllowed(view domainView) (bool, string) {
	switch {
	case h.certs == nil:
		return false, "noTls"
	case view.Primary:
		return false, "primaryAuto"
	case !validHostname(view.Host):
		return false, "notHostname"
	case view.Issuing:
		return false, "issuing"
	case view.Cert.Source == "own" && view.Cert.DaysLeft > renewWindowDays:
		return false, "stillValid"
	}
	return true, ""
}

type domainInput struct {
	Label string `json:"label"`
	URL   string `json:"url"`
}

func (h *Hub) handleCreateDomain(w http.ResponseWriter, r *http.Request) {
	var in domainInput
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	in.Label = strings.TrimSpace(in.Label)
	if in.Label == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "a name is required"})
		return
	}
	address, err := normalizeHubURL(in.URL)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	for _, existing := range h.addresses(r) {
		if existing.URL == address {
			writeJSON(w, http.StatusConflict, apiError{Error: "this address is already listed"})
			return
		}
	}
	domain, err := h.store.CreateDomain(in.Label, address)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, h.domainViewOf(hubAddress{ID: domain.ID, Label: domain.Label, URL: domain.URL}))
}

func (h *Hub) handleDeleteDomain(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid id"})
		return
	}
	if err := h.store.DeleteDomain(id); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleIssueSSL starts a Let's Encrypt issuance for one extra domain and
// returns at once; the panel polls the domain list for the outcome.
func (h *Hub) handleIssueSSL(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid id"})
		return
	}
	domain, err := h.store.GetDomain(id)
	if err != nil {
		writeJSON(w, http.StatusNotFound, apiError{Error: "domain not found"})
		return
	}
	view := h.domainViewOf(hubAddress{ID: domain.ID, Label: domain.Label, URL: domain.URL})
	if ok, why := h.sslAllowed(view); !ok {
		writeJSON(w, http.StatusConflict, apiError{Error: why})
		return
	}
	certPath, keyPath := h.certs.domainCertPaths(view.Host)
	if !h.acme.start(view.Host, certPath, keyPath) {
		writeJSON(w, http.StatusConflict, apiError{Error: "issuing"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"started": true})
}

type domainCheck struct {
	OK         bool   `json:"ok"`
	Status     int    `json:"status,omitempty"`
	Version    string `json:"version,omitempty"`
	Millis     int64  `json:"ms"`
	Error      string `json:"error,omitempty"`
	ServedBy   string `json:"servedBy,omitempty"`
	PublicDays int    `json:"publicDays"`
}

// handleCheckDomain fetches /api/health through the address the way an agent
// would, so a misconfigured CDN shows up here instead of as a silent agent.
func (h *Hub) handleCheckDomain(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil || id < 0 {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid id"})
		return
	}
	var target string
	for _, address := range h.addresses(r) {
		if address.ID == id {
			target = address.URL
		}
	}
	if target == "" {
		writeJSON(w, http.StatusNotFound, apiError{Error: "domain not found"})
		return
	}

	client := &http.Client{Timeout: 10 * time.Second}
	started := time.Now()
	resp, err := client.Get(target + "/api/health")
	result := domainCheck{Millis: time.Since(started).Milliseconds()}
	if err != nil {
		result.Error = err.Error()
		writeJSON(w, http.StatusOK, result)
		return
	}
	defer resp.Body.Close()

	var health struct {
		OK      bool   `json:"ok"`
		Version string `json:"version"`
	}
	if resp.StatusCode == http.StatusOK && decodeBody(resp, &health) == nil && health.OK {
		result.OK = true
		result.Version = health.Version
	} else {
		result.Status = resp.StatusCode
		result.Error = fmt.Sprintf("answered %s, not the hub", resp.Status)
	}
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		leaf := resp.TLS.PeerCertificates[0]
		result.ServedBy = leaf.Issuer.CommonName
		result.PublicDays = int(time.Until(leaf.NotAfter).Hours() / 24)
	}
	writeJSON(w, http.StatusOK, result)
}

// acmeRunner runs one acme.sh issuance at a time and remembers how the last
// attempt per host ended, for the panel to show.
type acmeRunner struct {
	mu      sync.Mutex
	running string
	errors  map[string]string
}

func newAcmeRunner() *acmeRunner {
	return &acmeRunner{errors: map[string]string{}}
}

func (a *acmeRunner) state(host string) (bool, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running == host && host != "", a.errors[host]
}

func (a *acmeRunner) start(host, certPath, keyPath string) bool {
	a.mu.Lock()
	if a.running != "" {
		a.mu.Unlock()
		return false
	}
	a.running = host
	delete(a.errors, host)
	a.mu.Unlock()

	go func() {
		err := issueCertificate(host, certPath, keyPath)
		a.mu.Lock()
		a.running = ""
		if err != nil {
			a.errors[host] = err.Error()
		}
		a.mu.Unlock()
	}()
	return true
}

func acmeHome() string {
	if home := os.Getenv("SRVMON_ACME_HOME"); home != "" {
		return home
	}
	return "/root/.acme.sh"
}

// issueCertificate is the same standalone HTTP-01 flow the installer uses for
// the main domain. The certificate lands next to the database, the one place
// the hub's sandbox lets it write; acme.sh's cron renews it there later.
func issueCertificate(host, certPath, keyPath string) error {
	if !validHostname(host) {
		return errors.New("not a valid domain name")
	}
	acme := filepath.Join(acmeHome(), "acme.sh")
	if _, err := os.Stat(acme); err != nil {
		return fmt.Errorf("acme.sh is not installed at %s", acme)
	}
	probe, err := net.Listen("tcp", ":80")
	if err != nil {
		return errors.New("port 80 is in use; Let's Encrypt validates through it, so it has to be free")
	}
	_ = probe.Close()
	if err := os.MkdirAll(filepath.Dir(certPath), 0o700); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	base := []string{"--home", acmeHome(), "--config-home", acmeHome()}

	issue := append(append([]string{}, base...), "--issue", "-d", host, "--standalone",
		"--httpport", "80", "--server", "letsencrypt", "--force")
	if out, err := exec.CommandContext(ctx, acme, issue...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s", acmeFailure(out))
	}

	install := append(append([]string{}, base...), "--install-cert", "-d", host, "--ecc",
		"--fullchain-file", certPath, "--key-file", keyPath)
	if out, err := exec.CommandContext(ctx, acme, install...).CombinedOutput(); err != nil {
		return fmt.Errorf("%s", acmeFailure(out))
	}
	if _, err := tls.LoadX509KeyPair(certPath, keyPath); err != nil {
		return fmt.Errorf("acme.sh finished but the certificate does not load: %v", err)
	}
	return nil
}

func decodeBody(resp *http.Response, dst any) error {
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(dst)
}

// installOption is one ready-to-paste agent install command per hub address.
type installOption struct {
	Label   string `json:"label"`
	URL     string `json:"url"`
	Primary bool   `json:"primary"`
	Command string `json:"command"`
}

func installOptions(addresses []hubAddress, token, name string) []installOption {
	out := make([]installOption, 0, len(addresses))
	for _, address := range addresses {
		out = append(out, installOption{
			Label: address.Label, URL: address.URL, Primary: address.Primary,
			Command: installCommand(address.URL, token, name),
		})
	}
	return out
}

// routeOf names the address a server's agent last pushed through: the label
// of a matching hub address, or the raw host when none matches.
func routeOf(addresses []hubAddress, lastHost string) (string, bool) {
	if lastHost == "" {
		return "", false
	}
	for _, address := range addresses {
		if hostOf(address.URL) == lastHost {
			return address.Label, address.Primary
		}
	}
	// Some CDNs (ArvanCloud) forward the Host header without the edge port, so
	// fall back to the bare name when no address matches with the port.
	bare := lastHost
	if name, _, err := net.SplitHostPort(lastHost); err == nil {
		bare = name
	}
	for _, address := range addresses {
		if parsed, err := url.Parse(address.URL); err == nil && parsed.Hostname() == bare {
			return address.Label, address.Primary
		}
	}
	return lastHost, false
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// acmeFailure keeps the lines of acme.sh's output that say what went wrong;
// the rest is progress chatter.
func acmeFailure(out []byte) string {
	var kept []string
	for _, line := range strings.Split(ansiEscape.ReplaceAllString(string(out), ""), "\n") {
		line = strings.TrimSpace(line)
		lower := strings.ToLower(line)
		if line != "" && (strings.Contains(lower, "error") || strings.Contains(lower, "invalid") ||
			strings.Contains(lower, "fail") || strings.Contains(lower, "timeout")) {
			kept = append(kept, line)
		}
	}
	if len(kept) == 0 {
		return "acme.sh could not issue the certificate"
	}
	if len(kept) > 4 {
		kept = kept[len(kept)-4:]
	}
	return strings.Join(kept, "\n")
}
