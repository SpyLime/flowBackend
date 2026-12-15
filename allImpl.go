package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// youTubeHosts are the only hosts the server will fetch video pages from, so a
// caller can't make it request anything else (internal addresses included).
var youTubeHosts = map[string]bool{
	"youtube.com": true, "www.youtube.com": true, "m.youtube.com": true, "youtu.be": true,
}

// isYouTubeURL reports whether u is an http(s) link to YouTube.
func isYouTubeURL(u *url.URL) bool {
	return u != nil && (u.Scheme == "https" || u.Scheme == "http") && u.User == nil &&
		youTubeHosts[strings.ToLower(u.Hostname())] && (u.Port() == "" || u.Port() == "443" || u.Port() == "80")
}

// youTubeClient fetches from YouTube only: redirects elsewhere are refused.
var youTubeClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if !isYouTubeURL(req.URL) {
			return fmt.Errorf("redirect to %s refused", req.URL.Hostname())
		}
		return nil
	},
}

// fetchClipTitle fetches the title for a YouTube clip
func fetchClipTitle(encodedClipURL string) (string, error) {
	// Decode URL if path-encoded
	clipURL, err := url.PathUnescape(encodedClipURL)
	if err != nil {
		return "", fmt.Errorf("invalid clip URL: %w", err)
	}
	parsed, err := url.Parse(clipURL)
	if err != nil || !isYouTubeURL(parsed) {
		return "", fmt.Errorf("not a YouTube link")
	}

	// Build the request with browser-like headers
	req, err := http.NewRequest("GET", clipURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) "+
		"AppleWebKit/537.36 (KHTML, like Gecko) Chrome/114.0.0.0 Safari/537.36")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/webp,*/*;q=0.8")

	resp, err := youTubeClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to fetch page: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("YouTube returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return "", fmt.Errorf("failed to read body: %w", err)
	}

	// Extract title from <meta name="title" content="...">
	re := regexp.MustCompile(`<meta\s+name="title"\s+content="([^"]+)"`)
	matches := re.FindSubmatch(body)
	if len(matches) >= 2 {
		title := string(matches[1])
		return title, nil
	}

	return "", fmt.Errorf("could not find title in page")
}
