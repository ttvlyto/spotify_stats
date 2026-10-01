package spotify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

const (
	defaultAPIBase  = "https://api.spotify.com/v1"
	defaultAuthURL  = "https://accounts.spotify.com/authorize"
	defaultTokenURL = "https://accounts.spotify.com/api/token"

	requestTimeout = 15 * time.Second
	maxRateRetries = 3
	maxRetryAfter  = 60 * time.Second
)

// Scopes requested at login. user-top-read is unused today but requested up
// front so the larger project doesn't force every user to log in again.
var Scopes = []string{"user-read-recently-played", "user-read-private", "user-top-read"}

// serverBackoff is the wait before each retry of a 5xx or network error.
var serverBackoff = []time.Duration{1 * time.Second, 3 * time.Second}

// ErrInvalidGrant means the refresh token was revoked or expired; the user
// has to run `spotify-poller login` again.
var ErrInvalidGrant = errors.New("invalid_grant: re-run login")

// APIError is a non-2xx response from the Web API.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string { return fmt.Sprintf("spotify: HTTP %d: %s", e.Status, e.Body) }

// Config holds the app credentials. Empty AuthURL, TokenURL and APIBase mean
// the real Spotify endpoints; tests point them at fakes.
type Config struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
	AuthURL      string
	TokenURL     string
	APIBase      string
}

func (c Config) OAuth() *oauth2.Config {
	return &oauth2.Config{
		ClientID:     c.ClientID,
		ClientSecret: c.ClientSecret,
		RedirectURL:  c.RedirectURL,
		Scopes:       Scopes,
		Endpoint: oauth2.Endpoint{
			AuthURL:   or(c.AuthURL, defaultAuthURL),
			TokenURL:  or(c.TokenURL, defaultTokenURL),
			AuthStyle: oauth2.AuthStyleInHeader,
		},
	}
}

// Client makes Web API calls on behalf of one user.
type Client struct {
	http    *http.Client
	src     oauth2.TokenSource
	baseURL string
	sleep   func(context.Context, time.Duration) error
	refresh string // latest refresh token seen
}

// New returns a client that authenticates with a stored refresh token.
func New(ctx context.Context, cfg Config, refreshToken string) *Client {
	return NewFromToken(ctx, cfg, &oauth2.Token{RefreshToken: refreshToken})
}

// NewFromToken returns a client for a token from the authorization flow.
func NewFromToken(ctx context.Context, cfg Config, tok *oauth2.Token) *Client {
	hc := &http.Client{Timeout: requestTimeout}
	// Token refreshes go through the same client, so they get the timeout too.
	ctx = context.WithValue(ctx, oauth2.HTTPClient, hc)
	return &Client{
		http:    hc,
		src:     cfg.OAuth().TokenSource(ctx, tok),
		baseURL: or(cfg.APIBase, defaultAPIBase),
		sleep:   sleepCtx,
		refresh: tok.RefreshToken,
	}
}

// RefreshToken returns the newest refresh token seen. It differs from the
// one the client was built with only if Spotify rotated it.
func (c *Client) RefreshToken() string { return c.refresh }

func (c *Client) RecentlyPlayed(ctx context.Context) ([]PlayItem, error) {
	body, err := c.get(ctx, "/me/player/recently-played?limit=50")
	if err != nil {
		return nil, fmt.Errorf("recently-played: %w", err)
	}
	return DecodeRecentlyPlayed(body)
}

func (c *Client) Me(ctx context.Context) (User, error) {
	var u User
	body, err := c.get(ctx, "/me")
	if err != nil {
		return u, fmt.Errorf("me: %w", err)
	}
	if err := json.Unmarshal(body, &u); err != nil {
		return u, fmt.Errorf("decode me: %w", err)
	}
	return u, nil
}

func (c *Client) Artist(ctx context.Context, id string) (Artist, error) {
	var a Artist
	body, err := c.get(ctx, "/artists/"+url.PathEscape(id))
	if err != nil {
		return a, fmt.Errorf("artist %s: %w", id, err)
	}
	if err := json.Unmarshal(body, &a); err != nil {
		return a, fmt.Errorf("decode artist %s: %w", id, err)
	}
	return a, nil
}

func (c *Client) token() (*oauth2.Token, error) {
	tok, err := c.src.Token()
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && bytes.Contains(re.Body, []byte("invalid_grant")) {
			return nil, ErrInvalidGrant
		}
		return nil, fmt.Errorf("token refresh: %w", err)
	}
	if tok.RefreshToken != "" {
		c.refresh = tok.RefreshToken
	}
	return tok, nil
}

// get performs a GET with Spotify's retry rules: 429 waits Retry-After (up to
// maxRateRetries times, never longer than maxRetryAfter); 5xx and network
// errors retry with serverBackoff; any other non-200 fails at once.
func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	rateRetries, serverRetries := 0, 0
	for {
		tok, err := c.token()
		if err != nil {
			return nil, err
		}
		body, status, retryAfter, err := c.do(ctx, path, tok)
		switch {
		case err == nil && status == http.StatusOK:
			return body, nil
		case err == nil && status == http.StatusTooManyRequests:
			if rateRetries >= maxRateRetries || retryAfter > maxRetryAfter {
				return nil, &APIError{Status: status, Body: snippet(body)}
			}
			rateRetries++
			if err := c.sleep(ctx, retryAfter); err != nil {
				return nil, err
			}
			continue
		case err == nil && status < 500:
			return nil, &APIError{Status: status, Body: snippet(body)}
		case err == nil:
			err = &APIError{Status: status, Body: snippet(body)}
		}
		// 5xx or network error.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if serverRetries >= len(serverBackoff) {
			return nil, err
		}
		if serr := c.sleep(ctx, serverBackoff[serverRetries]); serr != nil {
			return nil, serr
		}
		serverRetries++
	}
}

func (c *Client) do(ctx context.Context, path string, tok *oauth2.Token) ([]byte, int, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, 0, 0, err
	}
	tok.SetAuthHeader(req)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return body, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), err
}

func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 0 {
		return time.Second
	}
	return time.Duration(secs) * time.Second
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func or(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
