package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequests(t *testing.T) {
	f := newForkFixture(t, "requests")
	base := "/api/v1/maps/" + f.up.ID + "/discussions"

	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "?", Kind: "issue"}, nil))

	var req DiscussionView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob",
		NewDiscussion{Title: "Needs a counter to the sweep", NodeID: f.aK, Kind: "request"}, &req))
	assert.Equal(t, KindRequest, req.Kind)
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Needs a half guard section", Kind: "request"}, nil))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Just a question", NodeID: f.aK, Kind: "discussion"}, nil))

	// the owner hears about requests as requests
	assert.Equal(t, 2, countKind(f.notes("google_alice"), NoteRequestOpened))
	assert.Equal(t, 1, countKind(f.notes("google_alice"), NoteDiscussionOpened))

	var list []DiscussionView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base+"?kind=request", "", nil, &list))
	assert.Len(t, list, 2)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base+"?kind=discussion", "", nil, &list))
	assert.Len(t, list, 1)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base, "", nil, &list))
	assert.Len(t, list, 3)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base+"?kind=request&node="+f.aK, "", nil, &list))
	assert.Len(t, list, 1)
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodGet, base+"?kind=bug", "", nil, nil))

	var md MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID, "", nil, &md))
	assert.Equal(t, 2, md.OpenRequests)
	assert.Equal(t, 1, md.OpenDiscussions, "requests are counted apart")
	assert.Equal(t, map[string]int{f.aK: 1}, md.RequestNodes)

	// the owner closes it as done; the node loses its badge
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, base+"/1/status", "google_alice", map[string]string{"status": "closed"}, nil))
	md = MapDetail{}
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID, "", nil, &md))
	assert.Equal(t, 1, md.OpenRequests)
	assert.Empty(t, md.RequestNodes)
}
