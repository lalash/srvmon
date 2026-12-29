package hub

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"srvmon/internal/metrics"
)

func TestRolloutUpdatesAFewAgentsAtATime(t *testing.T) {
	r := newRollout()
	now := time.Now()
	for id := int64(1); id <= rolloutAtOnce; id++ {
		if !r.admit(id, now) {
			t.Fatalf("server %d was held back with places free", id)
		}
	}
	if !r.admit(1, now.Add(time.Second)) {
		t.Error("a server lost its place on the next push")
	}
	if r.admit(9, now) {
		t.Error("one server too many was let in")
	}
	r.done(3)
	if !r.admit(9, now) {
		t.Error("the next server did not follow a finished one")
	}

	// Agents that never come back must not block the rest of the fleet.
	later := now.Add(rolloutSlot + time.Second)
	if r.admit(1, later) {
		t.Error("a failed server took its place again straight away")
	}
	if !r.admit(10, later) {
		t.Error("the fleet is stuck behind servers that failed")
	}
	if !r.admit(1, now.Add(rolloutRetry+time.Second)) {
		t.Error("a failed server never gets another try")
	}
}

func TestAgentBinaryArrivesIntactCompressedOrNot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "srvmon-agent-linux-amd64")
	h := &Hub{cfg: Config{BinDir: dir}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.serveAgentBinary(w, r, "linux-amd64")
	}))
	defer srv.Close()

	for _, build := range []string{"first build", "the second build"} {
		want := bytes.Repeat([]byte(build), 5000)
		if err := os.WriteFile(path, want, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, plain := range []bool{false, true} {
			client := &http.Client{Transport: &http.Transport{DisableCompression: plain}}
			resp, err := client.Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s, plain=%v: got %d bytes (err %v), want %d", build, plain, len(got), err, len(want))
			}
			if resp.Uncompressed == plain {
				t.Errorf("%s, plain=%v: compressed on the wire = %v", build, plain, resp.Uncompressed)
			}
		}
	}
}

func TestUpdatesGoOnlyToAgentsThatCanReplaceThemselves(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := New(Config{}, store)

	push := func(srv *Server, body string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/agent/push", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+srv.Token)
		rec := httptest.NewRecorder()
		h.handleAgentPush(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("push answered %d: %s", rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	update := func(id string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/", nil)
		req.SetPathValue("id", id)
		rec := httptest.NewRecorder()
		h.handleAgentUpdate(rec, req)
		return rec.Code, rec.Body.String()
	}

	cases := []struct {
		name, body string
		able       bool
	}{
		{"before 1.2", `{"snapshot":{"agent":"1.1.0"}}`, false},
		{"locked-down service", `{"snapshot":{"agent":"1.1.9"},"canUpdate":false}`, false},
		{"able", `{"snapshot":{"agent":"1.1.9"},"canUpdate":true}`, true},
	}
	for _, tc := range cases {
		srv, err := store.CreateServer(tc.name, "")
		if err != nil {
			t.Fatal(err)
		}
		push(srv, tc.body)

		want := http.StatusConflict
		if tc.able {
			want = http.StatusOK
		}
		if code, body := update(fmt.Sprint(srv.ID)); code != want {
			t.Errorf("%s: update answered %d (%s), want %d", tc.name, code, body, want)
		}

		// A request left over from before this check must not hang forever.
		if err := store.RequestAgentUpdate(srv.ID, metrics.AgentVersion); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(push(srv, tc.body), `"update"`); got != tc.able {
			t.Errorf("%s: told to update = %v, want %v", tc.name, got, tc.able)
		}
		after, err := store.GetServer(srv.ID)
		if err != nil {
			t.Fatal(err)
		}
		if pending := after.UpdateTo != ""; pending != tc.able {
			t.Errorf("%s: still pending = %v, want %v", tc.name, pending, tc.able)
		}
	}
	if _, body := update("all"); !strings.Contains(body, `"requested":1`) {
		t.Errorf("updating all answered %s, want only the able one", body)
	}
}
