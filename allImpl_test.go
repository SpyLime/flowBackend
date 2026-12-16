package main

import (
	"net/url"
	"strings"
	"testing"
)

// only run locally
func TestFetchClipTitle(t *testing.T) {
	// clipURL := "https://youtube.com/clip/UgkxbG8R2t72qb0l7FWcaBW9r-hU3kGPf-ms"

	// title, err := fetchClipTitle(clipURL)
	// if err != nil {
	// 	t.Fatalf("unexpected error: %v", err)
	// }

	// // Simple validation: title should not be empty and should contain a known part of the clip ID
	// if title == "" {
	// 	t.Fatalf("got empty title, expected non-empty")
	// }
	// if !strings.Contains(title, "clip") && !strings.Contains(title, "Clip") {
	// 	t.Logf("Note: title does not contain 'clip'; actual title: %q", title)
	// }

	// t.Logf("Clip title: %s", title)
}

func TestFetchClipTitleRefusesOtherHosts(t *testing.T) {
	for _, u := range []string{
		"http://169.254.169.254/latest/meta-data/",
		"http://localhost:8080/admin/backup",
		"https://evil.example/youtube.com",
		"https://youtube.com.evil.example/clip/x",
		"https://user@youtube.com/clip/x",
		"https://youtube.com:8080/clip/x",
		"file:///etc/passwd",
		"ftp://youtube.com/x",
	} {
		_, err := fetchClipTitle(url.PathEscape(u))
		if err == nil || !strings.Contains(err.Error(), "not a YouTube link") {
			t.Errorf("%s: got %v, want refusal", u, err)
		}
	}
}

func TestIsYouTubeURL(t *testing.T) {
	for u, want := range map[string]bool{
		"https://www.youtube.com/watch?v=abc": true,
		"https://youtu.be/abc":                true,
		"https://m.youtube.com/shorts/abc":    true,
		"https://YouTube.com/clip/abc":        true,
		"https://vimeo.com/123":               false,
		"https://youtube.com.example/":        false,
	} {
		p, _ := url.Parse(u)
		if got := isYouTubeURL(p); got != want {
			t.Errorf("%s: got %v want %v", u, got, want)
		}
	}
}
