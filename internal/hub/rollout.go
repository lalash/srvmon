package hub

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"time"
)

// Updating every agent at once would have the whole fleet pull the binary and
// restart in the same moment, and a bad build would reach all of it. A few go
// at a time; the next one starts when one reports back on the new version.
const (
	rolloutAtOnce = 5
	// rolloutSlot is how long a silent agent keeps its place.
	rolloutSlot = 2 * time.Minute
	// rolloutRetry is when an agent that did not come back updated may try
	// again; agents themselves wait five minutes between attempts.
	rolloutRetry = 6 * time.Minute
)

type rollout struct {
	mu      sync.Mutex
	started map[int64]time.Time
	able    map[int64]bool
}

func newRollout() *rollout { return &rollout{started: map[int64]time.Time{}, able: map[int64]bool{}} }

// report records what an agent said about replacing its own binary.
func (r *rollout) report(serverID int64, able *bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if able == nil {
		delete(r.able, serverID)
	} else {
		r.able[serverID] = *able
	}
}

// canSelfUpdate goes by the agent's own word. Without one, from an offline
// server or an old agent, it goes by version: the service installed with
// agents before 1.2 cannot write to the directory its binary is in.
func (h *Hub) canSelfUpdate(serverID int64, agentVersion string) bool {
	h.rollout.mu.Lock()
	able, known := h.rollout.able[serverID]
	h.rollout.mu.Unlock()
	if known {
		return able
	}
	var major, minor int
	if _, err := fmt.Sscanf(agentVersion, "%d.%d", &major, &minor); err != nil {
		return false
	}
	return major > 1 || (major == 1 && minor >= 2)
}

// admit says whether this agent may be told to update now.
func (r *rollout) admit(serverID int64, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	if at, ok := r.started[serverID]; ok {
		if age := now.Sub(at); age < rolloutSlot {
			return true
		} else if age < rolloutRetry {
			return false
		}
		delete(r.started, serverID)
	}
	active := 0
	for _, at := range r.started {
		if now.Sub(at) < rolloutSlot {
			active++
		}
	}
	if active >= rolloutAtOnce {
		return false
	}
	r.started[serverID] = now
	return true
}

func (r *rollout) done(serverID int64) {
	r.mu.Lock()
	delete(r.started, serverID)
	r.mu.Unlock()
}

// gzipCache keeps the compressed agent builds, so a rollout compresses each
// one once. A replaced file is recognised by its size and time.
type gzipCache struct {
	mu sync.Mutex
	m  map[string]packedFile
}

type packedFile struct {
	size  int64
	mtime time.Time
	data  []byte
}

func (c *gzipCache) get(path string, info fs.FileInfo, src io.Reader) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hit, ok := c.m[path]; ok && hit.size == info.Size() && hit.mtime.Equal(info.ModTime()) {
		return hit.data, nil
	}
	var buf bytes.Buffer
	zip := gzip.NewWriter(&buf)
	if _, err := io.Copy(zip, src); err != nil {
		return nil, err
	}
	if err := zip.Close(); err != nil {
		return nil, err
	}
	if c.m == nil {
		c.m = map[string]packedFile{}
	}
	c.m[path] = packedFile{size: info.Size(), mtime: info.ModTime(), data: buf.Bytes()}
	return buf.Bytes(), nil
}
