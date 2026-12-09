package main

// Sign-in errors: the auth library answers a failed callback with a generic
// message ("exchange failed") and logs the real reason (say, the provider
// saying the client secret expired). authLog keeps its recent log lines so a
// failed callback can show the person why, instead of quietly sending them on
// signed out.

import (
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"

	"github.com/go-pkgz/lgr"
)

type recentLog struct {
	mu    sync.Mutex
	lines []string
}

var authLog = &recentLog{}

func (l *recentLog) Logf(format string, args ...interface{}) {
	line := fmt.Sprintf(format, args...)
	l.mu.Lock()
	l.lines = append(l.lines, line)
	if len(l.lines) > 100 {
		l.lines = l.lines[len(l.lines)-100:]
	}
	l.mu.Unlock()
	lgr.Printf("%s", line)
}

// "<msg> - <err> - <status> - <ip> - <url> [caused by ...]", as go-pkgz/rest logs errors
var errLine = regexp.MustCompile(`^(.*?) - (.*) - \d{3} - `)

// reasonFor finds the logged error for the callback whose state is given.
func (l *recentLog) reasonFor(state string) string {
	if state == "" {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for i := len(l.lines) - 1; i >= 0; i-- {
		if !strings.Contains(l.lines[i], "state="+state) {
			continue
		}
		if m := errLine.FindStringSubmatch(l.lines[i]); m != nil {
			if m[2] == "no error" {
				return m[1]
			}
			return m[1] + ": " + m[2]
		}
	}
	return ""
}

// callbackFailure is why a callback the library answered with an error failed.
func callbackFailure(r *http.Request, rec *httptest.ResponseRecorder) string {
	q := r.URL.Query()
	if e := q.Get("error"); e != "" { // the provider sent the person back with an error
		if d := q.Get("error_description"); d != "" {
			return e + ": " + d
		}
		return e
	}
	if reason := authLog.reasonFor(q.Get("state")); reason != "" {
		return reason
	}
	return strings.TrimSpace(rec.Body.String())
}

// writeSignInFailure shows why signing in with provider failed.
func writeSignInFailure(w http.ResponseWriter, status int, provider, reason string, config ServerConfig) {
	lgr.Printf("WARN sign-in with %s failed: %s", provider, reason)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!DOCTYPE html><html><head><meta name="viewport" content="width=device-width, initial-scale=1"><title>Sign-in failed</title></head>
<body style="font-family:sans-serif;max-width:640px;margin:40px auto;padding:0 16px">
<h2>Signing in with %s didn't work</h2>
<p style="background:#fff1f0;border:1px solid #ffa39e;padding:12px;border-radius:6px;word-break:break-word"><code>%s</code></p>
<p><a href="%s/login">Back to sign in</a></p></body></html>`,
		html.EscapeString(provider), html.EscapeString(reason), html.EscapeString(config.FrontendURL()))
}
