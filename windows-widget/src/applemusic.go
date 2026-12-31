package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type AppleMusicResult struct {
	MotionURL  string
	ArtworkURL string
	AlbumURL   string
}

type AppleMusicClient struct {
	httpClient *http.Client
	mu         sync.RWMutex
	cache      map[string]AppleMusicResult
}

func NewAppleMusicClient() *AppleMusicClient {
	return &AppleMusicClient{
		httpClient: &http.Client{
			Timeout: 12 * time.Second,
		},
		cache: make(map[string]AppleMusicResult),
	}
}

type itunesSearchResponse struct {
	Results []itunesTrack `json:"results"`
}

type itunesTrack struct {
	ArtistName        string `json:"artistName"`
	TrackName         string `json:"trackName"`
	CollectionName    string `json:"collectionName"`
	CollectionViewURL string `json:"collectionViewUrl"`
	ArtworkURL100     string `json:"artworkUrl100"`
}

var (
	// Allow nested objects like "previewFrame":{...} between motionDetailSquare and "video":"...m3u8"
	reSquareMotionJSON = regexp.MustCompile(`(?is)"(?:motionDetailSquare|motionSquareVideo1x1|motionDetailSquare1x1)"\s*:\s*\{.{0,800}?"video"\s*:\s*"(https?:\\?/\\?/[^"]+?\.m3u8[^"]*)"`)
	reAmpAmbientVideo  = regexp.MustCompile(`(?is)<amp-ambient-video[^>]*?\bsrc="(https?://[^"]+?\.m3u8[^"]*)"`)
	reAnyAppleM3U8     = regexp.MustCompile(`https?:\\?/\\?/[a-z0-9.-]*apple\.com\\?/[^"'\s<>\\]+\.m3u8(?:\?[^"'\s<>\\]*)?`)
	reITunesArtSize    = regexp.MustCompile(`/\d+x\d+bb\.`)
)

// Lookup searches Apple's public iTunes API for the track's album page and extracts
// the 1:1 square animated album artwork (.m3u8) if one exists.
func (c *AppleMusicClient) Lookup(ctx context.Context, artist, title, album string) AppleMusicResult {
	trackKey := normalizeKey(artist) + "|" + normalizeKey(title)
	if trackKey == "|" {
		return AppleMusicResult{}
	}
	var albumKey string
	if normalizeKey(artist) != "" && normalizeKey(album) != "" {
		albumKey = "album:" + normalizeKey(artist) + "|" + normalizeKey(album)
	}

	c.mu.RLock()
	if albumKey != "" {
		if cached, ok := c.cache[albumKey]; ok && cached.MotionURL != "" {
			c.mu.RUnlock()
			return cached
		}
	}
	if cached, ok := c.cache[trackKey]; ok {
		c.mu.RUnlock()
		return cached
	}
	c.mu.RUnlock()

	res := c.lookupUncached(ctx, artist, title, album)

	c.mu.Lock()
	if len(c.cache) > 500 {
		c.cache = make(map[string]AppleMusicResult)
	}
	c.cache[trackKey] = res
	if albumKey != "" && res.MotionURL != "" {
		c.cache[albumKey] = res
	}
	c.mu.Unlock()

	return res
}

var reNoiseTag = regexp.MustCompile(`(?i)\s*[\(\[](?:feat\.?|ft\.?|official\s+\w+|lyric\s+\w+|audio|video|hd|hq|ost|soundtrack|remaster(?:ed)?|extended|original\s+mix)[^\)\]]*[\)\]]`)

func cleanSearchTitle(s string) string {
	s = reNoiseTag.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func (c *AppleMusicClient) lookupUncached(ctx context.Context, artist, title, album string) AppleMusicResult {
	var res AppleMusicResult
	seen := make(map[string]bool)

	cleanTitle := cleanSearchTitle(title)
	if cleanTitle == "" {
		cleanTitle = strings.TrimSpace(title)
	}

	// Pass 1: Search by Artist + Track Title (matches artist against ArtistName OR CollectionName for OSTs/soundtracks)
	var pass1Results []itunesTrack
	if term := strings.TrimSpace(artist + " " + cleanTitle); term != "" {
		pass1Results = c.searchITunesSongs(ctx, term)
		ranked := rankITunesMatches(pass1Results, artist, cleanTitle, album)
		if len(ranked) > 0 {
			res.ArtworkURL = upgradeITunesArt(ranked[0].ArtworkURL100)
			res.AlbumURL = stripQuery(ranked[0].CollectionViewURL)
			if found, ok := c.findMotionInCandidates(ctx, ranked, seen, 3); ok {
				return found
			}
		}
	}

	// Pass 2: If album name is known and Pass 1 only found singles (or had a feat./title mismatch),
	// search by Artist + Album using entity=song (which indexes new releases faster than entity=album)
	// and strictly match both artist and album name.
	if strings.TrimSpace(artist) != "" && strings.TrimSpace(album) != "" {
		term := strings.TrimSpace(artist + " " + album)
		results := c.searchITunesSongs(ctx, term)
		albumMatches := rankITunesAlbumMatches(results, artist, album)
		if len(albumMatches) > 0 {
			if res.ArtworkURL == "" {
				res.ArtworkURL = upgradeITunesArt(albumMatches[0].ArtworkURL100)
			}
			if res.AlbumURL == "" {
				res.AlbumURL = stripQuery(albumMatches[0].CollectionViewURL)
			}
			if found, ok := c.findMotionInCandidates(ctx, albumMatches, seen, 2); ok {
				return found
			}
		}
	}

	// Pass 3: Deep static artwork digging if we still have no artwork at all
	// (e.g. mistagged game/movie OSTs, YouTube rips, or soundtrack compilations).
	if res.ArtworkURL == "" {
		if art := pickLooseArtwork(pass1Results, artist, cleanTitle); art != "" {
			res.ArtworkURL = art
		}
	}
	if res.ArtworkURL == "" && strings.TrimSpace(artist) != "" {
		artistResults := c.searchITunesSongs(ctx, strings.TrimSpace(artist))
		if art := pickLooseArtwork(artistResults, artist, cleanTitle); art != "" {
			res.ArtworkURL = art
		}
	}
	if res.ArtworkURL == "" && cleanTitle != "" {
		titleResults := c.searchITunesSongs(ctx, cleanTitle)
		if art := pickLooseArtwork(titleResults, artist, cleanTitle); art != "" {
			res.ArtworkURL = art
		}
	}

	return res
}

// pickLooseArtwork finds the best static cover art from iTunes results when strict matching found nothing.
func pickLooseArtwork(results []itunesTrack, artist, title string) string {
	wantArtist := normalizeKey(artist)
	wantTitle := normalizeKey(title)

	bestArt := ""
	bestScore := 0

	for _, r := range results {
		if r.ArtworkURL100 == "" {
			continue
		}
		ra := normalizeKey(r.ArtistName)
		rt := normalizeKey(r.TrackName)
		rc := normalizeKey(r.CollectionName)

		score := 0
		if wantTitle != "" {
			if rt == wantTitle {
				score += 50
			} else if strings.Contains(rt, wantTitle) || strings.Contains(wantTitle, rt) {
				score += 25
			}
		}
		if wantArtist != "" {
			if ra == wantArtist || rc == wantArtist {
				score += 45
			} else if strings.Contains(ra, wantArtist) || strings.Contains(wantArtist, ra) ||
				strings.Contains(rc, wantArtist) || strings.Contains(wantArtist, rc) {
				score += 30
			}
		}
		if score > bestScore {
			bestScore = score
			bestArt = upgradeITunesArt(r.ArtworkURL100)
		}
	}
	if bestScore >= 25 {
		return bestArt
	}
	return ""
}

func (c *AppleMusicClient) searchITunesSongs(ctx context.Context, term string) []itunesTrack {
	searchURL := fmt.Sprintf(
		"https://itunes.apple.com/search?term=%s&media=music&entity=song&limit=10",
		url.QueryEscape(term),
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, searchURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}

	var parsed itunesSearchResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil
	}
	return parsed.Results
}

func (c *AppleMusicClient) findMotionInCandidates(ctx context.Context, candidates []itunesTrack, seen map[string]bool, maxChecks int) (AppleMusicResult, bool) {
	checked := 0
	for _, cand := range candidates {
		albumURL := stripQuery(cand.CollectionViewURL)
		if albumURL == "" || seen[albumURL] {
			continue
		}
		seen[albumURL] = true
		checked++

		motionURL := c.fetchMotionFromAlbumPage(ctx, albumURL)
		if motionURL != "" {
			return AppleMusicResult{
				MotionURL:  motionURL,
				AlbumURL:   albumURL,
				ArtworkURL: upgradeITunesArt(cand.ArtworkURL100),
			}, true
		}
		if checked >= maxChecks {
			break
		}
	}
	return AppleMusicResult{}, false
}

func rankITunesAlbumMatches(results []itunesTrack, artist, album string) []itunesTrack {
	wantArtist := normalizeKey(artist)
	wantAlbum := normalizeKey(album)
	if wantArtist == "" || wantAlbum == "" {
		return nil
	}

	type scored struct {
		track itunesTrack
		score int
	}
	var list []scored

	for _, r := range results {
		ra := normalizeKey(r.ArtistName)
		rc := normalizeKey(r.CollectionName)

		artistScore := 0
		if ra == wantArtist {
			artistScore = 50
		} else if strings.Contains(ra, wantArtist) || strings.Contains(wantArtist, ra) {
			artistScore = 25
		}

		albumScore := 0
		if rc == wantAlbum {
			albumScore = 60
		} else if strings.Contains(rc, wantAlbum) || strings.Contains(wantAlbum, rc) {
			albumScore = 35
		}

		if artistScore == 0 || albumScore == 0 {
			continue
		}

		score := artistScore + albumScore
		if !strings.Contains(strings.ToLower(r.CollectionName), "- single") {
			score += 10
		}
		list = append(list, scored{track: r, score: score})
	}

	sort.SliceStable(list, func(i, j int) bool {
		return list[i].score > list[j].score
	})

	out := make([]itunesTrack, len(list))
	for i, s := range list {
		out[i] = s.track
	}
	return out
}

func (c *AppleMusicClient) fetchMotionFromAlbumPage(ctx context.Context, albumURL string) string {
	pageReq, err := http.NewRequestWithContext(ctx, http.MethodGet, albumURL, nil)
	if err != nil {
		return ""
	}
	pageReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	pageReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	pageReq.Header.Set("Accept-Language", "en-US,en;q=0.9")

	pageResp, err := c.httpClient.Do(pageReq)
	if err != nil {
		return ""
	}
	pageBody, err := io.ReadAll(io.LimitReader(pageResp.Body, 4*1024*1024))
	pageResp.Body.Close()
	if err != nil || pageResp.StatusCode != http.StatusOK {
		return ""
	}

	return extractAppleMotionURL(string(pageBody))
}

func rankITunesMatches(results []itunesTrack, artist, title, album string) []itunesTrack {
	wantArtist := normalizeKey(artist)
	wantTitle := normalizeKey(title)
	wantAlbum := normalizeKey(album)

	type scored struct {
		track itunesTrack
		score int
	}
	var list []scored

	for _, r := range results {
		ra := normalizeKey(r.ArtistName)
		rt := normalizeKey(cleanSearchTitle(r.TrackName))
		if rt == "" {
			rt = normalizeKey(r.TrackName)
		}
		rc := normalizeKey(r.CollectionName)

		artistScore := 0
		if wantArtist != "" {
			if ra == wantArtist {
				artistScore = 50
			} else if strings.Contains(ra, wantArtist) || strings.Contains(wantArtist, ra) {
				artistScore = 30
			} else if rc == wantArtist || strings.Contains(rc, wantArtist) {
				// Soundtrack / game / movie artist tags (e.g. "Jet Set Radio" -> "Jet Set Radio Future", "Shrek" -> "Shrek 2")
				artistScore = 35
			}
		}

		titleScore := 0
		if wantTitle != "" {
			if rt == wantTitle {
				titleScore = 60
			} else if strings.Contains(rt, wantTitle) || strings.Contains(wantTitle, rt) {
				titleScore = 35
			}
		}

		// Strictly require BOTH artist/soundtrack and track title to match so we never pull a different album.
		if artistScore == 0 || titleScore == 0 {
			continue
		}

		score := artistScore + titleScore
		if wantAlbum != "" {
			if rc == wantAlbum {
				score += 60
			} else if strings.Contains(rc, wantAlbum) || strings.Contains(wantAlbum, rc) {
				score += 35
			}
		}
		// Prefer full albums over "- Single" since full albums more often have animated art
		if !strings.Contains(strings.ToLower(r.CollectionName), "- single") {
			score += 5
		}
		list = append(list, scored{track: r, score: score})
	}

	sort.SliceStable(list, func(i, j int) bool {
		return list[i].score > list[j].score
	})

	out := make([]itunesTrack, len(list))
	for i, s := range list {
		out[i] = s.track
	}
	return out
}

func extractAppleMotionURL(doc string) string {
	// Priority 1: Explicit 1:1 square motion artwork in embedded JSON
	if m := reSquareMotionJSON.FindStringSubmatch(doc); len(m) > 1 {
		return unescapeAppleURL(m[1])
	}

	// Priority 2: <amp-ambient-video src="...m3u8">
	if m := reAmpAmbientVideo.FindStringSubmatch(doc); len(m) > 1 {
		return unescapeAppleURL(m[1])
	}

	// Priority 3: Any Apple .m3u8 URL, preferring square 1x1 variants over tall 3x4
	matches := reAnyAppleM3U8.FindAllString(doc, 30)
	var fallback string
	for _, raw := range matches {
		u := unescapeAppleURL(raw)
		lu := strings.ToLower(u)
		if strings.Contains(lu, "1x1") || strings.Contains(lu, "square") || strings.Contains(lu, "_s.") || strings.Contains(lu, "s_") {
			return u
		}
		if fallback == "" && !strings.Contains(lu, "3x4") && !strings.Contains(lu, "tall") {
			fallback = u
		}
	}
	if fallback != "" {
		return fallback
	}
	if len(matches) > 0 {
		return unescapeAppleURL(matches[0])
	}
	return ""
}

func unescapeAppleURL(s string) string {
	s = strings.ReplaceAll(s, `\/`, `/`)
	s = strings.ReplaceAll(s, `\u002F`, `/`)
	s = strings.ReplaceAll(s, `\u0026`, `&`)
	return strings.TrimSpace(s)
}

func upgradeITunesArt(u string) string {
	u = strings.TrimSpace(u)
	if u == "" {
		return ""
	}
	return reITunesArtSize.ReplaceAllString(u, "/600x600bb.")
}

func stripQuery(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func normalizeKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}
