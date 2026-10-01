

package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/zmb3/spotify/v2"
	spotifyauth "github.com/zmb3/spotify/v2/auth"
	"golang.org/x/oauth2"
)

// redirectURI is the OAuth redirect URI for the application.
// You must register an application at Spotify's developer portal
// and enter this value.
const redirectURI = "http://127.0.0.1:8080/callback"

const spotifyUserID = "315ykklpdrlu7xhzcyh7hv7binou"

var (
	auth = spotifyauth.New(
		spotifyauth.WithRedirectURL(redirectURI),
		spotifyauth.WithScopes(
			spotifyauth.ScopeUserTopRead,
			spotifyauth.ScopeUserReadRecentlyPlayed,
			spotifyauth.ScopeUserReadCurrentlyPlaying,
			spotifyauth.ScopePlaylistModifyPublic,
			spotifyauth.ScopePlaylistModifyPrivate,
		),
	)
	ch    = make(chan *oauth2.Token)
	state = "abc123"
)

func main() {
	ctx := context.Background()

	// ---- DB first: the stored refresh token decides how we auth ----
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://spotify:spotify@localhost:5432/spotify_history?sslmode=disable"
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		log.Fatalf("db config: %v", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		log.Fatalf("db unreachable: %v", err)
	}

	userID, err := ResolveUserID(ctx, pool, spotifyUserID)
	if err != nil {
		log.Fatalf("user lookup: %v", err)
	}

	client := getClient(ctx, pool, userID)

	// ---- fetch recently played ----
	recent, err := client.PlayerRecentlyPlayedOpt(ctx, &spotify.RecentlyPlayedOptions{
		Limit: 50})
	if err != nil {
		log.Fatal(err)
	}

	for index, value := range recent {
		fmt.Printf("index: %d, value: ", index)
		songName := value.Track.Name
		la, err := time.LoadLocation("America/Los_Angeles")
		if err != nil {
			log.Fatal(err)
		}
		song1 := value.PlayedAt.In(la).Format("2006-01-02 15:04:05 MST")
		albumName := value.Track.Album.Name
		songID := value.Track.ID
		ms := value.Track.Duration
		artist := value.Track.Artists[0].Name
		fmt.Println("\n\n===================================================")
		fmt.Println(songName)
		fmt.Println(albumName)
		fmt.Println(artist)
		fmt.Println(song1)
		fmt.Printf("%d:%02d\n", ms/60000, (ms%60000)/1000) // 3:45
		fmt.Println(songID)
		fmt.Println("====================================================\n\n")
	}

	n, err := SavePlays(ctx, pool, userID, ConvertRecentlyPlayed(recent))
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("stored %d new plays", n)

	// Spotify occasionally rotates refresh tokens; persist the latest.
	if tok, err := client.Token(); err == nil && tok.RefreshToken != "" {
		saveRefreshToken(ctx, pool, userID, tok.RefreshToken)
	}
}

// getClient returns an authenticated Spotify client. If a refresh token is
// stored in the DB it authenticates silently; otherwise it runs the one-time
// browser flow and stores the resulting refresh token for next time.
func getClient(ctx context.Context, pool *pgxpool.Pool, userID string) *spotify.Client {
	var refresh *string
	err := pool.QueryRow(ctx,
		`SELECT refresh_token FROM users WHERE id = $1`, userID).Scan(&refresh)
	if err != nil {
		log.Fatalf("read refresh token: %v", err)
	}

	if refresh != nil && *refresh != "" {
		// Silent path: an already-expired token forces an immediate refresh.
		tok := &oauth2.Token{
			RefreshToken: *refresh,
			Expiry:       time.Now().Add(-time.Hour),
		}
		return spotify.New(auth.Client(ctx, tok))
	}

	// ---- First run only: browser flow ----
	srv := &http.Server{Addr: ":8080"}
	http.HandleFunc("/callback", completeAuth)
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		log.Println("Got request for:", r.URL.String())
	})
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()

	url := auth.AuthURL(state)
	fmt.Println("Please log in to Spotify by visiting the following page in your browser:", url)

	tok := <-ch
	_ = srv.Shutdown(ctx)

	if tok.RefreshToken == "" {
		log.Fatal("no refresh token in auth response")
	}
	saveRefreshToken(ctx, pool, userID, tok.RefreshToken)
	log.Println("refresh token stored; future runs will not need the browser")

	return spotify.New(auth.Client(ctx, tok))
}

func saveRefreshToken(ctx context.Context, pool *pgxpool.Pool, userID, token string) {
	var current *string
	_ = pool.QueryRow(ctx,
		`SELECT refresh_token FROM users WHERE id = $1`, userID).Scan(&current)
	if current != nil && *current == token {
		return // unchanged
	}
	if _, err := pool.Exec(ctx,
		`UPDATE users SET refresh_token = $1 WHERE id = $2`, token, userID); err != nil {
		log.Printf("warning: could not persist refresh token: %v", err)
	}
}

func completeAuth(w http.ResponseWriter, r *http.Request) {
	tok, err := auth.Token(r.Context(), state, r)
	if err != nil {
		http.Error(w, "Couldn't get token", http.StatusForbidden)
		log.Fatal(err)
	}
	if st := r.FormValue("state"); st != state {
		http.NotFound(w, r)
		log.Fatalf("State mismatch: %s != %s\n", st, state)
	}
	fmt.Fprintf(w, "Login Completed!")
	ch <- tok
}
