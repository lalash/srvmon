package hub

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoginLimiterIgnoresSpoofedForwardedFor(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := New(Config{}, store)

	attempt := func(remote, forwarded string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login",
			strings.NewReader(`{"username":"admin","password":"wrong"}`))
		req.RemoteAddr = remote
		req.Header.Set("X-Forwarded-For", forwarded)
		rec := httptest.NewRecorder()
		h.handleLogin(rec, req)
		return rec.Code
	}

	// A direct client rotating the header on every guess is still one client.
	for i := range loginMaxAttempts {
		attempt("203.0.113.7:4000", fmt.Sprintf("198.51.100.%d", i))
	}
	if got := attempt("203.0.113.7:4000", "198.51.100.250"); got != http.StatusTooManyRequests {
		t.Fatalf("after %d guesses with rotating X-Forwarded-For: got %d, want 429", loginMaxAttempts, got)
	}

	// Behind a local proxy the address it appended is the client, and a
	// different client behind the same proxy is not locked out with it.
	for range loginMaxAttempts {
		attempt("127.0.0.1:5000", "6.6.6.6, 198.51.100.9")
	}
	if got := attempt("127.0.0.1:5000", "6.6.6.6, 198.51.100.9"); got != http.StatusTooManyRequests {
		t.Fatalf("proxied client over the limit: got %d, want 429", got)
	}
	if got := attempt("127.0.0.1:5000", "6.6.6.6, 198.51.100.10"); got != http.StatusUnauthorized {
		t.Fatalf("other client behind the same proxy: got %d, want 401", got)
	}
}
