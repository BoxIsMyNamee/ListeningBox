package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultCustomArtManifestURL = "https://raw.githubusercontent.com/BoxIsMyNamee/ListeningBox/main/linux-companion/custom_art.json"
	customArtRefreshInterval    = 10 * time.Minute
)

type customArtManifest struct {
	Albums       map[string]string `json:"albums"`
	ArtistAlbums map[string]string `json:"artist_albums"`
}

// CustomArtClient fetches and caches BoxIsMyNamee/ListeningBox's custom_art.json
// override manifest so hand-picked album covers (like local DJ sets/mixtapes)
// always take priority over Apple Music / iTunes / Cover Art Archive.
type CustomArtClient struct {
	manifestURL string
	httpClient  *http.Client

	mu           sync.Mutex
	albums       map[string]string
	artistAlbums map[string]string
	lastLoadedAt time.Time
}

func NewCustomArtClient() *CustomArtClient {
	return &CustomArtClient{
		manifestURL: defaultCustomArtManifestURL,
		httpClient: &http.Client{
			Timeout: 6 * time.Second,
		},
		albums:       make(map[string]string),
		artistAlbums: make(map[string]string),
	}
}

func (c *CustomArtClient) refreshIfNeeded(ctx context.Context) {
	c.mu.Lock()
	stale := c.lastLoadedAt.IsZero() || time.Since(c.lastLoadedAt) >= customArtRefreshInterval
	manifestURL := c.manifestURL
	c.mu.Unlock()

	if !stale || strings.TrimSpace(manifestURL) == "" {
		return
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifestURL, nil)
	if err != nil {
		return
	}
	req.Header.Set("User-Agent", "ListeningBox-WindowsWidget/1.0 (https://github.com/BoxIsMyNamee/ListeningBox)")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return
	}

	var parsed customArtManifest
	if err := json.Unmarshal(body, &parsed); err != nil {
		return
	}

	albums := make(map[string]string, len(parsed.Albums))
	for k, v := range parsed.Albums {
		nk := strings.ToLower(strings.TrimSpace(k))
		nv := strings.TrimSpace(v)
		if nk != "" && nv != "" {
			albums[nk] = nv
		}
	}

	artistAlbums := make(map[string]string, len(parsed.ArtistAlbums))
	for k, v := range parsed.ArtistAlbums {
		nk := strings.ToLower(strings.TrimSpace(k))
		nv := strings.TrimSpace(v)
		if nk != "" && nv != "" {
			artistAlbums[nk] = nv
		}
	}

	c.mu.Lock()
	c.albums = albums
	c.artistAlbums = artistAlbums
	c.lastLoadedAt = time.Now()
	c.mu.Unlock()
}

// Lookup returns a custom artwork URL for the given artist and album if present
// in custom_art.json, checking "artist|album" first and then "album".
func (c *CustomArtClient) Lookup(ctx context.Context, artist, album string) string {
	albKey := strings.ToLower(strings.TrimSpace(album))
	if albKey == "" {
		return ""
	}
	c.refreshIfNeeded(ctx)

	artKey := strings.ToLower(strings.TrimSpace(artist))
	c.mu.Lock()
	defer c.mu.Unlock()

	if artKey != "" {
		if u, ok := c.artistAlbums[artKey+"|"+albKey]; ok && u != "" {
			return u
		}
	}
	if u, ok := c.albums[albKey]; ok && u != "" {
		return u
	}
	return ""
}
