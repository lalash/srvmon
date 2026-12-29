package metrics

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

func sock(id uint64, local, remote string, sent, received uint64) tcpSocket {
	return tcpSocket{id: id, local: netip.MustParseAddrPort(local), remote: netip.MustParseAddrPort(remote), sent: sent, received: received}
}

func TestFlowsNameServersAndKeepUserAddressesPrivate(t *testing.T) {
	const self = "198.51.100.1"
	listeners := map[uint16]uint32{443: 0, 2052: 0}
	known := map[netip.Addr]bool{netip.MustParseAddr("203.0.113.7"): true}
	c := &FlowCollector{}
	start := time.Now()

	c.aggregate([]tcpSocket{
		sock(1, self+":443", "[::ffff:203.0.113.7]:5000", 1000, 1000),
		sock(2, self+":2052", "192.0.2.1:5000", 0, 0),
	}, listeners, known, start)
	got := c.aggregate([]tcpSocket{
		sock(1, self+":443", "[::ffff:203.0.113.7]:5000", 3000, 9000),
		sock(2, self+":2052", "192.0.2.1:5000", 400, 200),
		sock(3, self+":2052", "192.0.2.2:5000", 600, 0),
		sock(4, self+":2052", "10.10.0.2:5000", 0, 50),
		sock(5, self+":40000", "203.0.113.7:8443", 20, 0),
		sock(6, self+":40001", "192.0.2.99:443", 8, 0),
		sock(7, "127.0.0.1:2052", "127.0.0.1:6000", 1<<30, 0),
		sock(8, self+":2052", self+":6000", 1<<30, 0),
	}, listeners, known, start.Add(2*time.Second))

	want := []Flow{
		{Dir: "in", Port: 443, IP: "203.0.113.7", Conns: 1, Up: 1000, Down: 4000},
		{Dir: "in", Port: 2052, IPs: 2, Conns: 2, Up: 500, Down: 100},
		{Dir: "in", Port: 2052, IP: "10.10.0.2", Conns: 1, Down: 25},
		{Dir: "out", Port: 8443, IP: "203.0.113.7", Conns: 1, Up: 10},
		{Dir: "out", IPs: 1, Conns: 1, Up: 4},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d flows %+v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("flow %d = %+v, want %+v", i, got[i], want[i])
		}
		if strings.HasPrefix(got[i].IP, "192.0.2.") {
			t.Errorf("a direct user's address left the host: %+v", got[i])
		}
	}
}

func TestFlowsDoNotBurstWhenOneScanMissesAConnection(t *testing.T) {
	listeners := map[uint16]uint32{443: 0}
	at := func(total uint64) []tcpSocket {
		return []tcpSocket{sock(1, "198.51.100.1:443", "192.0.2.1:5000", total, 0)}
	}
	c := &FlowCollector{}
	start := time.Now()
	c.aggregate(at(1<<40), listeners, nil, start)
	c.aggregate(nil, listeners, nil, start.Add(time.Second))
	got := c.aggregate(at(1<<40+100), listeners, nil, start.Add(2*time.Second))
	if len(got) != 1 || got[0].Up != 100 {
		t.Fatalf("got %+v, want one flow at 100 B/s", got)
	}
}
