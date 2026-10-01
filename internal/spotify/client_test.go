package spotify

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// tokenServer issues access token "at-1". If refresh is non-empty it also
// returns that as a rotated refresh token.
func tokenServer(t *testing.T, refresh string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "rt-old" {
			http.Error(w, `{"error":"invalid_request"}`, http.StatusBadRequest)
			return
		}
		body := map[string]any{"access_token": "at-1", "token_type": "Bearer", "expires_in": 3600}
		if refresh != "" {
			body["refresh_token"] = refresh
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// newTestClient points a Client at a fake API and records sleeps instead of sleeping.
func newTestClient(t *testing.T, tokenURL string, api http.HandlerFunc) (*Client, *[]time.Duration) {
	t.Helper()
	apiSrv := httptest.NewServer(api)
	t.Cleanup(apiSrv.Close)
	c := New(context.Background(), Config{ClientID: "id", ClientSecret: "secret", TokenURL: tokenURL, APIBase: apiSrv.URL}, "rt-old")
	slept := &[]time.Duration{}
	c.sleep = func(_ context.Context, d time.Duration) error {
		*slept = append(*slept, d)
		return nil
	}
	return c, slept
}

func wantAPIError(t *testing.T, err error, status int) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != status {
		t.Fatalf("err = %v, want APIError with status %d", err, status)
	}
}

func TestRecentlyPlayed(t *testing.T) {
	fixture := readFixture(t)
	c, _ := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer at-1" {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.Path != "/me/player/recently-played" || r.URL.Query().Get("limit") != "50" {
			t.Errorf("unexpected request %s", r.URL)
		}
		_, _ = w.Write(fixture)
	})
	items, err := c.RecentlyPlayed(context.Background())
	if err != nil {
		t.Fatalf("RecentlyPlayed: %v", err)
	}
	if len(items) != 1 || items[0].Track.ID != "6gU7ohksNd6LsEJMWfDRhp" {
		t.Fatalf("items = %+v", items)
	}
}

func TestMeAndArtist(t *testing.T) {
	c, _ := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/me":
			_, _ = w.Write([]byte(`{"id":"u1","display_name":"Me","country":"US","product":"premium"}`))
		case "/artists/ar1":
			_, _ = w.Write([]byte(`{"id":"ar1","name":"A","images":[{"url":"https://img/big"},{"url":"https://img/small"}]}`))
		default:
			http.NotFound(w, r)
		}
	})
	me, err := c.Me(context.Background())
	if err != nil || me != (User{ID: "u1", DisplayName: "Me", Country: "US"}) {
		t.Fatalf("Me = %+v, %v", me, err)
	}
	a, err := c.Artist(context.Background(), "ar1")
	if err != nil || a.ID != "ar1" || len(a.Images) != 2 || a.Images[0].URL != "https://img/big" {
		t.Fatalf("Artist = %+v, %v", a, err)
	}
}

func Test429RetriesAfterDelay(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"id":"u1"}`))
	})
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatalf("Me: %v", err)
	}
	if n.Load() != 2 || !slices.Equal(*slept, []time.Duration{2 * time.Second}) {
		t.Fatalf("calls=%d slept=%v; want 2 calls, slept [2s]", n.Load(), *slept)
	}
}

func Test429LongRetryAfterGivesUp(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := c.Me(context.Background())
	wantAPIError(t, err, http.StatusTooManyRequests)
	if n.Load() != 1 || len(*slept) != 0 {
		t.Fatalf("calls=%d slept=%v; want 1 call, no sleep", n.Load(), *slept)
	}
}

func Test429GivesUpAfterThreeRetries(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	_, err := c.Me(context.Background())
	wantAPIError(t, err, http.StatusTooManyRequests)
	if n.Load() != 4 || !slices.Equal(*slept, []time.Duration{time.Second, time.Second, time.Second}) {
		t.Fatalf("calls=%d slept=%v; want 4 calls, slept [1s 1s 1s]", n.Load(), *slept)
	}
}

func Test5xxRetriedWithBackoff(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	_, err := c.Me(context.Background())
	wantAPIError(t, err, http.StatusServiceUnavailable)
	if n.Load() != 3 || !slices.Equal(*slept, []time.Duration{time.Second, 3 * time.Second}) {
		t.Fatalf("calls=%d slept=%v; want 3 calls, slept [1s 3s]", n.Load(), *slept)
	}
}

func Test5xxThenSuccess(t *testing.T) {
	var n atomic.Int32
	c, _ := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"id":"u1"}`))
	})
	if _, err := c.Me(context.Background()); err != nil || n.Load() != 2 {
		t.Fatalf("err=%v calls=%d; want nil, 2", err, n.Load())
	}
}

func Test4xxNotRetried(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		http.Error(w, `{"error":{"status":403,"message":"Forbidden"}}`, http.StatusForbidden)
	})
	_, err := c.Artist(context.Background(), "ar1")
	wantAPIError(t, err, http.StatusForbidden)
	if n.Load() != 1 || len(*slept) != 0 {
		t.Fatalf("calls=%d slept=%v; want 1 call, no sleep", n.Load(), *slept)
	}
}

func TestInvalidGrant(t *testing.T) {
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"Refresh token revoked"}`))
	}))
	t.Cleanup(tok.Close)
	var n atomic.Int32
	c, _ := newTestClient(t, tok.URL, func(w http.ResponseWriter, r *http.Request) { n.Add(1) })
	_, err := c.RecentlyPlayed(context.Background())
	if !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("err = %v, want ErrInvalidGrant", err)
	}
	if n.Load() != 0 || c.RefreshToken() != "rt-old" {
		t.Fatalf("api calls=%d refresh=%q; want 0, rt-old", n.Load(), c.RefreshToken())
	}
}

func TestRequestTimeout(t *testing.T) {
	var n atomic.Int32
	c, slept := newTestClient(t, tokenServer(t, ""), func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	})
	c.http.Timeout = 50 * time.Millisecond
	_, err := c.Me(context.Background())
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if n.Load() != 3 || !slices.Equal(*slept, []time.Duration{time.Second, 3 * time.Second}) {
		t.Fatalf("calls=%d slept=%v; want 3 calls, slept [1s 3s]", n.Load(), *slept)
	}
}

func TestRotatedRefreshToken(t *testing.T) {
	ok := func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"id":"u1"}`)) }

	c, _ := newTestClient(t, tokenServer(t, "rt-new"), ok)
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.RefreshToken() != "rt-new" {
		t.Fatalf("RefreshToken = %q, want rt-new", c.RefreshToken())
	}

	c, _ = newTestClient(t, tokenServer(t, ""), ok)
	if _, err := c.Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.RefreshToken() != "rt-old" {
		t.Fatalf("RefreshToken = %q, want rt-old (not rotated)", c.RefreshToken())
	}
}

func TestOAuthConfig(t *testing.T) {
	oc := Config{ClientID: "id", ClientSecret: "s", RedirectURL: "http://127.0.0.1:8080/callback"}.OAuth()
	if oc.Endpoint.AuthURL != "https://accounts.spotify.com/authorize" || oc.Endpoint.TokenURL != "https://accounts.spotify.com/api/token" {
		t.Fatalf("endpoint = %+v", oc.Endpoint)
	}
	if !slices.Equal(oc.Scopes, []string{"user-read-recently-played", "user-read-private", "user-top-read"}) {
		t.Fatalf("scopes = %v", oc.Scopes)
	}
}
