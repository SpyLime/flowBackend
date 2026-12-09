package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// A map holding nodes from a private map only goes public if whoever makes it
// public maintains that private map: otherwise a viewer could fork a private
// curriculum and publish it.
func TestPublishingPrivateNodes(t *testing.T) {
	f := newForkFixture(t, "private_publish") // Alice's "Guard": Sweep, Choke
	private, public := VisibilityPrivate, VisibilityPublic
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/members/bob", "google_alice", map[string]int{"role": RoleViewer}, nil))
	publish := func(mapId, user string) int {
		return f.do(http.MethodPatch, "/api/v1/maps/"+mapId, user, MapUpdate{Visibility: &public}, nil)
	}
	sources := func(mapId, user string) string {
		var out []string
		require.NoError(t, f.db.View(func(tx *bolt.Tx) error { out = privateSourcesTx(tx, mapId, user); return nil }))
		return strings.Join(out, ", ")
	}

	// Bob, a viewer, forks it (forced private) and can't publish his fork
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	assert.Equal(t, VisibilityPrivate, fk.Visibility)
	assert.Equal(t, http.StatusForbidden, publish(fk.ID, "google_bob"))
	assert.Equal(t, "alice-smith/guard (3 nodes)", sources(fk.ID, "google_bob"))

	// nor after editing the nodes: they still hold Alice's content
	f.rename(fk.ID, "google_bob", f.a, "Bob's sweep")
	assert.Equal(t, http.StatusForbidden, publish(fk.ID, "google_bob"))

	// picking from it into a private map of his: same
	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Mine", Visibility: VisibilityPrivate}, &mine))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.bK}}, nil))
	assert.Equal(t, http.StatusForbidden, publish(mine.ID, "google_bob"))
	assert.Equal(t, "alice-smith/guard (1 node)", sources(mine.ID, "google_bob"))
	// deleting the picked node frees it
	q := url.Values{"nodeId": {f.bK}, "tid": {mine.ID}}
	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/node?"+q.Encode(), "google_bob", nil, nil))
	assert.Equal(t, http.StatusOK, publish(mine.ID, "google_bob"))

	// Alice maintains the source, so her own private fork can go public
	own := f.fork(f.up.ID, "google_alice", ForkRequest{})
	assert.Equal(t, http.StatusOK, publish(own.ID, "google_alice"))

	// once the source is public, Bob's fork can be too
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &public}, nil))
	assert.Equal(t, http.StatusOK, publish(fk.ID, "google_bob"))
}
