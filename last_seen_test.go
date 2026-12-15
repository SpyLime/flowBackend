package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func seenAt(t *testing.T, db *bolt.DB, userID string) (seen time.Time) {
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		seen = lastSeenTx(tx, userID)
		return nil
	}))
	return seen
}

func TestLastSeen(t *testing.T) {
	f := newMapsFixture(t, "last-seen")
	assert.True(t, seenAt(t, f.db, "google_bob").IsZero(), "nobody seen yet")

	// a signed-in GET marks them as seen; an anonymous one marks nobody
	f.do(http.MethodGet, "/api/v1/maps", "", nil, nil)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps", "google_bob", nil, nil))
	first := seenAt(t, f.db, "google_bob")
	assert.Equal(t, f.clock.Now().UTC().Truncate(time.Second), first)
	assert.True(t, seenAt(t, f.db, "google_alice").IsZero())

	// within a few minutes the time is not written again
	f.clock.TickOne(2 * time.Minute)
	f.do(http.MethodGet, "/api/v1/maps", "google_bob", nil, nil)
	assert.Equal(t, first, seenAt(t, f.db, "google_bob"))

	// later it is
	f.clock.TickOne(lastSeenEvery)
	f.do(http.MethodGet, "/api/v1/maps", "google_bob", nil, nil)
	assert.True(t, seenAt(t, f.db, "google_bob").After(first))

	// metrics show the visit even though bob never went through sign-in
	var m SiteMetrics
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/admin/metrics", "google_admin", nil, &m))
	assert.Equal(t, 0, m.Week.SignedIn)
	assert.Equal(t, 2, m.Week.Active, "bob and the admin asking")
	for _, p := range m.People {
		switch p.User.ID {
		case "google_bob":
			require.NotNil(t, p.LastSeen)
			assert.Nil(t, p.LastLogin)
		case "google_alice":
			assert.Nil(t, p.LastSeen)
		}
	}
}
