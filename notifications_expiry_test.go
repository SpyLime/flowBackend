package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestReadNotificationsExpire(t *testing.T) {
	f := newMapsFixture(t, "noteexpiry") // google_admin hears about new issues
	list := func() []NotificationView {
		var n struct {
			Items []NotificationView `json:"items"`
		}
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", "google_admin", nil, &n))
		return n.Items
	}
	stored := func() int {
		count := 0
		f.db.View(func(tx *bolt.Tx) error {
			if b := tx.Bucket([]byte(KeyNotifications)).Bucket([]byte("google_admin")); b != nil {
				b.ForEach(func(_, _ []byte) error { count++; return nil })
			}
			return nil
		})
		return count
	}

	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: "one"}, nil))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: "two"}, nil))
	require.Len(t, list(), 2)

	// read one; unread ones never expire
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPost, "/api/v1/me/notifications/read", "google_admin", map[string][]int{"seqs": {1}}, nil))
	f.clock.TickOne(6 * 24 * time.Hour)
	assert.Len(t, list(), 2, "read 6 days ago: still there")
	f.clock.TickOne(2 * 24 * time.Hour)
	items := list()
	require.Len(t, items, 1, "read 8 days ago: gone")
	assert.Equal(t, "two", items[0].Text)

	// the next write deletes it for good
	assert.Equal(t, 2, stored())
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: "three"}, nil))
	assert.Equal(t, 2, stored())
}

func TestStampReadAt(t *testing.T) {
	f := newMapsFixture(t, "notestamp")
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: "old"}, nil))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: "unread"}, nil))
	// "old" was read before read times were kept
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(KeyNotifications)).Bucket([]byte("google_admin"))
		k, v := b.Cursor().First()
		var n Notification
		require.NoError(t, json.Unmarshal(v, &n))
		n.Read = true
		data, _ := json.Marshal(n)
		return b.Put(k, data)
	}))
	f.clock.TickOne(30 * 24 * time.Hour)
	stampDay := f.clock.Now()
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error { return stampReadAtTx(tx, stampDay) }))

	var got []Notification
	f.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(KeyNotifications)).Bucket([]byte("google_admin")).ForEach(func(_, v []byte) error {
			var n Notification
			json.Unmarshal(v, &n)
			got = append(got, n)
			return nil
		})
	})
	require.Len(t, got, 2)
	require.NotNil(t, got[0].ReadAt)
	assert.True(t, got[0].ReadAt.Equal(stampDay), "old read one dated today")
	assert.Nil(t, got[1].ReadAt, "unread untouched")

	// so it's kept for a week from today, then goes
	assert.False(t, got[0].expired(stampDay.Add(6*24*time.Hour)))
	assert.True(t, got[0].expired(stampDay.Add(8*24*time.Hour)))
}
