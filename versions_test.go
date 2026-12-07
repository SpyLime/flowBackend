package main

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestNodeVersionsAndContributors(t *testing.T) {
	f := newMapsFixture(t, "versions")
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Mount"}, &m))
	var mapData openapi.MapData
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/map/"+m.ID, "", nil, &mapData))
	root := mapData.Nodes[0].Id
	rootKey := root.Format(time.RFC3339Nano)

	// bob (an editor) adds a node, renames it and adds a video
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+m.ID+"/members/bob", "google_alice", map[string]int{"role": RoleEditor}, nil))
	var added openapi.ResponsePostNode
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/node", "google_bob", openapi.NodeData{Id: root, Topic: m.ID, Title: "Armbar"}, &added))
	key := added.TargetId.Format(time.RFC3339Nano)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/title", "google_bob",
		openapi.NodeData{Id: added.TargetId, Topic: m.ID, Title: "Armbar from mount", Description: "Step over the head"}, nil))
	link := "https://www.youtube.com/watch?v=abcdefghijk"
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_bob",
		openapi.NodeData{Id: added.TargetId, Topic: m.ID, YoutubeLinks: []openapi.LinkData{{Link: link, Votes: 1}}}, nil))
	// alice edits bob's node too
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/title", "google_alice",
		openapi.NodeData{Id: added.TargetId, Topic: m.ID, Title: "Armbar (mount)"}, nil))
	// a save that changes nothing makes no version
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/title", "google_alice",
		openapi.NodeData{Id: added.TargetId, Topic: m.ID, Title: "Armbar (mount)"}, nil))

	var history []NodeHistoryEntry
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/nodes/"+key+"/history", "", nil, &history))
	require.Len(t, history, 4)
	assert.Equal(t, []string{VersionEdited, VersionVideoAdded, VersionEdited, VersionCreated},
		[]string{history[0].Kind, history[1].Kind, history[2].Kind, history[3].Kind}, "newest first")
	assert.Equal(t, 4, history[0].N)
	assert.Equal(t, 3, history[0].Parent)
	assert.Equal(t, "Armbar (mount)", history[0].Title)
	assert.Equal(t, "Step over the head", history[0].Description, "a version keeps the whole content")
	assert.Equal(t, []string{link}, history[0].Links)
	assert.Equal(t, link, history[1].Video)
	assert.Equal(t, "Armbar", history[3].Title)
	assert.Equal(t, "alice-smith", history[0].AuthorRef.Handle)
	assert.Equal(t, "bob", history[3].AuthorRef.Handle)

	var rootHistory []NodeHistoryEntry
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/nodes/"+rootKey+"/history", "", nil, &rootHistory))
	require.Len(t, rootHistory, 1)
	assert.Equal(t, VersionCreated, rootHistory[0].Kind)
	assert.Equal(t, "Mount", rootHistory[0].Title)

	var contributors []Contributor
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/contributors", "", nil, &contributors))
	require.Len(t, contributors, 2)
	assert.Equal(t, "bob", contributors[0].User.Handle, "most changes first")
	assert.Equal(t, 3, contributors[0].Versions)
	assert.Equal(t, 1, contributors[0].Created)
	assert.Equal(t, []string{key}, contributors[0].Nodes)
	assert.Equal(t, "alice-smith", contributors[1].User.Handle)
	assert.Equal(t, 2, contributors[1].Versions)
	assert.ElementsMatch(t, []string{rootKey, key}, contributors[1].Nodes)

	// a node that isn't in the map, and private maps, stay hidden
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/nodes/2001-01-01T00:00:00Z/history", "", nil, nil))
	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+m.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/contributors", "", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/nodes/"+key+"/history", "", nil, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/contributors", "google_bob", nil, nil))

	// removing the video is a version too
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_bob",
		openapi.NodeData{Id: added.TargetId, Topic: m.ID, YoutubeLinks: []openapi.LinkData{{Link: link, Votes: -1}}}, nil))
	var after []NodeHistoryEntry // fresh: omitted fields don't overwrite decoded ones
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/nodes/"+key+"/history", "google_bob", nil, &after))
	assert.Equal(t, VersionVideoRemoved, after[0].Kind)
	assert.Equal(t, link, after[0].Video)
	assert.Empty(t, after[0].Links)
}

func TestMigrationImportsNodesAsVersionOne(t *testing.T) {
	f := newMapsFixture(t, "versions-migrate")
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Guard"}, &m))

	// make it look like data from before versions: an edited node with a
	// video, and no history at all
	var nodeKeyStr string
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		nodes := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(m.ID)).Bucket([]byte(KeyNodes))
		k, v := nodes.Cursor().First()
		nodeKeyStr = string(k)
		var node openapi.NodeData
		require.NoError(t, json.Unmarshal(v, &node))
		node.EditedBy = []openapi.UserIdentifier{{Id: "google_bob", Username: "Bob"}}
		node.YoutubeLinks = []openapi.LinkData{{Link: "https://youtu.be/xyz", AddedBy: openapi.UserIdentifier{Id: "google_admin", Username: "Admin"}}}
		data, _ := json.Marshal(node)
		require.NoError(t, nodes.Put(k, data))
		return tx.DeleteBucket([]byte(KeyNodeVersions))
	}))

	require.NoError(t, migrateToMaps(f.db))
	require.NoError(t, migrateToMaps(f.db), "running twice is harmless")

	var history []NodeHistoryEntry
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/nodes/"+nodeKeyStr+"/history", "", nil, &history))
	require.Len(t, history, 1)
	assert.Equal(t, VersionImported, history[0].Kind)
	assert.Equal(t, "google_alice", history[0].Author.Id)
	assert.Len(t, history[0].Legacy, 1)

	var contributors []Contributor
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/contributors", "", nil, &contributors))
	ids := []string{}
	for _, c := range contributors {
		ids = append(ids, c.User.ID)
	}
	assert.ElementsMatch(t, []string{"google_alice", "google_bob", "google_admin"}, ids,
		"the creator, earlier editors and video adders all count")
}
