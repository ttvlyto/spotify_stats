package poller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lyto/spotify-poller/internal/spotify"
	"github.com/lyto/spotify-poller/internal/store"
)

var (
	t0   = time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	boom = errors.New("boom")
)

type fakeClient struct {
	items       []spotify.PlayItem
	err         error
	refresh     string // "" = not rotated
	artists     map[string]spotify.Artist
	artistErr   map[string]error
	artistCalls []string
}

func (f *fakeClient) RecentlyPlayed(context.Context) ([]spotify.PlayItem, error) {
	return f.items, f.err
}
func (f *fakeClient) RefreshToken() string { return f.refresh }
func (f *fakeClient) Artist(_ context.Context, id string) (spotify.Artist, error) {
	f.artistCalls = append(f.artistCalls, id)
	if err := f.artistErr[id]; err != nil {
		return spotify.Artist{}, err
	}
	return f.artists[id], nil
}

type fakeStore struct {
	users    []store.User
	listErr  error
	saveErr  map[string]error
	saved    map[string]int
	failures map[string]error
	tokens   map[string]string
	missing  []string
	images   map[string]string
}

func newFakeStore(users ...store.User) *fakeStore {
	return &fakeStore{users: users, saveErr: map[string]error{}, saved: map[string]int{},
		failures: map[string]error{}, tokens: map[string]string{}, images: map[string]string{}}
}

func (s *fakeStore) ListPollableUsers(context.Context) ([]store.User, error) {
	return s.users, s.listErr
}
func (s *fakeStore) SavePlays(_ context.Context, userID string, items []spotify.PlayItem) (int, error) {
	if err := s.saveErr[userID]; err != nil {
		return 0, err
	}
	s.saved[userID] = len(items)
	return len(items), nil
}

// RecordFailure and SaveRefreshToken reject a dead context, as pgx does.
func (s *fakeStore) RecordFailure(ctx context.Context, userID string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.failures[userID] = err
	return nil
}
func (s *fakeStore) SaveRefreshToken(ctx context.Context, userID, token string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.tokens[userID] = token
	return nil
}
func (s *fakeStore) ArtistsMissingImages(context.Context, int) ([]string, error) {
	return s.missing, nil
}
func (s *fakeStore) SetArtistImage(_ context.Context, id, url string) error {
	s.images[id] = url
	return nil
}

func user(name string) store.User {
	return store.User{ID: "id-" + name, SpotifyID: name, RefreshToken: "rt-" + name}
}

// plays returns n plays, newest first, 3 minutes apart.
func plays(n int, newest time.Time) []spotify.PlayItem {
	items := make([]spotify.PlayItem, n)
	for i := range items {
		items[i] = spotify.PlayItem{
			PlayedAt: newest.Add(-time.Duration(i) * 3 * time.Minute),
			Track:    spotify.Track{ID: fmt.Sprintf("t%d", i)},
		}
	}
	return items
}

func newTestPoller(st *fakeStore, clients map[string]*fakeClient) (*Poller, *bytes.Buffer) {
	var logs bytes.Buffer
	return &Poller{
		Store:       st,
		Log:         slog.New(slog.NewTextHandler(&logs, nil)),
		EnrichLimit: 20,
		NewClient: func(rt string) Spotify {
			c, ok := clients[rt]
			if !ok {
				panic("no fake client for " + rt)
			}
			return c
		},
	}, &logs
}

func TestRunContinuesAfterUserFailure(t *testing.T) {
	st := newFakeStore(user("a"), user("b"), user("c"))
	p, logs := newTestPoller(st, map[string]*fakeClient{
		"rt-a": {items: plays(2, t0)},
		"rt-b": {err: boom},
		"rt-c": {items: plays(3, t0)},
	})
	res, err := p.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res != (Result{Users: 3, Failed: 1}) {
		t.Fatalf("result = %+v", res)
	}
	if !maps.Equal(st.saved, map[string]int{"id-a": 2, "id-c": 3}) {
		t.Fatalf("saved = %v", st.saved)
	}
	if len(st.failures) != 1 || !errors.Is(st.failures["id-b"], boom) {
		t.Fatalf("failures = %v", st.failures)
	}
	if !strings.Contains(logs.String(), `msg="poll failed" user=b`) {
		t.Fatalf("missing failure log:\n%s", logs)
	}
	if !strings.Contains(logs.String(), `msg=polled user=a fetched=2 new=2`) {
		t.Fatalf("missing polled log:\n%s", logs)
	}
}

func TestRunRecordsSaveFailure(t *testing.T) {
	st := newFakeStore(user("a"))
	st.saveErr["id-a"] = boom
	p, _ := newTestPoller(st, map[string]*fakeClient{"rt-a": {items: plays(1, t0)}})
	res, err := p.Run(context.Background())
	if err != nil || res.Failed != 1 || !errors.Is(st.failures["id-a"], boom) {
		t.Fatalf("res=%+v err=%v failures=%v", res, err, st.failures)
	}
}

func TestRunSavesRotatedToken(t *testing.T) {
	st := newFakeStore(user("a"), user("b"), user("c"))
	p, _ := newTestPoller(st, map[string]*fakeClient{
		"rt-a": {items: plays(1, t0), refresh: "rt-a-new"},
		"rt-b": {items: plays(1, t0), refresh: "rt-b"}, // unchanged
		"rt-c": {err: boom, refresh: "rt-c-new"},       // rotated, then the fetch failed
	})
	if _, err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"id-a": "rt-a-new", "id-c": "rt-c-new"}
	if !maps.Equal(st.tokens, want) {
		t.Fatalf("tokens = %v, want %v", st.tokens, want)
	}
}

func TestRunBookkeepingSurvivesRunDeadline(t *testing.T) {
	st := newFakeStore(user("a"))
	p, _ := newTestPoller(st, map[string]*fakeClient{
		"rt-a": {err: context.DeadlineExceeded, refresh: "rt-a-new"}, // rotated, then the run deadline hit
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := p.Run(ctx)
	if err != nil || res.Failed != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if st.tokens["id-a"] != "rt-a-new" {
		t.Fatalf("rotated token lost after deadline: tokens=%v", st.tokens)
	}
	if !errors.Is(st.failures["id-a"], context.DeadlineExceeded) {
		t.Fatalf("failure not recorded after deadline: failures=%v", st.failures)
	}
}

func TestRunGapDetection(t *testing.T) {
	ptr := func(ts time.Time) *time.Time { return &ts }
	cases := []struct {
		name string
		n    int
		last *time.Time
		want bool
	}{
		{"full page entirely after cursor", 50, ptr(t0.Add(-4 * time.Hour)), true},
		{"full page overlaps cursor", 50, ptr(t0.Add(-time.Hour)), false},
		{"partial page", 10, ptr(t0.Add(-4 * time.Hour)), false},
		{"first poll", 50, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := user("a")
			u.LastPlayedAt = tc.last
			p, logs := newTestPoller(newFakeStore(u), map[string]*fakeClient{"rt-a": {items: plays(tc.n, t0)}})
			if _, err := p.Run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(logs.String(), `msg="possible gap"`); got != tc.want {
				t.Fatalf("gap logged = %v, want %v\n%s", got, tc.want, logs)
			}
		})
	}
}

func TestEnrich(t *testing.T) {
	st := newFakeStore(user("a"))
	st.missing = []string{"x", "y", "z"}
	p, logs := newTestPoller(st, map[string]*fakeClient{"rt-a": {
		items:     plays(1, t0),
		artists:   map[string]spotify.Artist{"x": {ID: "x", Images: []spotify.Image{{URL: "https://img/x-big"}, {URL: "https://img/x-small"}}}},
		artistErr: map[string]error{"y": &spotify.APIError{Status: 404}, "z": &spotify.APIError{Status: 503}},
	}})
	res, err := p.Run(context.Background())
	if err != nil || res.Failed != 0 {
		t.Fatalf("res=%+v err=%v; enrichment errors must not fail the poll", res, err)
	}
	want := map[string]string{"x": "https://img/x-big", "y": ""} // z left for a later run
	if !maps.Equal(st.images, want) {
		t.Fatalf("images = %v, want %v", st.images, want)
	}
	if !strings.Contains(logs.String(), "artist=z") || !strings.Contains(logs.String(), "msg=enriched artists=2") {
		t.Fatalf("logs:\n%s", logs)
	}
}

func TestEnrichUsesFirstSuccessfulUser(t *testing.T) {
	st := newFakeStore(user("a"), user("b"))
	st.missing = []string{"x"}
	a := &fakeClient{err: boom}
	b := &fakeClient{items: plays(1, t0), artists: map[string]spotify.Artist{"x": {Images: []spotify.Image{{URL: "u"}}}}}
	p, _ := newTestPoller(st, map[string]*fakeClient{"rt-a": a, "rt-b": b})
	if _, err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(a.artistCalls) != 0 || !slices.Equal(b.artistCalls, []string{"x"}) {
		t.Fatalf("a calls=%v b calls=%v", a.artistCalls, b.artistCalls)
	}
}

func TestEnrichSkippedWhenAllUsersFail(t *testing.T) {
	st := newFakeStore(user("a"))
	st.missing = []string{"x"}
	a := &fakeClient{err: boom}
	p, _ := newTestPoller(st, map[string]*fakeClient{"rt-a": a})
	if _, err := p.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(a.artistCalls) != 0 || len(st.images) != 0 {
		t.Fatalf("enrichment ran: calls=%v images=%v", a.artistCalls, st.images)
	}
}

func TestRunListError(t *testing.T) {
	st := newFakeStore()
	st.listErr = boom
	p, _ := newTestPoller(st, nil)
	if _, err := p.Run(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want boom", err)
	}
}

func TestExitCode(t *testing.T) {
	cases := map[Result]int{
		{Users: 0, Failed: 0}: 0,
		{Users: 3, Failed: 0}: 0,
		{Users: 3, Failed: 1}: 2,
	}
	for res, want := range cases {
		if got := ExitCode(res); got != want {
			t.Errorf("ExitCode(%+v) = %d, want %d", res, got, want)
		}
	}
}
