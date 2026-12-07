package main

// Per-user rate limits on the actions anyone signed in can take on maps they
// don't own: creating maps, forks, pull requests and discussions, and
// commenting. They keep one account from flooding the site or other people's
// notifications. Counts live in memory, so a restart resets them.

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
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

// allow applies rule to the signed-in caller. When they're over the limit it
// writes a 429 and returns false. Anonymous callers and the site admin pass
// (handlers turn anonymous writes away themselves).
func (h mapHandlers) allow(w http.ResponseWriter, r *http.Request, rule rateRule) bool {
	userId := requestUserId(r)
	if userId == "" || h.limits == nil {
		return true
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
	mins := int(math.Ceil(wait.Minutes()))
	if mins < 1 {
		mins = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	writeError(w, http.StatusTooManyRequests, fmt.Errorf("slow down: that's the limit on %s for now. Try again in %d minute%s", rule.What, mins, plural(mins)))
	return false
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
