package hub

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"srvmon/internal/metrics"
)

func TestDisabledServerIsKeptOutOfDashboardHistoryAndAlerts(t *testing.T) {
	cases := []struct {
		disabled    bool
		wantShown   int
		wantHistory bool
		wantAlert   bool
	}{
		{disabled: false, wantShown: 1, wantHistory: true, wantAlert: true},
		{disabled: true, wantShown: 0, wantHistory: false, wantAlert: false},
	}
	for _, tc := range cases {
		name := map[bool]string{false: "enabled", true: "disabled"}[tc.disabled]
		t.Run(name, func(t *testing.T) {
			store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			h := New(Config{SampleEvery: 1}, store)

			srv, err := store.CreateServer("parked", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.UpdateServer(srv.ID, srv.Name, "", 0, tc.disabled, ""); err != nil {
				t.Fatal(err)
			}

			// Three pushes over the CPU threshold: enough to fire at the default sustain.
			for range 3 {
				req := httptest.NewRequest(http.MethodPost, "/api/agent/push", strings.NewReader(`{"snapshot":{"cpu":99}}`))
				req.Header.Set("Authorization", "Bearer "+srv.Token)
				rec := httptest.NewRecorder()
				h.handleAgentPush(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("push answered %d, want 200 so the agent keeps running", rec.Code)
				}
			}

			if got := len(h.dashboard(true).Servers); got != tc.wantShown {
				t.Errorf("dashboard shows %d servers, want %d", got, tc.wantShown)
			}
			points, err := store.History(srv.ID, 0, 60)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(points) > 0; got != tc.wantHistory {
				t.Errorf("history written = %v, want %v", got, tc.wantHistory)
			}
			events, err := store.AlertEvents(10)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(events) > 0; got != tc.wantAlert {
				t.Errorf("alert raised = %v, want %v", got, tc.wantAlert)
			}
		})
	}
}

func TestRestartDoesNotReannounceOfflineServers(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	srv, err := store.CreateServer("long-gone", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TouchServer(srv.ID, 1000, "", "", "", "", "", "", "", ""); err != nil {
		t.Fatal(err)
	}

	countOffline := func() int {
		events, err := store.AlertEvents(100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range events {
			if e.Kind == "offline" && e.State == "firing" {
				n++
			}
		}
		return n
	}

	first := New(Config{}, store)
	first.alerts.restore()
	first.alerts.checkOffline()
	if got := countOffline(); got != 1 {
		t.Fatalf("first run announced %d times, want 1", got)
	}

	// Days of other alerts push the announcement past the retention limit.
	for i := range 5 {
		if err := store.AddAlertEvent(AlertEvent{ServerID: srv.ID, Kind: "cpu", State: "firing", TS: int64(2000 + i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.PruneAlertEvents(2); err != nil {
		t.Fatal(err)
	}

	restarted := New(Config{}, store)
	restarted.alerts.restore()
	restarted.alerts.checkOffline()
	// Counting is not enough: a pruned announcement and a repeated one add up
	// to the same number. Nothing at all may be recorded after the restart.
	events, err := store.AlertEvents(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Kind != "cpu" {
		t.Errorf("the restart recorded a new event: %+v", events)
	}
	if got := countOffline(); got != 1 {
		t.Errorf("the offline announcement is on record %d times, want 1", got)
	}
}

func TestRestartDoesNotRepeatAUsageAlert(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv, err := store.CreateServer("full-memory", "")
	if err != nil {
		t.Fatal(err)
	}

	// run is one lifetime of the hub, seeing the same memory usage on each push.
	run := func(used uint64) {
		h := New(Config{}, store)
		h.alerts.restore()
		snap := &metrics.Snapshot{Mem: metrics.CurTotal{Current: used, Total: 100}}
		for range 4 {
			h.alerts.observe(srv, snap, time.Now())
		}
	}
	states := func() string {
		events, err := store.AlertEvents(100)
		if err != nil {
			t.Fatal(err)
		}
		out := ""
		for _, e := range events {
			out = e.State + " " + out // newest comes first
		}
		return strings.TrimSpace(out)
	}

	run(95)
	run(95)
	if got := states(); got != "firing" {
		t.Errorf("after a restart the events are %q, want one firing", got)
	}
	run(10) // it recovered while the hub was restarting
	run(95)
	if got := states(); got != "firing cleared firing" {
		t.Errorf("events are %q, want firing cleared firing", got)
	}
}
