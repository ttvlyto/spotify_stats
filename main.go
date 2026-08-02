package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/zmb3/spotify/v2/auth"

	"github.com/zmb3/spotify/v2"
)

// redirectURI is the OAuth redirect URI for the application.
// You must register an application at Spotify's developer portal
// and enter this value.
const redirectURI = "http://127.0.0.1:8080/callback"

var (
	auth = spotifyauth.New(
		spotifyauth.WithRedirectURL(redirectURI),
		spotifyauth.WithScopes(
			spotifyauth.ScopeUserTopRead,
			spotifyauth.ScopeUserReadRecentlyPlayed,
			spotifyauth.ScopeUserReadCurrentlyPlaying,
			spotifyauth.ScopeUserReadRecentlyPlayed,
			spotifyauth.ScopePlaylistModifyPublic,
			spotifyauth.ScopePlaylistModifyPrivate,
		),
	)
	ch    = make(chan *spotify.Client)
	state = "abc123"
)

func main() {
	// first start an HTTP server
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

	// wait for auth to complete
	client := <-ch
	ctx := context.Background()

	// use the client to make calls that require authorization
	user, err := client.CurrentUser(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("You are logged in as:", user.ID)

	//gets song thats currently playing
	song, err := client.PlayerCurrentlyPlaying(ctx)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("item name %+v\n", song.Item.Name)
	fmt.Printf("ctx %+v\n", song.PlaybackContext)

	// gets songs that were recently played
	recent, err := client.PlayerRecentlyPlayedOpt(ctx, &spotify.RecentlyPlayedOptions{
		Limit: 50})
	if err != nil {
		log.Fatal(err)
	}

	for index, value := range recent {
		fmt.Printf("index: %d, value: ", index)
		songName := value.Track
		fmt.Println(songName)

	}

	songName := ""
	for {
		song, err := client.PlayerCurrentlyPlaying(ctx)
		if err != nil {
			fmt.Println("dying here")
			log.Fatal(err)
		}

		if songName == song.Item.Name {
			fmt.Println("Same Song")
			fmt.Println(song.Progress / 1000)
			fmt.Println(time.Now())
			time.Sleep(30 * time.Second)
			continue
		}
		songName = song.Item.Name

		fmt.Printf("Song: %+v\n", song.Item.Name)
		fmt.Printf("ctx %+v\n", song.PlaybackContext)

		time.Sleep(30 * time.Second)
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

	// use the token to get an authenticated client
	client := spotify.New(auth.Client(r.Context(), tok))
	fmt.Fprintf(w, "Login Completed!")
	ch <- client
}
