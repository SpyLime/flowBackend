package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPickCopiesABranchUnderANode(t *testing.T) {
	f := newForkFixture(t, "pick_branch")
	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &mine))
	bobRoot := key(f.nodes(mine.ID, "")[0].Id)

	var res PickResult
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.rootK}, Descendants: true, AttachTo: bobRoot}, &res))
	assert.ElementsMatch(t, []string{f.rootK, f.aK, f.bK}, res.Added)
	assert.Equal(t, 3, res.Edges) // root->a, root->b, and Bob's root -> picked root

	assert.Equal(t, "Sweep", f.node(mine.ID, f.a).Title)
	assert.Len(t, f.mapData(mine.ID).Edges, 3)

	// it mirrors the source until edited here
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep")
	assert.Equal(t, "Scissor sweep", f.node(mine.ID, f.a).Title)
	f.rename(mine.ID, "google_bob", f.a, "Bob's sweep")
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep v2")
	assert.Equal(t, "Bob's sweep", f.node(mine.ID, f.a).Title, "edited here: it's Bob's now")

	// picking again skips what's already there
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.aK}}, &res))
	assert.Empty(t, res.Added)
	assert.Equal(t, []string{f.aK}, res.Skipped)

	// and it's not a fork
	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+mine.ID, "google_bob", nil, &d))
	assert.Nil(t, d.ForkedFrom)
}

func TestPickOnlyTheChosenNodes(t *testing.T) {
	f := newForkFixture(t, "pick_only")
	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &mine))
	var res PickResult
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.aK}}, &res))
	assert.Equal(t, []string{f.aK}, res.Added)
	assert.Equal(t, 0, res.Edges)
}

func TestPickNeedsEditorAndRespectsPrivacy(t *testing.T) {
	f := newForkFixture(t, "pick_rules")
	// Bob can't edit Alice's map
	var bobs MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's"}, &bobs))
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/pick", "google_bob",
		PickRequest{From: bobs.ID, NodeIds: []string{key(f.nodes(bobs.ID, "")[0].Id)}}, nil))

	// private source into a public map
	var secret MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Secret", Visibility: VisibilityPrivate}, &secret))
	sk := key(f.nodes(secret.ID, "google_alice")[0].Id)
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/pick", "google_alice",
		PickRequest{From: secret.ID, NodeIds: []string{sk}}, nil))
	// and Bob can't see it at all
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPost, "/api/v1/maps/"+bobs.ID+"/pick", "google_bob",
		PickRequest{From: secret.ID, NodeIds: []string{sk}}, nil))
}
