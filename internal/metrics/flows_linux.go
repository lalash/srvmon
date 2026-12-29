//go:build linux

package metrics

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Layout of the kernel's sock_diag messages, from linux/inet_diag.h and
// linux/tcp.h. These are stable userspace ABI.
const (
	netlinkSockDiag  = 4
	sockDiagByFamily = 20
	inetDiagInfo     = 2

	diagReqLen = 56
	diagMsgLen = 72

	tcpEstablished = 1
	tcpListen      = 10
	// Connections being closed still carry the bytes they moved. SYN states,
	// TIME_WAIT and CLOSE have no counters.
	tcpWithData = 1<<tcpEstablished | 1<<4 | 1<<5 | 1<<8 | 1<<9 | 1<<11

	tcpInfoAckedAt    = 120
	tcpInfoReceivedAt = 128
	tcpInfoMin        = 136
)

// readTCPSockets returns every TCP connection with its byte counters, and the
// socket inode behind each listening port.
func readTCPSockets() ([]tcpSocket, map[uint16]uint32, error) {
	fd, err := syscall.Socket(syscall.AF_NETLINK, syscall.SOCK_RAW|syscall.SOCK_CLOEXEC, netlinkSockDiag)
	if err != nil {
		return nil, nil, fmt.Errorf("open sock_diag: %w", err)
	}
	defer syscall.Close(fd)
	timeout := syscall.Timeval{Sec: 3}
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &timeout); err != nil {
		return nil, nil, err
	}

	var sockets []tcpSocket
	listeners := map[uint16]uint32{}
	buf := make([]byte, 256<<10)
	for _, family := range []byte{syscall.AF_INET, syscall.AF_INET6} {
		err := dumpTCP(fd, buf, family, func(msg []byte) {
			s, state, ok := parseDiagMsg(msg)
			switch {
			case !ok:
			case state == tcpListen:
				// A port only reachable from this host is not an entrance.
				if !s.local.Addr().Unmap().IsLoopback() {
					listeners[s.local.Port()] = s.inode
				}
			default:
				sockets = append(sockets, s)
			}
		})
		// A host with IPv6 compiled out answers ENOENT for that family.
		if err != nil && !(family == syscall.AF_INET6 && errors.Is(err, syscall.ENOENT)) {
			return nil, nil, err
		}
	}
	return sockets, listeners, nil
}

func dumpTCP(fd int, buf []byte, family byte, each func([]byte)) error {
	req := make([]byte, syscall.NLMSG_HDRLEN+diagReqLen)
	binary.NativeEndian.PutUint32(req[0:], uint32(len(req)))
	binary.NativeEndian.PutUint16(req[4:], sockDiagByFamily)
	binary.NativeEndian.PutUint16(req[6:], syscall.NLM_F_REQUEST|syscall.NLM_F_DUMP)
	body := req[syscall.NLMSG_HDRLEN:]
	body[0] = family
	body[1] = syscall.IPPROTO_TCP
	body[2] = 1 << (inetDiagInfo - 1)
	binary.NativeEndian.PutUint32(body[4:], tcpWithData|1<<tcpListen)

	if err := syscall.Sendto(fd, req, 0, &syscall.SockaddrNetlink{Family: syscall.AF_NETLINK}); err != nil {
		return err
	}
	for {
		n, _, err := syscall.Recvfrom(fd, buf, 0)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return err
		}
		for _, msg := range msgs {
			switch msg.Header.Type {
			case syscall.NLMSG_DONE:
				return nil
			case syscall.NLMSG_ERROR:
				if len(msg.Data) >= 4 {
					if code := int32(binary.NativeEndian.Uint32(msg.Data)); code != 0 {
						return syscall.Errno(-code)
					}
				}
				return nil
			case sockDiagByFamily:
				each(msg.Data)
			}
		}
	}
}

func parseDiagMsg(msg []byte) (tcpSocket, byte, bool) {
	var s tcpSocket
	if len(msg) < diagMsgLen {
		return s, 0, false
	}
	family, state := msg[0], msg[1]
	s.local = diagAddr(family, msg[8:24], msg[4:6])
	s.remote = diagAddr(family, msg[24:40], msg[6:8])
	s.id = binary.NativeEndian.Uint64(msg[44:])
	s.inode = binary.NativeEndian.Uint32(msg[68:])
	if state == tcpListen {
		return s, state, true
	}

	for attrs := msg[diagMsgLen:]; len(attrs) >= 4; {
		size := int(binary.NativeEndian.Uint16(attrs))
		if size < 4 || size > len(attrs) {
			break
		}
		if binary.NativeEndian.Uint16(attrs[2:]) == inetDiagInfo {
			info := attrs[4:size]
			if len(info) < tcpInfoMin {
				return s, state, false
			}
			s.sent = binary.NativeEndian.Uint64(info[tcpInfoAckedAt:])
			s.received = binary.NativeEndian.Uint64(info[tcpInfoReceivedAt:])
			return s, state, true
		}
		attrs = attrs[min((size+3)&^3, len(attrs)):]
	}
	return s, state, false
}

func diagAddr(family byte, addr, port []byte) netip.AddrPort {
	p := binary.BigEndian.Uint16(port)
	if family == syscall.AF_INET {
		return netip.AddrPortFrom(netip.AddrFrom4([4]byte(addr[:4])), p)
	}
	return netip.AddrPortFrom(netip.AddrFrom16([16]byte(addr)), p)
}

// programCache maps socket inodes to program names. Finding a socket's owner
// means walking every process's open files, so it is done only when an unseen
// inode shows up, and at most every programScanEvery.
type programCache struct {
	names    map[uint32]string
	nextScan time.Time
}

const programScanEvery = 30 * time.Second

func (c *programCache) lookup(inodes []uint32, now time.Time) map[uint32]string {
	missing := false
	for _, inode := range inodes {
		if _, ok := c.names[inode]; !ok {
			missing = true
		}
	}
	if !missing || now.Before(c.nextScan) {
		return c.names
	}
	c.nextScan = now.Add(programScanEvery)

	want := make(map[uint32]bool, len(inodes))
	names := make(map[uint32]string, len(inodes))
	for _, inode := range inodes {
		want[inode] = true
		names[inode] = "" // an owner that cannot be found is not looked for again
	}
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		dir := filepath.Join("/proc", entry.Name())
		fds, err := os.ReadDir(filepath.Join(dir, "fd"))
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
			if err != nil || !strings.HasPrefix(link, "socket:[") {
				continue
			}
			inode, err := strconv.ParseUint(link[len("socket:["):len(link)-1], 10, 32)
			// systemd holds the sockets it hands to services; the service wins.
			if err != nil || !want[uint32(inode)] || (names[uint32(inode)] != "" && entry.Name() == "1") {
				continue
			}
			if names[uint32(inode)] == "" || names[uint32(inode)] == "systemd" {
				names[uint32(inode)] = programName(dir)
			}
		}
	}
	c.names = names
	return names
}

// programName prefers the kernel's short name, which is what ps and ss show,
// but the kernel cuts it at 15 characters; the executable completes it.
func programName(dir string) string {
	raw, err := os.ReadFile(filepath.Join(dir, "comm"))
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(string(raw))
	if len(name) == 15 {
		if exe, err := os.Readlink(filepath.Join(dir, "exe")); err == nil {
			if base := filepath.Base(strings.TrimSuffix(exe, " (deleted)")); strings.HasPrefix(base, name) {
				return base
			}
		}
	}
	return name
}
