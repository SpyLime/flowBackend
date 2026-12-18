package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func rootOf(t *testing.T, db *bolt.DB, mapId string) (first, stored string) {
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		first = firstNodeKeyTx(tx, mapId)
		meta, err := getMapMetaTx(tx, mapId)
		stored = meta.RootNode
		return err
	}))
	return
}

func TestRootNodeSurvivesPickedOlderNodes(t *testing.T) {
	f := newForkFixture(t, "root_pick")
	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &mine))
	bobRoot := key(f.nodes(mine.ID, "")[0].Id)
	first, stored := rootOf(t, f.db, mine.ID)
	assert.Equal(t, bobRoot, stored, "a new map records its start node")
	assert.Equal(t, bobRoot, first)

	// alice's nodes are older, so their keys sort before bob's root
	require.Less(t, f.rootK, bobRoot)
	var res PickResult
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.rootK}, Descendants: true, AttachTo: bobRoot}, &res))
	first, _ = rootOf(t, f.db, mine.ID)
	assert.Equal(t, bobRoot, first, "picked older nodes don't become the start")

	// a legacy map without the field falls back to the earliest key
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		meta, err := getMapMetaTx(tx, mine.ID)
		if err != nil {
			return err
		}
		meta.RootNode = ""
		return putMapMetaTx(tx, meta)
	}))
	first, _ = rootOf(t, f.db, mine.ID)
	assert.Equal(t, f.rootK, first)
}

func TestForkKeepsRootNode(t *testing.T) {
	f := newForkFixture(t, "root_fork")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	first, stored := rootOf(t, f.db, fk.ID)
	assert.Equal(t, f.rootK, stored, "the fork starts where its source does")
	assert.Equal(t, f.rootK, first)

	partial := f.fork(f.up.ID, "google_bob", ForkRequest{NodeIds: []string{f.aK, f.bK}})
	first, stored = rootOf(t, f.db, partial.ID)
	assert.Empty(t, stored, "the source's root wasn't taken")
	assert.Contains(t, []string{f.aK, f.bK}, first)
}

func TestMCPVideoMatchesByID(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "mcp_video_id")
	srv := httptest.NewServer(f.srv)
	t.Cleanup(srv.Close)
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPut, "/api/v1/admin/ai-access/alice-smith", "google_admin", nil, nil))
	alice, err := connectMCP(t, srv.URL, makeToken(t, f, "google_alice", ScopeBuild))
	require.NoError(t, err)

	made := alice.ok("create_map", map[string]any{"title": "Videos", "nodes": []any{
		map[string]any{"key": "g", "title": "Guard", "videos": []string{"https://youtu.be/abcdefghijk?t=90"}},
	}})
	mapId := made["map_id"].(string)
	node := made["node_ids"].(map[string]any)["g"].(string)

	got := alice.ok("get_node", map[string]any{"map_id": mapId, "node_id": node})
	require.Len(t, got["videos"], 1)
	shown := got["videos"].([]any)[0].(map[string]any)["link"].(string)
	assert.NotContains(t, shown, "t=", "get_node shows the link without its start time")

	// the same video without its start time is not added twice
	_, e := alice.call("add_video", map[string]any{"map_id": mapId, "node_id": node, "link": shown})
	assert.Contains(t, e, "already has")

	// the link get_node showed removes it
	alice.ok("remove_video", map[string]any{"map_id": mapId, "node_id": node, "link": shown})
	got = alice.ok("get_node", map[string]any{"map_id": mapId, "node_id": node})
	assert.Empty(t, got["videos"])
}
