package main

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeSearch(t *testing.T) {
	f := newForkFixture(t, "node_search") // Alice's public "Guard": Sweep, Choke
	var bobs, secret MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game", Tags: []string{"judo"}}, &bobs))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice",
		NewMapRequest{Title: "Secret", Visibility: VisibilityPrivate}, &secret))
	f.addNode(secret.ID, "google_alice", f.nodes(secret.ID, "google_alice")[0].Id, "Secret sweep")
	f.addNode(bobs.ID, "google_bob", f.nodes(bobs.ID, "")[0].Id, "Sweep from half guard")

	search := func(mapId, user, q string) []NodeMatch {
		var out []NodeMatch
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+mapId+"/node-search?q="+url.QueryEscape(q), user, nil, &out))
		return out
	}

	// Bob sees Alice's public Sweep and his own, not her private map's
	got := search(bobs.ID, "google_bob", "swe")
	require.Len(t, got, 2)
	assert.Equal(t, "Sweep", got[0].Title, "a title that starts with the query ranks first")
	assert.Equal(t, "Guard", got[0].From.Title)
	assert.True(t, got[0].CanReuse)
	assert.Equal(t, "Sweep from half guard", got[1].Title)
	assert.True(t, got[1].Here)
	assert.False(t, got[1].CanReuse)

	// one result per node, however many maps hold it; the original is the source
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+bobs.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.aK}}, nil))
	got = search(bobs.ID, "google_bob", "sweep")
	require.Len(t, got, 2)
	assert.Equal(t, f.aK, got[0].NodeID)
	assert.Equal(t, 2, got[0].UsedIn, "most-used first")
	assert.Equal(t, f.up.ID, got[0].From.ID)
	assert.True(t, got[0].Here)

	// Alice sees her private node, but can't reuse it in a public map
	got = search(f.up.ID, "google_alice", "secret")
	require.Len(t, got, 1)
	assert.False(t, got[0].CanReuse)

	// short queries and non-editors
	assert.Empty(t, search(bobs.ID, "google_bob", "s"))
	assert.NotEqual(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/node-search?q=sweep", "google_alice", nil, nil))
}
