package main

import (
	"context"
	"encoding/json"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type TrackInfo struct {
	Title       string
	Artist      string
	Album       string
	URL         string
	ReleaseMBID string
	NowPlaying  bool
	FetchedAt   time.Time
}

type ListenBrainzClient struct {
	httpClient   *http.Client
	cachedImgURL string
	cachedImg    image.Image
}

func NewListenBrainzClient() *ListenBrainzClient {
	return &ListenBrainzClient{
		httpClient: &http.Client{
			Timeout: 10 * time.Second,
		},
	}
}

type lbResponse struct {
	Code    int    `json:"code"`
	Error   string `json:"error"`
	Payload struct {
		Count      int        `json:"count"`
		PlayingNow bool       `json:"playing_now"`
		UserID     string     `json:"user_id"`
		Listens    []lbListen `json:"listens"`
	} `json:"payload"`
}

type lbListen struct {
	PlayingNow    bool `json:"playing_now"`
	TrackMetadata struct {
		ArtistName     string `json:"artist_name"`
		TrackName      string `json:"track_name"`
		ReleaseName    string `json:"release_name"`
		AdditionalInfo struct {
			ReleaseMBID    string `json:"release_mbid"`
			CAAReleaseMBID string `json:"caa_release_mbid"`
		} `json:"additional_info"`
		MBIDMapping struct {
			ReleaseMBID    string `json:"release_mbid"`
			CAAReleaseMBID string `json:"caa_release_mbid"`
		} `json:"mbid_mapping"`
	} `json:"track_metadata"`
}

// FetchLatestTrack queries ListenBrainz's public keyless API:
// 1. /1/user/<username>/playing-now for live playback
// 2. /1/user/<username>/listens?count=1 if nothing is currently playing
func (c *ListenBrainzClient) FetchLatestTrack(ctx context.Context, username string) (TrackInfo, error) {
	user := strings.TrimSpace(username)
	if user == "" {
		return TrackInfo{}, fmt.Errorf("username not set")
	}
	escaped := url.PathEscape(user)

	// 1. Check live playing-now
	nowURL := fmt.Sprintf("https://api.listenbrainz.org/1/user/%s/playing-now", escaped)
	tr, found, err := c.fetchEndpoint(ctx, nowURL, user, true)
	if err != nil {
		return TrackInfo{}, err
	}
	if found {
		return tr, nil
	}

	// 2. Fall back to most recent completed listen
	recentURL := fmt.Sprintf("https://api.listenbrainz.org/1/user/%s/listens?count=1", escaped)
	tr, found, err = c.fetchEndpoint(ctx, recentURL, user, false)
	if err != nil {
		return TrackInfo{}, err
	}
	if !found {
		return TrackInfo{}, fmt.Errorf("no recent listens found")
	}
	return tr, nil
}

func (c *ListenBrainzClient) fetchEndpoint(ctx context.Context, endpoint, username string, isPlayingNow bool) (TrackInfo, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return TrackInfo{}, false, err
	}
	req.Header.Set("User-Agent", "ListeningBoxDesktopWidget/2.0")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return TrackInfo{}, false, fmt.Errorf("network error: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return TrackInfo{}, false, err
	}

	return parseListenBrainzJSON(body, resp.StatusCode, username, isPlayingNow)
}

func parseListenBrainzJSON(body []byte, statusCode int, username string, isPlayingNow bool) (TrackInfo, bool, error) {
	var parsed lbResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		if statusCode == http.StatusNotFound {
			return TrackInfo{}, false, fmt.Errorf("user %q not found", username)
		}
		if statusCode != http.StatusOK {
			return TrackInfo{}, false, fmt.Errorf("HTTP %d from ListenBrainz", statusCode)
		}
		return TrackInfo{}, false, fmt.Errorf("invalid response: %w", err)
	}

	if statusCode == http.StatusNotFound {
		return TrackInfo{}, false, fmt.Errorf("user %q not found", username)
	}
	if parsed.Error != "" {
		return TrackInfo{}, false, fmt.Errorf("%s", parsed.Error)
	}
	if statusCode != http.StatusOK {
		return TrackInfo{}, false, fmt.Errorf("HTTP %d from ListenBrainz", statusCode)
	}

	if len(parsed.Payload.Listens) == 0 {
		return TrackInfo{}, false, nil
	}

	first := parsed.Payload.Listens[0]
	tm := first.TrackMetadata

	// Prefer caa_release_mbid (verified Cover Art Archive release) over release_mbid.
	mbid := firstNonEmpty(
		tm.AdditionalInfo.CAAReleaseMBID,
		tm.MBIDMapping.CAAReleaseMBID,
		tm.AdditionalInfo.ReleaseMBID,
		tm.MBIDMapping.ReleaseMBID,
	)

	profileURL := ""
	if username != "" {
		profileURL = "https://listenbrainz.org/user/" + url.PathEscape(username) + "/"
	}

	return TrackInfo{
		Title:       tm.TrackName,
		Artist:      tm.ArtistName,
		Album:       tm.ReleaseName,
		URL:         profileURL,
		ReleaseMBID: mbid,
		NowPlaying:  isPlayingNow || first.PlayingNow || parsed.Payload.PlayingNow,
		FetchedAt:   time.Now(),
	}, true, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func caaCoverURL(releaseMBID string) string {
	id := strings.TrimSpace(releaseMBID)
	if id == "" {
		return ""
	}
	return "https://coverartarchive.org/release/" + url.PathEscape(id) + "/front-500"
}

func (c *ListenBrainzClient) FetchImage(ctx context.Context, imgURL string) (image.Image, error) {
	if imgURL == "" {
		c.cachedImgURL = ""
		c.cachedImg = nil
		return nil, nil
	}
	if imgURL == c.cachedImgURL && c.cachedImg != nil {
		return c.cachedImg, nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imgURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "ListeningBoxDesktopWidget/2.0")
	req.Header.Set("Accept", "image/jpeg, image/png, image/gif")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("image HTTP %d", resp.StatusCode)
	}

	img, _, err := image.Decode(io.LimitReader(resp.Body, 8*1024*1024))
	if err != nil {
		return nil, err
	}

	c.cachedImgURL = imgURL
	c.cachedImg = img
	return img, nil
}
