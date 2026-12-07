package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-pkgz/auth/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRateLimiterWindow(t *testing.T) {
	l := newRateLimiter()
	rule := rateRule{Name: "x", Max: 2, Window: time.Minute}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ok, _ := l.take(rule, "u", t0)
	assert.True(t, ok)
	ok, _ = l.take(rule, "u", t0.Add(10*time.Second))
	assert.True(t, ok)
	ok, wait := l.take(rule, "u", t0.Add(20*time.Second))
	assert.False(t, ok)
	assert.Equal(t, 40*time.Second, wait, "until the oldest hit leaves the window")
	ok, _ = l.take(rule, "other", t0.Add(20*time.Second))
	assert.True(t, ok, "limits are per user")
	ok, _ = l.take(rule, "u", t0.Add(61*time.Second))
	assert.True(t, ok, "the first hit has left the window")
}

func TestRateLimits(t *testing.T) {
	f := newForkFixture(t, "ratelimits")
	base := "/api/v1/maps/" + f.up.ID + "/discussions"

	for i := 0; i < rateCreate.Max; i++ {
		require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Q"}, nil), "discussion %d", i)
		f.clock.Tick()
	}
	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(NewDiscussion{Title: "one too many"})
	req := httptest.NewRequest(http.MethodPost, base, &buf)
	jwt, _ := createUserToken(token.User{ID: "google_bob", Name: "google_bob"}, f.secret)
	req.AddCookie(&http.Cookie{Name: "flow_jwt", Value: jwt})
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Contains(t, rec.Body.String(), "slow down")
	assert.Equal(t, "3600", rec.Header().Get("Retry-After"))
	// the same budget covers forks, pull requests and new maps
	assert.Equal(t, http.StatusTooManyRequests, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/forks", "google_bob", ForkRequest{}, nil))
	assert.Equal(t, http.StatusTooManyRequests, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Spam"}, nil))

	// other people and the site admin aren't affected; comments have their own budget
	assert.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_alice", NewDiscussion{Title: "Fine"}, nil))
	for i := 0; i < rateCreate.Max+5; i++ {
		require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_admin", NewDiscussion{Title: "Admin"}, nil))
	}
	assert.Equal(t, http.StatusOK, f.do(http.MethodPost, base+"/1/comments", "google_bob", map[string]string{"body": "still here"}, nil))

	// an hour later bob can post again
	f.clock.TickOne(time.Hour)
	assert.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Back"}, nil))
}
