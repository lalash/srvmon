//go:build !linux

package metrics

import (
	"errors"
	"time"
)

func readTCPSockets() ([]tcpSocket, map[uint16]uint32, error) {
	return nil, nil, errors.New("per-connection traffic is only available on Linux")
}

type programCache struct{}

func (programCache) lookup([]uint32, time.Time) map[uint32]string { return nil }
