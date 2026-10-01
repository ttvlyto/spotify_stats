package spotify

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func readFixture(t *testing.T) []byte {
	t.Helper()
	body, err := os.ReadFile("testdata/recently_played.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	return body
}

func TestDecodeRecentlyPlayed(t *testing.T) {
	body := readFixture(t)
	items, err := DecodeRecentlyPlayed(body)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("got %d items, want 1 (local file must be skipped)", len(items))
	}
	it := items[0]

	wantPlayed := time.Date(2026, 8, 2, 6, 28, 18, 927_000_000, time.UTC)
	if !it.PlayedAt.Equal(wantPlayed) {
		t.Errorf("PlayedAt = %v, want %v", it.PlayedAt, wantPlayed)
	}
	if it.Track.ID != "6gU7ohksNd6LsEJMWfDRhp" || it.Track.Name != "Is This It" || it.Track.DurationMs != 153840 {
		t.Errorf("track = %+v", it.Track)
	}
	if it.Track.ExternalIDs.ISRC != "USRC10100001" {
		t.Errorf("ISRC = %q", it.Track.ExternalIDs.ISRC)
	}
	al := it.Track.Album
	if al.ID != "2k8KgmDp9oHrmu0MIj4XDE" || al.AlbumType != "album" || al.ReleaseDate != "2001-07-30" ||
		al.ReleaseDatePrecision != "day" || al.TotalTracks != 11 {
		t.Errorf("album = %+v", al)
	}
	if len(al.Images) != 2 || al.Images[0].URL != "https://i.scdn.co/image/ab67616d0000b27313f2466b83507515291acce4" {
		t.Errorf("album images = %+v", al.Images)
	}
	if len(it.Track.Artists) != 1 || it.Track.Artists[0].ID != "0epOFNiUfyON9EYx7Tpr6V" || it.Track.Artists[0].Name != "The Strokes" {
		t.Errorf("artists = %+v", it.Track.Artists)
	}
	if it.Context == nil || it.Context.Type != "playlist" || it.Context.URI != "spotify:playlist:37i9dQZF1DXcBWIGoYBM5M" {
		t.Errorf("context = %+v", it.Context)
	}

	// Raw must be the item's exact original bytes, not a re-encoding.
	if !bytes.Contains(body, it.Raw) || !bytes.HasPrefix(it.Raw, []byte("{")) {
		t.Errorf("Raw is not the item's original bytes: %s", it.Raw)
	}
	var back map[string]any
	if err := json.Unmarshal(it.Raw, &back); err != nil || back["played_at"] != "2026-08-02T06:28:18.927Z" {
		t.Errorf("Raw does not round-trip: err=%v played_at=%v", err, back["played_at"])
	}
}

func TestDecodeRecentlyPlayedNullContext(t *testing.T) {
	body := []byte(`{"items":[{"track":{"id":"t1","name":"T","album":{"id":"al1","name":"A"},"artists":[{"id":"ar1","name":"R"}]},"played_at":"2026-08-02T06:28:18.927Z","context":null}]}`)
	items, err := DecodeRecentlyPlayed(body)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(items) != 1 || items[0].Context != nil {
		t.Fatalf("want 1 item with nil Context, got %+v", items)
	}
}

func TestDecodeRecentlyPlayedEmpty(t *testing.T) {
	items, err := DecodeRecentlyPlayed([]byte(`{"items":[]}`))
	if err != nil || len(items) != 0 {
		t.Fatalf("got %v, %v; want empty, nil", items, err)
	}
}

func TestDecodeRecentlyPlayedInvalid(t *testing.T) {
	if _, err := DecodeRecentlyPlayed([]byte(`not json`)); err == nil {
		t.Fatal("want error for invalid JSON")
	}
}
