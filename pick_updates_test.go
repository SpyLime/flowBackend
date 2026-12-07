package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPickUpdates(t *testing.T) {
	f := newForkFixture(t, "pick_updates")
	off := false // pinned at the version copied
	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &mine))
	base := "/api/v1/maps/" + mine.ID + "/pick-updates"
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.aK, f.bK}, Sync: &off}, nil))

	updates := func() []PickUpdate {
		var u []PickUpdate
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, base, "google_bob", nil, &u))
		return u
	}
	resolve := func(node, choice string, extra ...string) int {
		req := ResolveRequest{NodeID: node, Choice: choice}
		if len(extra) == 2 {
			req.Title, req.Description = extra[0], extra[1]
		}
		return f.do(http.MethodPost, base+"/resolve", "google_bob", req, nil)
	}

	assert.Empty(t, updates())
	assert.NotEqual(t, http.StatusOK, f.do(http.MethodGet, base, "google_alice", nil, nil), "editors only")

	// the source changes both; Bob edited one of them himself
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep")
	f.rename(f.up.ID, "google_alice", f.b, "Bow and arrow")
	f.rename(mine.ID, "google_bob", f.b, "Bob's choke")

	u := updates()
	require.Len(t, u, 2)
	byNode := map[string]PickUpdate{}
	for _, x := range u {
		byNode[x.NodeID] = x
	}
	assert.Equal(t, "", byNode[f.aK].Conflict, "never edited here: a clean update")
	assert.Equal(t, "Scissor sweep", byNode[f.aK].Before.Title)
	assert.Equal(t, "Sweep", byNode[f.aK].After.Title)
	assert.Equal(t, ConflictUpstreamChanged, byNode[f.bK].Conflict)
	assert.Equal(t, "Bob's choke", byNode[f.bK].After.Title)
	assert.Equal(t, f.up.ID, byNode[f.aK].From.ID)

	// keep mine on a clean update keeps what was showing
	require.Equal(t, http.StatusOK, resolve(f.aK, "mine"))
	assert.Equal(t, "Sweep", f.node(mine.ID, f.a).Title)
	require.Len(t, updates(), 1)

	// keep mine on the conflict: it goes away until the source changes it again
	require.Equal(t, http.StatusOK, resolve(f.bK, "mine"))
	assert.Equal(t, "Bob's choke", f.node(mine.ID, f.b).Title)
	assert.Empty(t, updates())

	// take theirs: the node updates and mirrors the source again
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep v2")
	require.Equal(t, http.StatusOK, resolve(f.aK, "theirs"))
	assert.Equal(t, "Scissor sweep v2", f.node(mine.ID, f.a).Title)
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep v3")
	assert.Equal(t, "Scissor sweep v3", f.node(mine.ID, f.a).Title)
	assert.Empty(t, updates())

	// combine
	f.rename(f.up.ID, "google_alice", f.b, "Bow and arrow choke")
	require.Equal(t, http.StatusBadRequest, resolve(f.bK, "edit", " ", ""))
	require.Equal(t, http.StatusOK, resolve(f.bK, "edit", "Bow and arrow (Bob's grips)", "both"))
	assert.Equal(t, "Bow and arrow (Bob's grips)", f.node(mine.ID, f.b).Title)
	assert.Empty(t, updates())
	assert.Equal(t, http.StatusNotFound, resolve(f.bK, "theirs"))
}

func TestPickUpdatesIgnoreTheForkSource(t *testing.T) {
	f := newForkFixture(t, "pick_updates_fork")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.rename(fk.ID, "google_bob", f.a, "Mine")
	f.rename(f.up.ID, "google_alice", f.a, "Theirs")
	var u []PickUpdate
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/pick-updates", "google_bob", nil, &u))
	assert.Empty(t, u, "a fork's own nodes go through sync, not pick updates")
}

func TestSyncedPicksMirrorUntilEdited(t *testing.T) {
	f := newForkFixture(t, "pick_sync")
	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &mine))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.aK, f.bK}}, nil))
	f.rename(mine.ID, "google_bob", f.b, "Bob's choke")
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep")
	f.rename(f.up.ID, "google_alice", f.b, "Bow and arrow")

	assert.Equal(t, "Scissor sweep", f.node(mine.ID, f.a).Title, "untouched: mirrors the source")
	assert.Equal(t, "Bob's choke", f.node(mine.ID, f.b).Title)
	var u []PickUpdate
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+mine.ID+"/pick-updates", "google_bob", nil, &u))
	require.Len(t, u, 1, "only the edited one waits for a choice")
	assert.Equal(t, f.bK, u[0].NodeID)

	// the source going private freezes the mirror
	priv := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &priv}, nil))
	f.rename(f.up.ID, "google_alice", f.a, "Secret sweep")
	assert.Equal(t, "Scissor sweep", f.node(mine.ID, f.a).Title)
}
