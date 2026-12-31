package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCustomArtClientLookup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"albums": {
				"elevator music - underscores (dj set)": "https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion/custom-art/elevator-music-underscores-dj-set.jpg"
			},
			"artist_albums": {
				"artist a|shared title": "https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion/custom-art/a.jpg"
			}
		}`))
	}))
	defer srv.Close()

	c := NewCustomArtClient()
	c.manifestURL = srv.URL

	got := c.Lookup(context.Background(), "underscores", "Elevator Music - underscores (DJ Set)")
	want := "https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion/custom-art/elevator-music-underscores-dj-set.jpg"
	if got != want {
		t.Fatalf("album lookup mismatch: got %q, want %q", got, want)
	}

	gotArtistAlb := c.Lookup(context.Background(), "Artist A", "Shared Title")
	wantArtistAlb := "https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion/custom-art/a.jpg"
	if gotArtistAlb != wantArtistAlb {
		t.Fatalf("artist|album lookup mismatch: got %q, want %q", gotArtistAlb, wantArtistAlb)
	}

	if miss := c.Lookup(context.Background(), "The Weeknd", "Dawn FM"); miss != "" {
		t.Fatalf("expected miss for Dawn FM, got %q", miss)
	}
}

func TestIsAllowedProxyHostGitHubRaw(t *testing.T) {
	if !isAllowedProxyHost("raw.githubusercontent.com") {
		t.Fatalf("expected raw.githubusercontent.com to be allowed by proxy")
	}
	if isAllowedProxyHost("evil.example.com") {
		t.Fatalf("expected evil.example.com to be rejected by proxy")
	}
}
