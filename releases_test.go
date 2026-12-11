package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReleaseFreezesTheMap(t *testing.T) {
	f := newForkFixture(t, "release_freeze")
	var sum ReleaseSummary
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/releases", "google_alice", NewRelease{Name: "Fall 2026", Notes: "white belts"}, &sum))
	assert.Equal(t, "fall-2026", sum.Tag)
	assert.Equal(t, 3, sum.NodeCount)

	// the live map moves on
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep")

	var v ReleaseView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/releases/fall-2026", "google_bob", nil, &v))
	titles := map[string]string{}
	for _, n := range v.Nodes {
		titles[n.ID] = n.Title
	}
	assert.Equal(t, "Sweep", titles[f.aK])
	assert.Len(t, v.Edges, 2)

	var list []ReleaseSummary
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/releases", "google_bob", nil, &list))
	require.Len(t, list, 1)
	assert.Empty(t, list[0].Author.Name, "a person's account name is not sent")
	assert.NotEmpty(t, list[0].Author.Handle)

	// tags are unique per map
	assert.Equal(t, http.StatusConflict, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/releases", "google_alice", NewRelease{Name: "Fall 2026"}, nil))
}

func TestReleaseNeedsMaintainer(t *testing.T) {
	f := newForkFixture(t, "release_role")
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/releases", "google_bob", NewRelease{Name: "v1"}, nil))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/releases", "google_alice", NewRelease{Name: "v1"}, nil))
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodDelete, "/api/v1/maps/"+f.up.ID+"/releases/v1", "google_bob", nil, nil))
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/maps/"+f.up.ID+"/releases/v1", "google_alice", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/releases/v1", "google_bob", nil, nil))
}

func TestForkFromReleaseKeepsReleaseContent(t *testing.T) {
	f := newForkFixture(t, "release_fork")
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/releases", "google_alice", NewRelease{Name: "v1"}, nil))
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep")

	fork := f.fork(f.up.ID, "google_bob", ForkRequest{NewMapRequest: NewMapRequest{Title: "From v1"}, Release: "v1"})
	assert.Equal(t, "Sweep", f.node(fork.ID, f.a).Title)
	assert.Len(t, f.mapData(fork.ID).Edges, 2)

	// it stays at the release: later upstream edits don't flow in
	f.rename(f.up.ID, "google_alice", f.b, "Arm triangle")
	assert.Equal(t, "Choke", f.node(fork.ID, f.b).Title)

	// and it has nothing to propose upstream just for being older
	var changes PullChanges
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fork.ID+"/compare", "google_bob", nil, &changes))
	assert.Empty(t, changes.Nodes)

	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/forks", "google_bob", ForkRequest{Release: "nope"}, nil))
}
