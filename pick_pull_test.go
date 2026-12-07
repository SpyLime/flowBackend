package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPullRequestFromPickedNodes(t *testing.T) {
	f := newForkFixture(t, "pick_pull")
	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &mine))
	bobRoot := f.nodes(mine.ID, "")[0].Id
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.aK, f.bK}, AttachTo: key(bobRoot)}, nil))
	open := func(title string) (int, PullView) {
		var v PullView
		code := f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/pulls", "google_bob", OpenPullRequest{From: mine.ID, Title: title}, &v)
		return code, v
	}

	// nothing edited yet
	code, _ := open("Nothing")
	assert.Equal(t, http.StatusBadRequest, code)

	// Bob improves the sweep and grows his own map around it
	f.rename(mine.ID, "google_bob", f.a, "Sweep (grip on the sleeve)")
	f.addNode(mine.ID, "google_bob", bobRoot, "Bob's own thing")
	f.addNode(mine.ID, "google_bob", f.a, "Bob's follow-up")

	var src []PickSource
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+mine.ID+"/pick-sources", "google_bob", nil, &src))
	require.Len(t, src, 1)
	assert.Equal(t, PickSource{Map: src[0].Map, Picked: 2, Synced: 1, Edited: 1}, src[0])

	code, pr := open("Better sweep grips")
	require.Equal(t, http.StatusCreated, code)
	assert.True(t, pr.Picked)
	require.NotNil(t, pr.Changes)
	require.Len(t, pr.Changes.Nodes, 1, "only the edited picked node; none of Bob's own nodes")
	assert.Equal(t, f.aK, pr.Changes.Nodes[0].NodeID)
	assert.Empty(t, pr.Changes.Edges)

	// Alice merges: her map gets the edit and nothing else; Bob's node mirrors hers again
	before := len(f.nodes(f.up.ID, ""))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(pr.Number, "/merge"), "google_alice", nil, nil))
	assert.Equal(t, "Sweep (grip on the sleeve)", f.node(f.up.ID, f.a).Title)
	assert.Len(t, f.nodes(f.up.ID, ""), before)
	f.rename(f.up.ID, "google_alice", f.a, "Sleeve-grip sweep")
	assert.Equal(t, "Sleeve-grip sweep", f.node(mine.ID, f.a).Title)

	// a map you haven't picked from can't get one
	var other MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Other"}, &other))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/maps/"+other.ID+"/pulls", "google_bob", OpenPullRequest{From: mine.ID, Title: "x"}, nil))
}
