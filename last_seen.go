package main

import (
	"net/http"
	"sync"
	"time"

	"github.com/go-pkgz/auth/token"
	"github.com/go-pkgz/lgr"
	bolt "go.etcd.io/bbolt"
)

// The sign-in cookie lasts a week, so the time of the last sign-in says little
// about who is using the site. A signed-in request notes "last seen" instead,
// at most once per lastSeenEvery for each person, in its own bucket so it never
// races with changes to the user record.

const (
	KeyLastSeen   = "lastSeen" // user id -> RFC 3339 time of their last signed-in request
	lastSeenEvery = 5 * time.Minute
)

type lastSeenTracker struct {
	db    *bolt.DB
	clock Clock
	mu    sync.Mutex
	saved map[string]time.Time // when each person's time was last written
}

func newLastSeenTracker(db *bolt.DB, clock Clock) *lastSeenTracker {
	return &lastSeenTracker{db: db, clock: clock, saved: map[string]time.Time{}}
}

// middleware notes the caller as seen. It must run behind the auth middleware,
// which puts the signed-in user in the request context.
func (t *lastSeenTracker) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, ok := r.Context().Value(userInfoKey).(token.User); ok && u.ID != "" {
			t.touch(u.ID)
		}
		next.ServeHTTP(w, r)
	})
}

func (t *lastSeenTracker) touch(userID string) {
	now := t.clock.Now()
	t.mu.Lock()
	if last, ok := t.saved[userID]; ok && now.Sub(last) < lastSeenEvery && !now.Before(last) {
		t.mu.Unlock()
		return
	}
	t.saved[userID] = now
	t.mu.Unlock()

	err := t.db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(KeyLastSeen))
		if err != nil {
			return err
		}
		return b.Put([]byte(userID), []byte(now.UTC().Format(time.RFC3339)))
	})
	if err != nil {
		lgr.Printf("[WARN] could not note %s as seen: %v", userID, err)
	}
}

// lastSeenTx is when the user last made a signed-in request; zero if never noted.
func lastSeenTx(tx *bolt.Tx, userID string) time.Time {
	b := tx.Bucket([]byte(KeyLastSeen))
	if b == nil {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, string(b.Get([]byte(userID))))
	if err != nil {
		return time.Time{}
	}
	return t
}
