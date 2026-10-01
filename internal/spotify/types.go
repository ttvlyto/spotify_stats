// Package spotify is a minimal Spotify Web API client covering what the
// poller needs. It decodes into its own structs and keeps each play's raw
// JSON, so fields we don't model are never lost.
package spotify

import (
	"encoding/json"
	"fmt"
	"time"
)

// PlayItem is one entry from /me/player/recently-played.
type PlayItem struct {
	Track    Track           `json:"track"`
	PlayedAt time.Time       `json:"played_at"`
	Context  *PlayContext    `json:"context"` // nil for autoplay / radio
	Raw      json.RawMessage `json:"-"`       // the item exactly as Spotify sent it
}

type PlayContext struct {
	Type string `json:"type"` // playlist | album | artist
	URI  string `json:"uri"`
}

type Track struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	DurationMs  int         `json:"duration_ms"`
	Explicit    bool        `json:"explicit"`
	IsLocal     bool        `json:"is_local"`
	Album       Album       `json:"album"`
	Artists     []Artist    `json:"artists"`
	ExternalIDs ExternalIDs `json:"external_ids"`
}

type ExternalIDs struct {
	ISRC string `json:"isrc"`
}

type Album struct {
	ID                   string  `json:"id"`
	Name                 string  `json:"name"`
	AlbumType            string  `json:"album_type"`
	ReleaseDate          string  `json:"release_date"` // "2001", "2001-07" or "2001-07-30"
	ReleaseDatePrecision string  `json:"release_date_precision"`
	TotalTracks          int     `json:"total_tracks"`
	Images               []Image `json:"images"`
}

type Artist struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Images []Image `json:"images"` // only populated by /artists/{id}
}

// Image lists from Spotify are ordered largest first.
type Image struct {
	URL string `json:"url"`
}

// User is the subset of /me the poller stores.
type User struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Country     string `json:"country"`
}

// DecodeRecentlyPlayed parses a recently-played response body. Local files
// (no Spotify ID) are dropped. Each item's Raw holds its original bytes.
func DecodeRecentlyPlayed(body []byte) ([]PlayItem, error) {
	var page struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, fmt.Errorf("decode recently-played: %w", err)
	}
	items := make([]PlayItem, 0, len(page.Items))
	for i, raw := range page.Items {
		var it PlayItem
		if err := json.Unmarshal(raw, &it); err != nil {
			return nil, fmt.Errorf("decode recently-played item %d: %w", i, err)
		}
		if it.Track.ID == "" || it.Track.IsLocal {
			continue
		}
		it.Raw = raw
		items = append(items, it)
	}
	return items, nil
}
