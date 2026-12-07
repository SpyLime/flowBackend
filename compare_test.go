package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCompareAnyTwoMaps(t *testing.T) {
	f := newForkFixture(t, "compare_any")
	fork := f.fork(f.up.ID, "google_bob", ForkRequest{NewMapRequest: NewMapRequest{Title: "Bob's guard"}, NodeIds: []string{f.rootK, f.aK}})
	f.rename(fork.ID, "google_bob", f.a, "Hip bump")

	var c MapComparison
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/compare?with="+fork.ID, "google_bob", nil, &c))
	kinds := map[string]string{}
	for _, n := range c.Nodes {
		kinds[n.NodeID] = n.Kind
	}
	assert.Equal(t, DiffSame, kinds[f.rootK])
	assert.Equal(t, DiffChanged, kinds[f.aK])
	assert.Equal(t, DiffOnlyBase, kinds[f.bK])
	assert.Equal(t, 1, c.Counts.Same)
	assert.Equal(t, 1, c.Counts.Changed)
	assert.Equal(t, 1, c.Counts.OnlyBase)
	assert.Equal(t, 0, c.Counts.OnlyHead)
	assert.Equal(t, "Bob's guard", c.Head.Title)

	edgeKinds := map[string]int{}
	for _, e := range c.Edges {
		edgeKinds[e.Kind]++
	}
	assert.Equal(t, 1, edgeKinds[DiffSame])     // root->a in both
	assert.Equal(t, 1, edgeKinds[DiffOnlyBase]) // root->b only upstream

	// the other way round
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fork.ID+"/compare?with="+f.up.ID, "google_bob", nil, &c))
	assert.Equal(t, 1, c.Counts.OnlyHead)

	// a private map you can't see can't be compared
	var secret MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Secret", Visibility: VisibilityPrivate}, &secret))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/compare?with="+secret.ID, "google_bob", nil, nil))
}
