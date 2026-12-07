package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type noteList struct {
	Items  []NotificationView `json:"items"`
	Unread int                `json:"unread"`
}

func (f *forkFixture) notes(user string) noteList {
	var n noteList
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", user, nil, &n))
	return n
}

func countKind(n noteList, kind string) int {
	c := 0
	for _, it := range n.Items {
		if it.Kind == kind {
			c++
		}
	}
	return c
}

func (f *forkFixture) watchState(mapId, user string) WatchState {
	var d MapDetail
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+mapId, user, nil, &d))
	return d.Watch
}

func TestWatchDefaultsAndChoice(t *testing.T) {
	f := newForkFixture(t, "watch_defaults")
	assert.Equal(t, WatchState{Watching: true, Why: watchWhyMember}, f.watchState(f.up.ID, "google_alice"))
	assert.False(t, f.watchState(f.up.ID, "google_bob").Watching)

	// starring watches
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/star", "google_bob", nil, nil))
	assert.Equal(t, WatchState{Watching: true, Why: watchWhyStarred}, f.watchState(f.up.ID, "google_bob"))

	// stopping wins over the default
	var st WatchState
	require.Equal(t, http.StatusOK, f.do(http.MethodDelete, "/api/v1/maps/"+f.up.ID+"/watch", "google_bob", nil, &st))
	assert.False(t, st.Watching)
	assert.False(t, f.watchState(f.up.ID, "google_bob").Watching)

	// and watching by hand works on any map
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/watch", "google_bob", nil, &st))
	assert.True(t, st.Watching)
}

func TestWatchersHearAboutChangesWithoutPilingUp(t *testing.T) {
	f := newForkFixture(t, "watch_notes")
	// Bob forks, so he watches the original
	f.fork(f.up.ID, "google_bob", ForkRequest{})
	assert.Equal(t, watchWhyForked, f.watchState(f.up.ID, "google_bob").Why)

	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep")
	f.rename(f.up.ID, "google_alice", f.b, "Arm triangle")
	n := f.notes("google_bob")
	assert.Equal(t, 1, countKind(n, NoteMapUpdated), "one unread update per map, however many edits")

	// once read, the next change tells him again
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPost, "/api/v1/me/notifications/read", "google_bob", map[string][]int{"seqs": {}}, nil))
	f.rename(f.up.ID, "google_alice", f.a, "Hip bump")
	assert.Equal(t, 2, countKind(f.notes("google_bob"), NoteMapUpdated))

	// the person making the change isn't told
	assert.Equal(t, 0, countKind(f.notes("google_alice"), NoteMapUpdated))

	// releases too
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/releases", "google_alice", NewRelease{Name: "v1"}, nil))
	assert.Equal(t, 1, countKind(f.notes("google_bob"), NoteReleaseCreated))

	// after unwatching, nothing more
	require.Equal(t, http.StatusOK, f.do(http.MethodDelete, "/api/v1/maps/"+f.up.ID+"/watch", "google_bob", nil, nil))
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPost, "/api/v1/me/notifications/read", "google_bob", map[string][]int{"seqs": {}}, nil))
	f.rename(f.up.ID, "google_alice", f.a, "Sweep again")
	assert.Equal(t, 2, countKind(f.notes("google_bob"), NoteMapUpdated))
}

func TestWatchersOfPrivateMapsMustStillSeeIt(t *testing.T) {
	f := newForkFixture(t, "watch_private")
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/watch", "google_bob", nil, nil))
	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	f.rename(f.up.ID, "google_alice", f.a, "Secret sweep")
	assert.Equal(t, 0, countKind(f.notes("google_bob"), NoteMapUpdated))
}
