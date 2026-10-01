
package main
 
import (
	spotify "github.com/zmb3/spotify/v2"
)
 
// ConvertRecentlyPlayed maps the library's recently-played items into the
// shape SavePlays expects. Local files (no Spotify ID) are skipped by
// SavePlays itself, so no filtering is needed here.
func ConvertRecentlyPlayed(recent []spotify.RecentlyPlayedItem) []PlayItem {
	items := make([]PlayItem, 0, len(recent))
	for _, r := range recent {
		t := r.Track
 
		artists := make([]Artist, 0, len(t.Artists))
		for _, a := range t.Artists {
			artists = append(artists, Artist{ID: string(a.ID), Name: a.Name})
		}
 
		item := PlayItem{
			PlayedAt: r.PlayedAt, // raw UTC from the API; SavePlays stores UTC
			Track: Track{
				ID:         string(t.ID),
				Name:       t.Name,
				DurationMs: int(t.Duration),
				Explicit:   t.Explicit,
				Album: Album{
					ID:   string(t.Album.ID),
					Name: t.Album.Name,
					// If your library version exposes them, also map:
					//   AlbumType:            string(t.Album.AlbumType),
					//   ReleaseDate:          t.Album.ReleaseDate,
					//   ReleaseDatePrecision: t.Album.ReleaseDatePrecision,
					// If the compiler complains a field doesn't exist,
					// just delete that line — the columns are nullable.
				},
				Artists: artists,
			},
		}
 
		if r.PlaybackContext.URI != "" {
			item.Context = &PlayContext{
				Type: r.PlaybackContext.Type,
				URI:  string(r.PlaybackContext.URI),
			}
		}
 
		items = append(items, item)
	}
	return items
}
