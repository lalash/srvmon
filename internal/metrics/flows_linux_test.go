//go:build linux

package metrics

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReadTCPSocketsMatchesBytesActuallySent(t *testing.T) {
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	port := uint16(listener.Addr().(*net.TCPAddr).Port)

	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	const size = 123456
	go func() { _, _ = client.Write(make([]byte, size)) }()
	if _, err := io.ReadFull(server, make([]byte, size)); err != nil {
		t.Fatal(err)
	}

	sockets, listeners, err := readTCPSockets()
	if err != nil {
		t.Fatal(err)
	}
	inode, ok := listeners[port]
	if !ok {
		t.Fatalf("port %d is missing from the listeners", port)
	}
	var cache programCache
	names := cache.lookup([]uint32{inode}, time.Now())
	exe, _ := os.Executable()
	if got, want := names[inode], filepath.Base(exe); got != want {
		t.Errorf("listener's program = %q, want %q", got, want)
	}
	for _, s := range sockets {
		if s.local.Port() == port {
			if s.received != size {
				t.Errorf("received = %d, want %d", s.received, size)
			}
			return
		}
	}
	t.Fatal("the accepted connection is missing")
}
