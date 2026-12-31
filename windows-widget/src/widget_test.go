package main

import (
	"image"
	"image/color"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestParseListenBrainzPlayingNow(t *testing.T) {
	raw := []byte(`{
		"payload": {
			"count": 1,
			"playing_now": true,
			"user_id": "HarperSeemsCool",
			"listens": [
				{
					"playing_now": true,
					"track_metadata": {
						"artist_name": "Tame Impala",
						"track_name": "'Cause I'm a Man",
						"release_name": "Currents",
						"additional_info": {
							"release_mbid": "11111111-1111-1111-1111-111111111111",
							"caa_release_mbid": "22222222-2222-2222-2222-222222222222",
							"submission_client": "ListeningBox"
						}
					}
				}
			]
		}
	}`)

	tr, found, err := parseListenBrainzJSON(raw, 200, "HarperSeemsCool", true)
	if err != nil || !found {
		t.Fatalf("expected found track, got found=%v err=%v", found, err)
	}
	if !tr.NowPlaying {
		t.Fatalf("expected NowPlaying=true")
	}
	if tr.Artist != "Tame Impala" || tr.Title != "'Cause I'm a Man" || tr.Album != "Currents" {
		t.Fatalf("unexpected track metadata: %+v", tr)
	}
	if tr.ReleaseMBID != "22222222-2222-2222-2222-222222222222" {
		t.Fatalf("expected caa_release_mbid preferred, got %q", tr.ReleaseMBID)
	}
}

func TestParseListenBrainzEmptyAndErrors(t *testing.T) {
	empty := []byte(`{"payload": {"count": 0, "playing_now": true, "listens": []}}`)
	_, found, err := parseListenBrainzJSON(empty, 200, "HarperSeemsCool", true)
	if err != nil || found {
		t.Fatalf("expected found=false err=nil for empty playing-now, got found=%v err=%v", found, err)
	}

	notFound := []byte(`{"code": 404, "error": "Cannot find user: nobody"}`)
	_, _, err = parseListenBrainzJSON(notFound, 404, "nobody", true)
	if err == nil {
		t.Fatalf("expected error for 404 user")
	}
}

func TestRenderCanvasAndIcon(t *testing.T) {
	w, h := 240, 240
	buf := make([]byte, w*h*4)

	RenderCanvas(buf, w, h, nil, true, true, false, false, 0.5)
	if buf[3] != 255 {
		t.Fatalf("expected opaque pixel alpha, got %d", buf[3])
	}

	src := image.NewRGBA(image.Rect(0, 0, 120, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 120; x++ {
			src.SetRGBA(x, y, color.RGBA{R: 200, G: 80, B: 40, A: 255})
		}
	}
	RenderCanvas(buf, w, h, src, true, false, true, true, 0.0)
	if buf[(h/4*w+w/2)*4+2] == 0 {
		t.Fatalf("expected red channel from cover art to be rendered")
	}

	icon := GenerateAppIconBGRA(32)
	if len(icon) != 32*32*4 {
		t.Fatalf("unexpected icon length: %d", len(icon))
	}
	if icon[(16*32+16)*4+3] != 255 {
		t.Fatalf("expected center of icon to be opaque")
	}
}

func TestConfigSanitize(t *testing.T) {
	cfg := Config{PollIntervalSec: 1, Size: 50, Opacity: 10}
	cfg.Sanitize()
	if cfg.PollIntervalSec != 3 || cfg.Size != 120 || cfg.Opacity != 80 {
		t.Fatalf("unexpected sanitized config: %+v", cfg)
	}
	cfg.Username = "HarperSeemsCool"
	if !cfg.IsConfigured() {
		t.Fatalf("expected username-only config to be configured")
	}
}

func TestExtractAppleMotionURL(t *testing.T) {
	jsonDoc := `{"editorialVideo":{"motionDetailSquare":{"previewFrame":{"width":1080,"height":1080,"url":"https://is1-ssl.mzstatic.com/image/thumb/a.jpg"},"video":"https:\/\/mvod.itunes.apple.com\/itunes-assets\/HLSVideo\/v4\/aa\/bb\/cc\/P_1x1.m3u8"}}}`
	if got := extractAppleMotionURL(jsonDoc); got != "https://mvod.itunes.apple.com/itunes-assets/HLSVideo/v4/aa/bb/cc/P_1x1.m3u8" {
		t.Fatalf("unexpected JSON motion URL with nested previewFrame: %q", got)
	}

	ampDoc := `<amp-ambient-video class="artwork" src="https://mvod.itunes.apple.com/itunes-assets/test/square.m3u8"></amp-ambient-video>`
	if got := extractAppleMotionURL(ampDoc); got != "https://mvod.itunes.apple.com/itunes-assets/test/square.m3u8" {
		t.Fatalf("unexpected amp-ambient-video URL: %q", got)
	}

	tallAndSquare := `https://mvod.itunes.apple.com/a/tall_3x4.m3u8 and https://mvod.itunes.apple.com/a/video_1x1.m3u8`
	if got := extractAppleMotionURL(tallAndSquare); got != "https://mvod.itunes.apple.com/a/video_1x1.m3u8" {
		t.Fatalf("expected 1x1 square variant, got %q", got)
	}
}

func TestRewriteM3U8AndProxyAllowlist(t *testing.T) {
	base, _ := url.Parse("https://mvod.itunes.apple.com/assets/master.m3u8")
	playlist := "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4.0,\nseg01.m4s\n"
	got := rewriteM3U8(playlist, base, "http://127.0.0.1:9999")

	if !strings.Contains(got, `URI="http://127.0.0.1:9999/proxy?u=https%3A%2F%2Fmvod.itunes.apple.com%2Fassets%2Finit.mp4"`) {
		t.Fatalf("expected EXT-X-MAP URI rewritten, got:\n%s", got)
	}
	if !strings.Contains(got, "http://127.0.0.1:9999/proxy?u=https%3A%2F%2Fmvod.itunes.apple.com%2Fassets%2Fseg01.m4s") {
		t.Fatalf("expected segment URL rewritten, got:\n%s", got)
	}

	master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=2000000,CODECS=\"hvc1.1.6.L93.90\"\nhevc.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=1500000,CODECS=\"avc1.64001f\"\navc.m3u8\n"
	gotMaster := rewriteM3U8(master, base, "http://127.0.0.1:9999")
	if strings.Contains(gotMaster, "hevc.m3u8") {
		t.Fatalf("expected HEVC variant filtered when AVC is present, got:\n%s", gotMaster)
	}
	if !strings.Contains(gotMaster, "avc.m3u8") {
		t.Fatalf("expected AVC variant kept, got:\n%s", gotMaster)
	}

	if !isAllowedProxyHost("mvod.itunes.apple.com") || !isAllowedProxyHost("coverartarchive.org") {
		t.Fatalf("expected Apple and Cover Art Archive hosts to be allowed")
	}
	if isAllowedProxyHost("evil.example.com") || isAllowedProxyHost("127.0.0.1") {
		t.Fatalf("expected non-media hosts to be rejected")
	}
}

func TestRankITunesMatchesRejectsWrongAlbum(t *testing.T) {
	results := []itunesTrack{
		{
			ArtistName:        "Tame Impala",
			TrackName:         "Feels Like We Only Go Backwards",
			CollectionName:    "Lonerism",
			CollectionViewURL: "https://music.apple.com/us/album/lonerism/1440811175",
		},
		{
			ArtistName:        "Tame Impala",
			TrackName:         "'Cause I'm a Man",
			CollectionName:    "Currents",
			CollectionViewURL: "https://music.apple.com/us/album/currents/1440838039",
		},
	}

	ranked := rankITunesMatches(results, "Tame Impala", "Cause I'm a Man", "Currents")
	if len(ranked) != 1 {
		t.Fatalf("expected only the matching track (not Lonerism), got %d: %+v", len(ranked), ranked)
	}
	if ranked[0].CollectionName != "Currents" {
		t.Fatalf("expected Currents, got %q", ranked[0].CollectionName)
	}
}

func TestRankITunesMatchesSoundtrackArtistTags(t *testing.T) {
	jsrf := []itunesTrack{
		{
			ArtistName:     "Hideki Naganuma",
			TrackName:      "Fly Like a Butterfly",
			CollectionName: "Jet Set Radio Future Sega (Original Tracks)",
			ArtworkURL100:  "https://is1-ssl.mzstatic.com/image/thumb/jsrf/100x100bb.jpg",
		},
	}
	got := rankITunesMatches(jsrf, "Jet Set Radio", "Fly Like a Butterfly", "")
	if len(got) != 1 || got[0].CollectionName != "Jet Set Radio Future Sega (Original Tracks)" {
		t.Fatalf("expected Jet Set Radio Future soundtrack match, got %+v", got)
	}

	shrek := []itunesTrack{
		{
			ArtistName:     "Counting Crows",
			TrackName:      "Accidentally In Love",
			CollectionName: "Shrek 2 (Original Motion Picture Soundtrack)",
			ArtworkURL100:  "https://is1-ssl.mzstatic.com/image/thumb/shrek2/100x100bb.jpg",
		},
	}
	got2 := rankITunesMatches(shrek, "Shrek", "Accidentally in Love", "")
	if len(got2) != 1 || got2[0].CollectionName != "Shrek 2 (Original Motion Picture Soundtrack)" {
		t.Fatalf("expected Shrek 2 soundtrack match, got %+v", got2)
	}
}

func TestScheduleQuietHours(t *testing.T) {
	clockCases := []struct {
		in   string
		want int
	}{
		{"09:00", 540},
		{"9:30", 570},
		{"17:30", 1050},
		{"9:00 AM", 540},
		{"5:30 PM", 1050},
		{"12:00 AM", 0},
		{"12:00 PM", 720},
		{"5pm", 1020},
	}
	for _, tc := range clockCases {
		got, ok := parseClockMinutes(tc.in)
		if !ok || got != tc.want {
			t.Fatalf("parseClockMinutes(%q) = (%d, %v), want (%d, true)", tc.in, got, ok, tc.want)
		}
	}

	pst := time.FixedZone("PST", -8*3600)
	cfg := DefaultConfig()
	cfg.ScheduleEnabled = true
	cfg.ActiveDays = [7]bool{false, true, true, true, true, true, false}
	cfg.ActiveStart = "9:00 AM"
	cfg.ActiveEnd = "5:00 PM"

	tueWork := time.Date(2026, 12, 15, 10, 30, 0, 0, pst)
	if cfg.IsQuietAt(tueWork) {
		t.Fatalf("expected Tuesday 10:30 AM PST to be active")
	}

	tueEvening := time.Date(2026, 12, 15, 18, 0, 0, 0, pst)
	if !cfg.IsQuietAt(tueEvening) {
		t.Fatalf("expected Tuesday 6:00 PM PST to be quiet")
	}

	satMorning := time.Date(2026, 12, 19, 11, 0, 0, 0, pst)
	if !cfg.IsQuietAt(satMorning) {
		t.Fatalf("expected Saturday 11:00 AM PST to be quiet")
	}

	cfg.ScheduleEnabled = false
	if cfg.IsQuietAt(satMorning) {
		t.Fatalf("expected disabled schedule to never be quiet")
	}
}
