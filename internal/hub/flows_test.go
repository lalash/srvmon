package hub

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFlowsReachTheDetailPageWithServerNames(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := New(Config{}, store)
	srv, err := store.CreateServer("edge", "")
	if err != nil {
		t.Fatal(err)
	}
	push := func(body string) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/agent/push", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+srv.Token)
		rec := httptest.NewRecorder()
		h.handleAgentPush(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("push answered %d: %s", rec.Code, rec.Body)
		}
		var reply map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}

	// An agent from before this feature keeps getting the reply it knows.
	if reply := push(`{"snapshot":{"publicIP":{"ipv4":"203.0.113.7"}}}`); reply["peers"] != nil || reply["peersRev"] != nil {
		t.Errorf("an old agent was sent the address list: %v", reply)
	}

	rec := httptest.NewRecorder()
	h.handleSavePeer(rec, httptest.NewRequest(http.MethodPost, "/api/peers", strings.NewReader(`{"ip":"::ffff:198.51.100.9","name":"Tehran"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("naming an address answered %d: %s", rec.Code, rec.Body)
	}

	if reply := push(`{"snapshot":{"publicIP":{"ipv4":"203.0.113.7"}},"peersRev":""}`); reply["peers"] == nil {
		t.Fatal("a new agent was not sent the address list")
	}
	// The public-IP lookup failed on this push; the server keeps its name.
	h.peers.invalidate()
	reply := push(`{"snapshot":{},"peersRev":""}`)
	if got := fmt.Sprint(reply["peers"]); got != "[198.51.100.9 203.0.113.7]" {
		t.Fatalf("peers = %s", got)
	}
	rev := reply["peersRev"].(string)
	again := push(`{"snapshot":{},"peersRev":"` + rev + `","flows":[
		{"dir":"in","port":443,"ip":"203.0.113.7","conns":1,"up":5,"down":6},
		{"dir":"in","port":443,"ip":"198.51.100.9","conns":1},
		{"dir":"in","port":2052,"ips":3,"conns":9}]}`)
	if again["peers"] != nil {
		t.Error("the unchanged list was sent again")
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetPathValue("id", fmt.Sprint(srv.ID))
	rec = httptest.NewRecorder()
	h.handleFlows(rec, req)
	var out struct {
		Supported bool       `json:"supported"`
		Flows     []flowView `json:"flows"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, flow := range out.Flows {
		names = append(names, flow.Name)
	}
	if !out.Supported || !slices.Equal(names, []string{"edge", "Tehran", ""}) {
		t.Errorf("supported=%v names=%q", out.Supported, names)
	}
}
