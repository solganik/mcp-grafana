package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newTestTransport(t *testing.T, cookie string, srvURL string) *SessionAuthTransport {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	store := NewSessionStore()
	if cookie != "" {
		if err := store.Save(srvURL, cookie); err != nil {
			t.Fatal(err)
		}
	}
	return NewSessionAuthTransport(http.DefaultTransport, srvURL, store)
}

func TestWithoutInteractiveLogin_ExpiredSessionDefersLogin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	tr := newTestTransport(t, "stale", srv.URL)
	req, _ := http.NewRequestWithContext(WithoutInteractiveLogin(context.Background()), http.MethodGet, srv.URL+"/api/datasources", nil)

	resp, err := tr.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("expected ErrLoginRequired on 401, got %v", err)
	}
}

func TestWithoutInteractiveLogin_NoCookieDefersLogin(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
	}))
	defer srv.Close()

	tr := newTestTransport(t, "", srv.URL)
	req, _ := http.NewRequestWithContext(WithoutInteractiveLogin(context.Background()), http.MethodGet, srv.URL, nil)

	resp, err := tr.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrLoginRequired) {
		t.Fatalf("expected ErrLoginRequired without a cookie, got %v", err)
	}
	if called {
		t.Fatal("request must not reach the server without a session")
	}
}

func TestWithoutInteractiveLogin_ValidSessionStillWorks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, err := r.Cookie(grafanaSessionName); err != nil || c.Value != "good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tr := newTestTransport(t, "good", srv.URL)
	req, _ := http.NewRequestWithContext(WithoutInteractiveLogin(context.Background()), http.MethodGet, srv.URL, nil)

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestIsNavigationAborted(t *testing.T) {
	if !isNavigationAborted(errors.New("page load error net::ERR_ABORTED")) {
		t.Error("ERR_ABORTED must count as aborted navigation")
	}
	if isNavigationAborted(errors.New("page load error net::ERR_NAME_NOT_RESOLVED")) {
		t.Error("other load errors must stay fatal")
	}
	if isNavigationAborted(nil) {
		t.Error("nil is not an aborted navigation")
	}
}
