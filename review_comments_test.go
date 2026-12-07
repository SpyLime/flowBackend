package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPullReviewCommentsOnNodes(t *testing.T) {
	f := newForkFixture(t, "pull-node-comments")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	added := f.addNode(fk.ID, "google_bob", f.a, "Hip bump")
	pr := f.open(fk.ID, "google_bob", "Hip bump from sweep")

	type c = map[string]string
	// a comment on a node new in the fork
	var v PullView
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(pr.Number, "/comments"), "google_alice",
		c{"body": "Post the hand first", "nodeId": key(added)}, &v))
	last := v.Comments[len(v.Comments)-1]
	assert.Equal(t, key(added), last.NodeID)
	assert.Equal(t, "Hip bump", last.NodeTitle)

	// and on one the map already has
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(pr.Number, "/comments"), "google_alice",
		c{"body": "Keep this", "nodeId": f.aK}, &v))
	assert.Equal(t, "Sweep", v.Comments[len(v.Comments)-1].NodeTitle)

	// not a node of either map, empty, or a whole-PR verdict on one node
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, f.pullPath(pr.Number, "/comments"), "google_alice", c{"body": "?", "nodeId": "nope"}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, f.pullPath(pr.Number, "/comments"), "google_alice", c{"body": " ", "nodeId": f.aK}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, f.pullPath(pr.Number, "/comments"), "google_alice", c{"body": "x", "nodeId": f.aK, "review": "approve"}, nil))

	// the author hears about it
	assert.Equal(t, 2, countKind(f.notes("google_bob"), NotePullComment))
}
