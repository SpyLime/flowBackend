package main

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNodeColor(t *testing.T) {
	f := newForkFixture(t, "node_color")
	var bobs MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &bobs))
	root := f.nodes(bobs.ID, "")[0].Id
	sweep := key(f.addNode(bobs.ID, "google_bob", root, "Sweep"))
	path := "/api/v1/maps/" + bobs.ID + "/nodes/" + url.PathEscape(sweep) + "/color"
	colorOf := func(id string) string {
		for _, n := range f.nodes(bobs.ID, "") {
			if key(n.Id) == id {
				return n.Data.Color
			}
		}
		t.Fatalf("node %s not on the map", id)
		return ""
	}

	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPut, path, "google_alice", map[string]string{"color": "#ff0000"}, nil), "editors only")
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, path, "google_bob", map[string]string{"color": "red; x"}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPut, "/api/v1/maps/"+bobs.ID+"/nodes/nope/color", "google_bob", map[string]string{"color": "#ff0000"}, nil))

	require.Equal(t, http.StatusOK, f.do(http.MethodPut, path, "google_bob", map[string]string{"color": "#1A2B3C"}, nil))
	assert.Equal(t, "#1a2b3c", colorOf(sweep), "the map's graph carries it")

	// a fork made now starts with it; changing it later on Bob's map leaves the fork's own
	var fork MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+bobs.ID+"/forks", "google_alice", map[string]string{"title": "Alice's copy"}, &fork))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, path, "google_bob", map[string]string{"color": ""}, nil))
	assert.Equal(t, "", colorOf(sweep), "back to the default")
	for _, n := range f.nodes(fork.ID, "google_alice") {
		if n.Data.Title == "Sweep" {
			assert.Equal(t, "#1a2b3c", n.Data.Color)
		}
	}
}
