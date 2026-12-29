package hub

import (
	"fmt"
	"hash/fnv"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"srvmon/internal/metrics"
)

// peerRefresh is how long a changed server address may take to reach agents.
const peerRefresh = 15 * time.Second

// flowCache holds each server's latest per-port traffic, in memory only: the
// view is live, so nothing of it is written to the database.
type flowCache struct {
	mu sync.RWMutex
	m  map[int64]flowReport
}

type flowReport struct {
	supported bool
	flows     []metrics.Flow
	at        time.Time
}

func newFlowCache() *flowCache { return &flowCache{m: map[int64]flowReport{}} }

func (c *flowCache) put(serverID int64, supported bool, flows []metrics.Flow, at time.Time) {
	c.mu.Lock()
	c.m[serverID] = flowReport{supported: supported, flows: flows, at: at}
	c.mu.Unlock()
}

func (c *flowCache) get(serverID int64) flowReport {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.m[serverID]
}

func (c *flowCache) remove(serverID int64) {
	c.mu.Lock()
	delete(c.m, serverID)
	c.mu.Unlock()
}

// peerBook is the address → name list behind the traffic view: every monitored
// server plus the addresses named by hand. Agents get only the addresses, and
// report anything not on the list as anonymous users.
type peerBook struct {
	mu    sync.Mutex
	at    time.Time
	rev   string
	ips   []string
	names map[string]string
	// lastIP keeps a server's address through a failed public-IP lookup, during
	// which its agent reports none.
	lastIP map[int64][2]string
}

func (b *peerBook) list(store *Store, now time.Time) (string, []string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refresh(store, now)
	return b.rev, b.ips
}

func (b *peerBook) name(store *Store, ip string, now time.Time) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refresh(store, now)
	return b.names[ip]
}

func (b *peerBook) invalidate() {
	b.mu.Lock()
	b.at = time.Time{}
	b.mu.Unlock()
}

func (b *peerBook) refresh(store *Store, now time.Time) {
	if !b.at.IsZero() && now.Sub(b.at) < peerRefresh {
		return
	}
	servers, err := store.ListServers()
	if err != nil {
		return
	}
	peers, err := store.ListPeers()
	if err != nil {
		return
	}

	names := map[string]string{}
	lastIP := make(map[int64][2]string, len(servers))
	for _, srv := range servers {
		addrs := b.lastIP[srv.ID]
		if srv.IPv4 != "" {
			addrs[0] = srv.IPv4
		}
		if srv.IPv6 != "" {
			addrs[1] = srv.IPv6
		}
		lastIP[srv.ID] = addrs
		for _, raw := range addrs {
			ip, ok := normalizeIP(raw)
			if !ok {
				continue
			}
			if names[ip] != "" {
				names[ip] += " / " + srv.Name
			} else {
				names[ip] = srv.Name
			}
		}
	}
	for _, peer := range peers {
		names[peer.IP] = peer.Name
	}

	ips := make([]string, 0, len(names))
	for ip := range names {
		ips = append(ips, ip)
	}
	slices.Sort(ips)
	sum := fnv.New64a()
	_, _ = sum.Write([]byte(strings.Join(ips, ",")))
	b.lastIP = lastIP
	b.at, b.names, b.ips, b.rev = now, names, ips, fmt.Sprintf("%x", sum.Sum64())
}

func normalizeIP(raw string) (string, bool) {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || addr.Zone() != "" || addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() {
		return "", false
	}
	return addr.Unmap().String(), true
}

type flowView struct {
	metrics.Flow
	Name string `json:"name,omitempty"`
}

func (h *Hub) handleFlows(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "invalid id"})
		return
	}
	now := time.Now()
	report := h.flows.get(id)
	flows := []flowView{}
	// An offline server's last rates are not current traffic.
	if now.Sub(report.at) < time.Duration(h.offlineAfter())*time.Second {
		for _, flow := range report.flows {
			view := flowView{Flow: flow}
			if flow.IP != "" {
				view.Name = h.peers.name(h.store, flow.IP, now)
			}
			flows = append(flows, view)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"supported": report.supported, "flows": flows})
}

func (h *Hub) handleListPeers(w http.ResponseWriter, _ *http.Request) {
	peers, err := h.store.ListPeers()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"peers": peers})
}

func (h *Hub) handleSavePeer(w http.ResponseWriter, r *http.Request) {
	var in Peer
	if err := decodeJSON(r, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, apiError{Error: err.Error()})
		return
	}
	ip, ok := normalizeIP(in.IP)
	if !ok {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "not a valid IP address"})
		return
	}
	in.IP, in.Name = ip, strings.TrimSpace(in.Name)
	if in.Name == "" {
		writeJSON(w, http.StatusBadRequest, apiError{Error: "name is required"})
		return
	}
	if err := h.store.SavePeer(in); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	h.peers.invalidate()
	writeJSON(w, http.StatusOK, in)
}

func (h *Hub) handleDeletePeer(w http.ResponseWriter, r *http.Request) {
	if err := h.store.DeletePeer(r.PathValue("ip")); err != nil {
		writeJSON(w, http.StatusInternalServerError, apiError{Error: err.Error()})
		return
	}
	h.peers.invalidate()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
