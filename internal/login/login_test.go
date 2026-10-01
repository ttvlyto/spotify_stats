package login

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lyto/spotify-poller/internal/spotify"
	"github.com/lyto/spotify-poller/internal/store"
)

type fakeStore struct {
	got     store.NewUser
	created bool
	calls   int
}

func (s *fakeStore) UpsertUser(_ context.Context, u store.NewUser) (bool, error) {
	s.got = u
	s.calls++
	return s.created, nil
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

var authURLRe = regexp.MustCompile(`https://accounts\.spotify\.com/authorize\?\S+`)

func waitForAuthURL(t *testing.T, out *syncBuffer) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if m := authURLRe.FindString(out.String()); m != "" {
			return m
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("auth URL never printed; output:\n%s", out.String())
	return ""
}

func TestAuthURL(t *testing.T) {
	oc := spotify.Config{ClientID: "cid", RedirectURL: "http://127.0.0.1:8080/callback"}.OAuth()
	u, err := url.Parse(AuthURL(oc, "st8"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Host != "accounts.spotify.com" || u.Path != "/authorize" {
		t.Errorf("url = %s", u)
	}
	checks := map[string]string{
		"show_dialog":   "true",
		"state":         "st8",
		"client_id":     "cid",
		"response_type": "code",
		"redirect_uri":  "http://127.0.0.1:8080/callback",
		"scope":         "user-read-recently-played user-read-private user-top-read",
	}
	for k, want := range checks {
		if got := q.Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestNewState(t *testing.T) {
	a, err := newState()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newState()
	if len(a) != 64 || a == b {
		t.Fatalf("states %q, %q; want two different 64-char values", a, b)
	}
}

func TestCallback(t *testing.T) {
	codes := make(chan string, 1)
	errs := make(chan error, 1)
	h := callback("good", codes, errs)
	serve := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, target, nil))
		return rec
	}

	if rec := serve("/callback?state=bad&code=abc"); rec.Code != http.StatusBadRequest {
		t.Fatalf("wrong state: status %d, want 400", rec.Code)
	}
	if rec := serve("/callback?state=good"); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing code: status %d, want 400", rec.Code)
	}
	select {
	case c := <-codes:
		t.Fatalf("code %q accepted from a bad request", c)
	case err := <-errs:
		t.Fatalf("unexpected error %v", err)
	default:
	}

	serve("/callback?state=good&error=access_denied")
	select {
	case err := <-errs:
		if !strings.Contains(err.Error(), "access_denied") {
			t.Fatalf("err = %v", err)
		}
	default:
		t.Fatal("denial not reported")
	}

	if rec := serve("/callback?state=good&code=abc"); rec.Code != http.StatusOK {
		t.Fatalf("good callback: status %d", rec.Code)
	}
	if c := <-codes; c != "abc" {
		t.Fatalf("code = %q", c)
	}
}

func TestRunEndToEnd(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "authorization_code" || r.FormValue("code") != "the-code" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at-login", "token_type": "Bearer", "expires_in": 3600,
			"refresh_token": "rt-login", "scope": "user-read-recently-played user-read-private user-top-read",
		})
	}))
	defer tokenSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/me" || r.Header.Get("Authorization") != "Bearer at-login" {
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"id":"friend1","display_name":"Friend","country":"US"}`))
	}))
	defer apiSrv.Close()

	port := freePort(t)
	st := &fakeStore{created: true}
	out := &syncBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- Run(context.Background(), Options{
			Config: spotify.Config{
				ClientID: "id", ClientSecret: "secret",
				RedirectURL: fmt.Sprintf("http://127.0.0.1:%d/callback", port),
				TokenURL:    tokenSrv.URL, APIBase: apiSrv.URL,
			},
			Store: st, Out: out, Timeout: 5 * time.Second,
		})
	}()

	authURL, err := url.Parse(waitForAuthURL(t, out))
	if err != nil {
		t.Fatal(err)
	}
	cb := fmt.Sprintf("http://127.0.0.1:%d/callback?state=%s&code=the-code", port, authURL.Query().Get("state"))
	resp, err := http.Get(cb)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("callback status %d", resp.StatusCode)
	}
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}

	want := store.NewUser{
		SpotifyID: "friend1", DisplayName: "Friend", Country: "US", RefreshToken: "rt-login",
		Scopes: []string{"user-read-recently-played", "user-read-private", "user-top-read"},
	}
	if st.calls != 1 || !reflect.DeepEqual(st.got, want) {
		t.Fatalf("upsert calls=%d got=%+v", st.calls, st.got)
	}
	if !strings.Contains(out.String(), `linked "Friend" (friend1) — new user, polling enabled`) {
		t.Fatalf("output:\n%s", out.String())
	}
	if strings.Contains(out.String(), "rt-login") || strings.Contains(out.String(), "at-login") {
		t.Fatal("output leaks a token")
	}
}

func TestRunTimesOut(t *testing.T) {
	err := Run(context.Background(), Options{
		Config: spotify.Config{ClientID: "id", RedirectURL: fmt.Sprintf("http://127.0.0.1:%d/callback", freePort(t))},
		Store:  &fakeStore{}, Out: &syncBuffer{}, Timeout: 100 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "no authorization received") {
		t.Fatalf("err = %v", err)
	}
}
