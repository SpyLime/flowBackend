package main

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNotSame(t *testing.T) {
	f := newForkFixture(t, "not_same") // Alice's public "Guard": Sweep (a), Choke (b)
	var bobs MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &bobs))
	root := f.nodes(bobs.ID, "")[0].Id
	sweepK := key(f.addNode(bobs.ID, "google_bob", root, "Sweep"))
	chokeK := key(f.addNode(bobs.ID, "google_bob", root, "Choke"))
	path := func(node, other string) string {
		return "/api/v1/maps/" + bobs.ID + "/duplicates/" + url.PathEscape(node) + "/not-same/" + url.PathEscape(other)
	}
	dups := func() []Duplicate {
		var out []Duplicate
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/duplicates", "google_bob", nil, &out))
		return out
	}
	require.Len(t, dups(), 2)

	// only the map's maintainers may hide a pair
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPut, path(sweepK, f.aK), "google_alice", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPut, path(f.bK, f.aK), "google_bob", nil, nil), "the node must be on the map")

	// Bob marks his Sweep as not the same as Alice's: still listed, marked hidden
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPut, path(sweepK, f.aK), "google_bob", nil, nil))
	got := dups()
	require.Len(t, got, 2)
	for _, d := range got {
		if d.Node.ID == sweepK {
			require.Contains(t, d.Hidden, f.aK)
			assert.Equal(t, "bob", d.Hidden[f.aK].By.Handle)
		} else {
			assert.Empty(t, d.Hidden, "only that pair is hidden")
		}
	}

	// showing it again
	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, path(sweepK, f.aK), "google_bob", nil, nil))
	for _, d := range dups() {
		assert.Empty(t, d.Hidden)
	}
	_ = chokeK
}
