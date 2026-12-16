package main

// Per-user rate limits on the actions anyone signed in can take on maps they
// don't own: creating maps, forks, pull requests and discussions, and
// commenting. They keep one account from flooding the site or other people's
// notifications. Counts live in memory, so a restart resets them.

import (
	"fmt"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

type rateRule struct {
	Name   string
	Max    int
	Window time.Duration
	What   string // for the error message
}

var (
	// maps, forks, pull requests and discussions
	rateCreate = rateRule{Name: "create", Max: 30, Window: time.Hour, What: "new maps, forks, pull requests and discussions"}
	// comments and reviews on pull requests and discussions
	rateComment = rateRule{Name: "comment", Max: 60, Window: 10 * time.Minute, What: "comments"}
)

type rateLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time // "<rule>/<user>" -> recent hits, oldest first
}

func newRateLimiter() *rateLimiter { return &rateLimiter{hits: map[string][]time.Time{}} }

// take records a hit for userId under rule at now, unless the user is already
// at the limit; then it returns false and how long until the next one fits.
func (l *rateLimiter) take(rule rateRule, userId string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	key := rule.Name + "/" + userId
	cutoff := now.Add(-rule.Window)
	recent := l.hits[key]
	i := 0
	for i < len(recent) && !recent[i].After(cutoff) {
		i++
	}
	recent = recent[i:]
	if len(recent) >= rule.Max {
		l.hits[key] = recent
		return false, recent[0].Add(rule.Window).Sub(now)
	}
	l.hits[key] = append(recent, now)
	return true, 0
}

// full says whether key is already at rule's limit, without recording a hit.
func (l *rateLimiter) full(rule rateRule, key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-rule.Window)
	n := 0
	for _, t := range l.hits[rule.Name+"/"+key] {
		if t.After(cutoff) {
			n++
		}
	}
	return n >= rule.Max
}

// prune forgets keys with no hit in the last day (no rule's window is longer).
func (l *rateLimiter) prune(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k, hits := range l.hits {
		if len(hits) == 0 || now.Sub(hits[len(hits)-1]) > 24*time.Hour {
			delete(l.hits, k)
		}
	}
}

// clientIP is who sent r. Behind the site's proxy (a request from this
// machine or a private network) it's the address the proxy added last to
// X-Forwarded-For; earlier entries come from the client and can be made up.
func clientIP(r *http.Request) string {
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	if p := net.ParseIP(ip); p != nil && (p.IsLoopback() || p.IsPrivate()) {
		if fwd := r.Header.Get("X-Forwarded-For"); fwd != "" {
			parts := strings.Split(fwd, ",")
			if last := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(last) != nil {
				return last
			}
		}
	}
	return ip
}

// tooMany writes a 429 for rule.
func tooMany(w http.ResponseWriter, rule rateRule, wait time.Duration) {
	mins := int(math.Ceil(wait.Minutes()))
	if mins < 1 {
		mins = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	writeError(w, http.StatusTooManyRequests, fmt.Errorf("slow down: that's the limit on %s for now. Try again in %d minute%s", rule.What, mins, plural(mins)))
}

// allowEveryone is allow without the site admin's pass: for AI apps, where a
// leaked admin token mustn't be able to flood the site.
func (h mapHandlers) allowEveryone(w http.ResponseWriter, r *http.Request, rule rateRule) bool {
	userId := requestUserId(r)
	if userId == "" || h.limits == nil {
		return true
	}
	ok, wait := h.limits.take(rule, userId, h.clock.Now())
	if !ok {
		tooMany(w, rule, wait)
	}
	return ok
}

// atLimit says, with a 429, when the caller is already at rule's limit. It
// records nothing: call allow once the request turns out to be worth counting.
func (h mapHandlers) atLimit(w http.ResponseWriter, r *http.Request, rule rateRule) bool {
	userId := requestUserId(r)
	if userId == "" || h.limits == nil || !h.limits.full(rule, userId, h.clock.Now()) {
		return false
	}
	admin := false
	h.db.View(func(tx *bolt.Tx) error {
		admin = isSiteAdminTx(tx, userId) && !isAIRequest(r.Context())
		return nil
	})
	if admin {
		return false
	}
	tooMany(w, rule, rule.Window)
	return true
}

// allow applies rule to the signed-in caller. When they're over the limit it
// writes a 429 and returns false. Anonymous callers and the site admin pass
// (handlers turn anonymous writes away themselves).
func (h mapHandlers) allow(w http.ResponseWriter, r *http.Request, rule rateRule) bool {
	userId := requestUserId(r)
	if userId == "" || h.limits == nil {
		return true
	}
	if isAIRequest(r.Context()) { // AI apps get no admin pass
		return h.allowEveryone(w, r, rule)
	}
	admin := false
	h.db.View(func(tx *bolt.Tx) error {
		u, err := getUserRx(tx, userId)
		admin = err == nil && u.Role == KeyAdmin
		return nil
	})
	if admin {
		return true
	}
	ok, wait := h.limits.take(rule, userId, h.clock.Now())
	if ok {
		return true
	}
	tooMany(w, rule, wait)
	return false
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
