package hub

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestServerColorAcceptsOnlyHex(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := New(Config{}, store)
	srv, err := store.CreateServer("painted", "")
	if err != nil {
		t.Fatal(err)
	}

	patch := func(body string) int {
		req := httptest.NewRequest(http.MethodPatch, "/api/servers/x", strings.NewReader(body))
		req.SetPathValue("id", "1")
		rec := httptest.NewRecorder()
		h.handleUpdateServer(rec, req)
		return rec.Code
	}
	stored := func() string {
		got, err := store.GetServer(srv.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Color
	}

	cases := []struct {
		body       string
		wantStatus int
		wantColor  string
	}{
		{`{"color":"#FF006A"}`, http.StatusOK, "#ff006a"},
		{`{"name":"renamed"}`, http.StatusOK, "#ff006a"}, // other edits keep the color
		{`{"color":"red;background:url(//evil)"}`, http.StatusBadRequest, "#ff006a"},
		{`{"color":"#ff006a\" onmouseover=\"x"}`, http.StatusBadRequest, "#ff006a"},
		{`{"color":"#fff"}`, http.StatusBadRequest, "#ff006a"},
		{`{"color":""}`, http.StatusOK, ""},
	}
	for _, tc := range cases {
		if got := patch(tc.body); got != tc.wantStatus {
			t.Errorf("%s: status %d, want %d", tc.body, got, tc.wantStatus)
		}
		if got := stored(); got != tc.wantColor {
			t.Errorf("%s: stored %q, want %q", tc.body, got, tc.wantColor)
		}
	}
}

func TestCardStyleAcceptsOnlyKnownNames(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := New(Config{}, store)

	save := func(body string) int {
		rec := httptest.NewRecorder()
		h.handleSaveAppearance(rec, httptest.NewRequest(http.MethodPost, "/api/settings/appearance", strings.NewReader(body)))
		return rec.Code
	}

	if got := h.dashboard(false).CardStyle; got != "top" {
		t.Fatalf("default style %q, want top", got)
	}
	if got := save(`{"cardStyle":"combo"}`); got != http.StatusOK {
		t.Fatalf("saving combo: %d", got)
	}
	if got := save(`{"cardStyle":"top\" onclick=\"x"}`); got != http.StatusBadRequest {
		t.Errorf("injected style answered %d, want 400", got)
	}
	if got := h.dashboard(false).CardStyle; got != "combo" {
		t.Errorf("dashboard style %q, want combo", got)
	}
	if got := save(`{"flowColors":{"in":"#00FF00","out":""}}`); got != http.StatusOK {
		t.Errorf("saving row colours answered %d", got)
	}
	if got := save(`{"flowColors":{"in":"red;background:url(//x)","out":""}}`); got != http.StatusBadRequest {
		t.Errorf("a CSS injection as a row colour answered %d, want 400", got)
	}
	if got, want := h.dashboard(false).FlowColors, (flowColors{In: "#00ff00"}); got != want {
		t.Errorf("row colours = %+v, want %+v", got, want)
	}
	if got := h.dashboard(false).CardStyle; got != "combo" {
		t.Errorf("saving row colours changed the card style to %q", got)
	}
}
