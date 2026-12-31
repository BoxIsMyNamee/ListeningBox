package main

import (
	"bufio"
	_ "embed"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

//go:embed widget.html
var widgetHTML []byte

//go:embed hls.light.min.js
var hlsLightJS []byte

type LocalWebServer struct {
	listener   net.Listener
	server     *http.Server
	baseURL    string
	httpClient *http.Client
}

var reM3U8URIAttr = regexp.MustCompile(`URI="([^"]+)"`)

func StartLocalWebServer() (*LocalWebServer, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	s := &LocalWebServer{
		listener: ln,
		baseURL:  "http://" + ln.Addr().String(),
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
		},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/hls.light.min.js", s.handleHLS)
	mux.HandleFunc("/proxy", s.handleProxy)

	s.server = &http.Server{Handler: mux}
	go func() {
		_ = s.server.Serve(ln)
	}()

	return s, nil
}

func (s *LocalWebServer) BaseURL() string {
	return s.baseURL
}

func (s *LocalWebServer) ProxyURL(target string) string {
	if strings.TrimSpace(target) == "" {
		return ""
	}
	return s.baseURL + "/proxy?u=" + url.QueryEscape(target)
}

func (s *LocalWebServer) Close() {
	if s.server != nil {
		_ = s.server.Close()
	}
}

func (s *LocalWebServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(widgetHTML)
}

func (s *LocalWebServer) handleHLS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(hlsLightJS)
}

func isAllowedProxyHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	allowedSuffixes := []string{
		".apple.com",
		".mzstatic.com",
		".cdn-apple.com",
		".aaplimg.com",
		".fastly.net",
		".akamaized.net",
		".edgesuite.net",
		".akadns.net",
		".coverartarchive.org",
		".archive.org",
	}
	if h == "coverartarchive.org" || h == "raw.githubusercontent.com" {
		return true
	}
	for _, suf := range allowedSuffixes {
		if strings.HasSuffix(h, suf) {
			return true
		}
	}
	return false
}

func (s *LocalWebServer) handleProxy(w http.ResponseWriter, r *http.Request) {
	raw := strings.TrimSpace(r.URL.Query().Get("u"))
	if raw == "" {
		http.Error(w, "missing url", http.StatusBadRequest)
		return
	}
	target, err := url.Parse(raw)
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") || !isAllowedProxyHost(target.Hostname()) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	ct := resp.Header.Get("Content-Type")
	isM3U8 := strings.Contains(strings.ToLower(ct), "mpegurl") ||
		strings.HasSuffix(strings.ToLower(target.Path), ".m3u8")

	w.Header().Set("Access-Control-Allow-Origin", "*")

	if isM3U8 && resp.StatusCode == http.StatusOK {
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		if err != nil {
			http.Error(w, "read error", http.StatusBadGateway)
			return
		}
		rewritten := rewriteM3U8(string(body), target, s.baseURL)
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = io.WriteString(w, rewritten)
		return
	}

	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		w.Header().Set("Content-Range", cr)
	}
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 32*1024*1024))
}

// rewriteM3U8 resolves every relative/absolute playlist, segment, and EXT-X-MAP URI
// against baseTarget and routes it through our local /proxy?u=... endpoint.
// For master playlists containing both H.264 (avc1) and HEVC (hvc1/hev1) variants,
// HEVC variants are dropped so Windows 11 WebView2 always decodes H.264 cleanly.
func rewriteM3U8(playlist string, baseTarget *url.URL, proxyBase string) string {
	resolve := func(ref string) string {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return ref
		}
		u, err := url.Parse(ref)
		if err != nil {
			return ref
		}
		abs := baseTarget.ResolveReference(u).String()
		return proxyBase + "/proxy?u=" + url.QueryEscape(abs)
	}

	var lines []string
	scanner := bufio.NewScanner(strings.NewReader(playlist))
	hasAVC := false
	for scanner.Scan() {
		line := scanner.Text()
		lines = append(lines, line)
		low := strings.ToLower(line)
		if strings.HasPrefix(low, "#ext-x-stream-inf:") && strings.Contains(low, "avc1") {
			hasAVC = true
		}
	}

	var out strings.Builder
	skipNextURI := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			out.WriteString("\n")
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			low := strings.ToLower(trimmed)
			if hasAVC && strings.HasPrefix(low, "#ext-x-stream-inf:") &&
				(strings.Contains(low, "hvc1") || strings.Contains(low, "hev1")) {
				skipNextURI = true
				continue
			}
			// Rewrite URI="..." inside tags like #EXT-X-MAP:URI="..." or #EXT-X-MEDIA
			rewritten := reM3U8URIAttr.ReplaceAllStringFunc(line, func(match string) string {
				sub := reM3U8URIAttr.FindStringSubmatch(match)
				if len(sub) < 2 {
					return match
				}
				return fmt.Sprintf(`URI="%s"`, resolve(sub[1]))
			})
			out.WriteString(rewritten)
			out.WriteString("\n")
			continue
		}
		if skipNextURI {
			skipNextURI = false
			continue
		}
		out.WriteString(resolve(trimmed))
		out.WriteString("\n")
	}
	return out.String()
}
