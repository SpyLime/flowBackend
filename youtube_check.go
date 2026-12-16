package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A node's video is stored as a YouTube video id, optionally with the second
// it starts at ("dQw4w9WgXcQ?start=90"), or as a full clip URL; this matches
// toStoredLink in the frontend's utils/youtube.ts.

var (
	clipLinkRe  = regexp.MustCompile(`^https?://(www\.)?youtube\.com/clip/([a-zA-Z0-9_-]+)`)
	videoIdRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	videoPathRe = regexp.MustCompile(`^/(shorts|embed|live)/`)
	hmsRe       = regexp.MustCompile(`^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$`)
)

// parseSeconds reads "90", "90s", "1m30s" or "1h2m3s"; 0 if it isn't a time.
func parseSeconds(t string) int {
	if t == "" {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(t, "s")); err == nil && n >= 0 {
		return n
	}
	m := hmsRe.FindStringSubmatch(t)
	if m == nil || m[0] == "" {
		return 0
	}
	n := func(s string) int { v, _ := strconv.Atoi(s); return v }
	return n(m[1])*3600 + n(m[2])*60 + n(m[3])
}

// storedYouTubeLink is how a pasted YouTube link is saved on a node, or false
// if it isn't a link to a YouTube video.
func storedYouTubeLink(link string) (string, bool) {
	link = strings.TrimSpace(link)
	if clipLinkRe.MatchString(link) {
		return link, true
	}
	if !regexp.MustCompile(`(?i)^https?://`).MatchString(link) {
		link = "https://" + link
	}
	u, err := url.Parse(link)
	if err != nil {
		return "", false
	}
	host := strings.TrimPrefix(strings.TrimPrefix(strings.ToLower(u.Hostname()), "www."), "m.")
	id := ""
	switch host {
	case "youtube.com":
		if u.Path == "/watch" {
			id = u.Query().Get("v")
		} else if videoPathRe.MatchString(u.Path) {
			if parts := strings.Split(u.Path, "/"); len(parts) > 2 {
				id = parts[2]
			}
		}
	case "youtu.be":
		id = strings.Split(strings.TrimPrefix(u.Path, "/"), "/")[0]
	}
	if !videoIdRe.MatchString(id) {
		return "", false
	}
	t := u.Query().Get("t")
	if t == "" {
		t = u.Query().Get("start")
	}
	if t == "" {
		frag, _ := url.ParseQuery(u.Fragment)
		t = frag.Get("t")
	}
	if s := parseSeconds(t); s > 0 {
		return fmt.Sprintf("%s?start=%d", id, s), true
	}
	return id, true
}

// watchURLOf is the page on YouTube for a stored link.
func watchURLOf(stored string) string {
	if clipLinkRe.MatchString(stored) {
		return stored
	}
	return "https://www.youtube.com/watch?v=" + strings.SplitN(stored, "?", 2)[0]
}

type videoCheck struct {
	Found bool
	Title string
	Err   error // YouTube couldn't be asked; Found says nothing
}

// videoLookup asks YouTube about a stored link. Tests replace it.
var videoLookup = oembedLookup

// oembedLookup uses YouTube's oEmbed endpoint: 200 is a video (with its
// title), 401/403 a video that can't be embedded, 400/404 no video.
func oembedLookup(stored string) videoCheck {
	q := url.Values{"format": {"json"}, "url": {watchURLOf(stored)}}
	resp, err := youTubeClient.Get("https://www.youtube.com/oembed?" + q.Encode())
	if err != nil {
		return videoCheck{Err: err}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var body struct {
			Title string `json:"title"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body)
		return videoCheck{Found: true, Title: body.Title}
	case http.StatusUnauthorized, http.StatusForbidden:
		return videoCheck{Found: true}
	case http.StatusBadRequest, http.StatusNotFound:
		if clipLinkRe.MatchString(stored) { // oEmbed may not know clips; their page does
			if title, err := fetchClipTitle(url.PathEscape(stored)); err == nil {
				return videoCheck{Found: true, Title: title}
			}
		}
		return videoCheck{Found: false}
	default:
		return videoCheck{Err: fmt.Errorf("YouTube answered %d", resp.StatusCode)}
	}
}

// Answers are cached for a day, so checking a document again (preview, then
// import) asks YouTube once.
var videoCache = struct {
	sync.Mutex
	m map[string]cachedCheck
}{m: map[string]cachedCheck{}}

type cachedCheck struct {
	videoCheck
	at time.Time
}

const (
	videoCacheFor = 24 * time.Hour
	videoCacheMax = 5000
	videoCheckers = 4
)

func checkVideo(stored string) videoCheck {
	now := time.Now()
	videoCache.Lock()
	c, ok := videoCache.m[stored]
	videoCache.Unlock()
	if ok && now.Sub(c.at) < videoCacheFor {
		return c.videoCheck
	}
	r := videoLookup(stored)
	if r.Err == nil {
		videoCache.Lock()
		if len(videoCache.m) >= videoCacheMax {
			videoCache.m = map[string]cachedCheck{}
		}
		videoCache.m[stored] = cachedCheck{r, now}
		videoCache.Unlock()
	}
	return r
}

// checkVideos checks stored links a few at a time; results match links.
func checkVideos(links []string) []videoCheck {
	out := make([]videoCheck, len(links))
	sem := make(chan struct{}, videoCheckers)
	var wg sync.WaitGroup
	for i, l := range links {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, l string) {
			defer func() { <-sem; wg.Done() }()
			out[i] = checkVideo(l)
		}(i, l)
	}
	wg.Wait()
	return out
}
