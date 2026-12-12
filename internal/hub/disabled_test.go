package hub

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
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
	first.alerts.restoreOffline()
	first.alerts.checkOffline()
	if got := countOffline(); got != 1 {
		t.Fatalf("first run announced %d times, want 1", got)
	}

	restarted := New(Config{}, store)
	restarted.alerts.restoreOffline()
	restarted.alerts.checkOffline()
	if got := countOffline(); got != 1 {
		t.Errorf("after a restart the alert was sent %d times in total, want still 1", got)
	}
}
