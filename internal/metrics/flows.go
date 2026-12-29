package metrics

import (
	"net/netip"
	"sort"
	"time"
)

// maxFlowRows bounds a report, so a host with a tunnel to every known server
// on every port still fits comfortably in one push.
const maxFlowRows = 120

// scanBudget keeps socket scans under about 1% of one core: after a scan that
// took d, the next one waits at least scanBudget*d.
const scanBudget = 100

// Flow is the live traffic between this host and one place. Down is what this
// host receives, Up what it sends, both in bytes per second.
type Flow struct {
	// Dir is "in" for connections made to a port of this host and "out" for
	// connections this host made; Port is the listening side's port either way.
	Dir  string `json:"dir"`
	Port uint16 `json:"port,omitempty"`
	Prog string `json:"prog,omitempty"`
	// IP is set only for addresses the hub named and for private ones. All the
	// rest are end users: they are summed into one row and never leave the host.
	IP    string `json:"ip,omitempty"`
	IPs   int    `json:"ips,omitempty"`
	Conns int    `json:"conns"`
	Up    uint64 `json:"up"`
	Down  uint64 `json:"down"`
}

// tcpSocket is one established connection as the kernel reports it.
type tcpSocket struct {
	id             uint64
	local, remote  netip.AddrPort
	inode          uint32
	sent, received uint64
}

type byteCount struct{ sent, received uint64 }

// FlowCollector turns the kernel's per-connection byte counters into rates. It
// only reads: no firewall rule and no kernel setting is touched.
type FlowCollector struct {
	last     map[uint64]byteCount
	older    map[uint64]byteCount
	lastAt   time.Time
	nextScan time.Time
	report   []Flow
	progs    programCache
}

// Collect returns the current flows, or the previous ones while the scan
// budget says to wait. It returns nil until it has two scans to compare.
func (c *FlowCollector) Collect(known map[netip.Addr]bool) []Flow {
	now := time.Now()
	if now.Before(c.nextScan) {
		return c.report
	}
	sockets, listeners, err := readTCPSockets()
	if err != nil {
		c.older, c.last, c.report = nil, nil, nil
		c.nextScan = now.Add(time.Minute)
		return nil
	}
	c.report = c.aggregate(sockets, listeners, known, now)
	c.nextScan = now.Add(scanBudget * time.Since(now))
	return c.report
}

type flowKey struct {
	dir  string
	port uint16
	ip   netip.Addr
}

type flowSum struct {
	conns          int
	sent, received uint64
	inode          uint32
	ips            map[netip.Addr]struct{}
}

func (c *FlowCollector) aggregate(sockets []tcpSocket, listeners map[uint16]uint32, known map[netip.Addr]bool, now time.Time) []Flow {
	secs := now.Sub(c.lastAt).Seconds()
	first := c.last == nil
	current := make(map[uint64]byteCount, len(sockets))
	sums := map[flowKey]*flowSum{}

	for _, s := range sockets {
		local, remote := s.local.Addr().Unmap(), s.remote.Addr().Unmap()
		// Traffic a host sends to itself never reaches the network card.
		if remote.IsLoopback() || local == remote {
			continue
		}
		current[s.id] = byteCount{s.sent, s.received}

		listenInode, inbound := listeners[s.local.Port()]
		named := known[remote] || remote.IsPrivate() || remote.IsLinkLocalUnicast()
		key := flowKey{dir: "out"}
		inode := s.inode
		if inbound {
			key = flowKey{dir: "in", port: s.local.Port()}
			inode = listenInode
		} else if named {
			key.port = s.remote.Port()
		}
		if named {
			key.ip = remote
		}

		sum := sums[key]
		if sum == nil {
			sum = &flowSum{ips: map[netip.Addr]struct{}{}}
			sums[key] = sum
		}
		sum.conns++
		sum.ips[remote] = struct{}{}
		if inbound || named {
			sum.inode = inode
		}
		// A connection opened since the last scan moved all its bytes since then.
		// The scan before it is checked too: a busy kernel table can skip a
		// connection once, and its lifetime total would then look like a burst.
		before, seen := c.last[s.id]
		if !seen {
			before = c.older[s.id]
		}
		if s.sent >= before.sent {
			sum.sent += s.sent - before.sent
		}
		if s.received >= before.received {
			sum.received += s.received - before.received
		}
	}
	c.older, c.last, c.lastAt = c.last, current, now
	if first || secs <= 0 {
		return nil
	}

	inodes := make([]uint32, 0, len(sums))
	for _, sum := range sums {
		if sum.inode != 0 {
			inodes = append(inodes, sum.inode)
		}
	}
	names := c.progs.lookup(inodes, now)

	out := make([]Flow, 0, len(sums))
	for key, sum := range sums {
		flow := Flow{
			Dir: key.dir, Port: key.port, Prog: names[sum.inode], Conns: sum.conns,
			Up:   uint64(float64(sum.sent) / secs),
			Down: uint64(float64(sum.received) / secs),
		}
		if key.ip.IsValid() {
			flow.IP = key.ip.String()
		} else {
			flow.IPs = len(sum.ips)
		}
		out = append(out, flow)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Up+a.Down != b.Up+b.Down {
			return a.Up+a.Down > b.Up+b.Down
		}
		if a.Conns != b.Conns {
			return a.Conns > b.Conns
		}
		if a.Port != b.Port {
			return a.Port < b.Port
		}
		return a.IP < b.IP
	})
	if len(out) > maxFlowRows {
		out = out[:maxFlowRows]
	}
	return out
}
