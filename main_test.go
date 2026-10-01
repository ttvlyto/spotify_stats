package main

import (
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoadConfig(t *testing.T) {
	cfg, dbURL, err := loadConfig(env(map[string]string{
		"SPOTIFY_ID": "id", "SPOTIFY_SECRET": "secret", "DATABASE_URL": "postgres://x",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ClientID != "id" || cfg.ClientSecret != "secret" || dbURL != "postgres://x" {
		t.Fatalf("cfg=%+v db=%q", cfg, dbURL)
	}
	if cfg.RedirectURL != "http://127.0.0.1:8080/callback" {
		t.Fatalf("redirect = %q, want the default", cfg.RedirectURL)
	}

	cfg, _, err = loadConfig(env(map[string]string{
		"SPOTIFY_ID": "id", "SPOTIFY_SECRET": "secret", "DATABASE_URL": "postgres://x",
		"SPOTIFY_REDIRECT_URI": "http://127.0.0.1:9999/cb",
	}))
	if err != nil || cfg.RedirectURL != "http://127.0.0.1:9999/cb" {
		t.Fatalf("override: cfg=%+v err=%v", cfg, err)
	}
}

func TestLoadConfigMissing(t *testing.T) {
	_, _, err := loadConfig(env(map[string]string{"SPOTIFY_ID": "id"}))
	if err == nil || !strings.Contains(err.Error(), "SPOTIFY_SECRET") || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("err = %v; want both missing variables named", err)
	}
}
