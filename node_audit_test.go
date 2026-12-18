package main

import (
	"net/http"
	"strings"
	"testing"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// newNodeAuditMap makes a public map owned by alice and returns it with its
// root node.
func newNodeAuditMap(t *testing.T, f *mapsFixture) (string, time.Time) {
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Guard"}, &m))
	var mapData openapi.MapData
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/map/"+m.ID, "", nil, &mapData))
	return m.ID, mapData.Nodes[0].Id
}

func addAuditNode(t *testing.T, f *mapsFixture, user, mapId string, parent time.Time, title string) time.Time {
	var added openapi.ResponsePostNode
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/node", user, openapi.NodeData{Id: parent, Topic: mapId, Title: title}, &added))
	return added.TargetId
}

func videoReq(mapId string, id time.Time, link string, votes int32) openapi.NodeData {
	return openapi.NodeData{Id: id, Topic: mapId, YoutubeLinks: []openapi.LinkData{{Link: link, Votes: votes}}}
}

func videoVotes(t *testing.T, f *mapsFixture, mapId string, id time.Time, link string) int32 {
	n, err := getNode(f.db, id.Format(time.RFC3339Nano), mapId)
	require.NoError(t, err)
	for _, l := range n.YoutubeLinks {
		if l.Link == link {
			return l.Votes
		}
	}
	t.Fatalf("video %s not on node", link)
	return 0
}

// F4/F20: flagging sets the state asked for; only maintainers or site admins
// clear a flag.
func TestNodeFlagSetsAndOnlyMaintainersClear(t *testing.T) {
	f := newMapsFixture(t, "nodeflag")
	mapId, root := newNodeAuditMap(t, f)
	flagged := func() bool {
		n, err := getNode(f.db, root.Format(time.RFC3339Nano), mapId)
		require.NoError(t, err)
		return n.IsFlagged
	}
	flag := func(user string, on bool) int {
		return f.do(http.MethodPut, "/api/v1/node/flag", user, openapi.NodeData{Id: root, Topic: mapId, IsFlagged: on}, nil)
	}

	require.Equal(t, http.StatusOK, flag("google_bob", true))
	assert.True(t, flagged())
	require.Equal(t, http.StatusOK, flag("google_bob", true), "flagging twice")
	assert.True(t, flagged(), "a second flag doesn't clear it")

	assert.Equal(t, http.StatusForbidden, flag("google_bob", false), "a viewer can't clear a flag")
	assert.True(t, flagged())
	assert.Equal(t, http.StatusUnauthorized, flag("", true))

	require.Equal(t, http.StatusOK, flag("google_admin", false), "site admins clear flags")
	assert.False(t, flagged())

	require.Equal(t, http.StatusOK, flag("google_bob", true))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+mapId+"/members/bob", "google_alice", map[string]int{"role": RoleMaintainer}, nil))
	require.Equal(t, http.StatusOK, flag("google_bob", false), "maintainers clear flags")
	assert.False(t, flagged())
}

// F17: node titles, descriptions and video links have length limits.
func TestNodeTextLimits(t *testing.T) {
	f := newMapsFixture(t, "nodelimits")
	mapId, root := newNodeAuditMap(t, f)
	post := func(n openapi.NodeData) int {
		n.Id, n.Topic = root, mapId
		return f.do(http.MethodPost, "/api/v1/node", "google_alice", n, nil)
	}
	assert.Equal(t, http.StatusBadRequest, post(openapi.NodeData{Title: strings.Repeat("a", maxNodeTitle+1)}))
	assert.Equal(t, http.StatusBadRequest, post(openapi.NodeData{Title: "ok", Description: strings.Repeat("a", maxNodeDescription+1)}))
	assert.Equal(t, http.StatusOK, post(openapi.NodeData{Title: strings.Repeat("é", maxNodeTitle)}), "limits count characters, not bytes")

	title := func(n openapi.NodeData) int {
		n.Id, n.Topic = root, mapId
		return f.do(http.MethodPut, "/api/v1/node/title", "google_alice", n, nil)
	}
	assert.Equal(t, http.StatusBadRequest, title(openapi.NodeData{Title: strings.Repeat("a", maxNodeTitle+1)}))
	assert.Equal(t, http.StatusBadRequest, title(openapi.NodeData{Description: strings.Repeat("a", maxNodeDescription+1)}))
	assert.Equal(t, http.StatusOK, title(openapi.NodeData{Title: "Closed guard", Description: strings.Repeat("d", maxNodeDescription)}))

	long := "https://youtube.com/watch?v=" + strings.Repeat("x", maxVideoLink)
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, root, long, 1), nil))
}

// F19: a video request without a link is a 400, not a panic.
func TestNodeVideoRequestsNeedALink(t *testing.T) {
	f := newMapsFixture(t, "nodenolink")
	mapId, root := newNodeAuditMap(t, f)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, root, "X", 1), nil))
	empty := openapi.NodeData{Id: root, Topic: mapId, YoutubeLinks: []openapi.LinkData{}}
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", empty, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, "/api/v1/node/videoVote", "google_bob", empty, nil))
	require.Error(t, f.db.Update(func(tx *bolt.Tx) error {
		_, err := updateNodeVideoVoteTx(tx, empty, "google_bob")
		return err
	}))
}

// F14: a vote on a video counts on the node it was cast on only.
func TestVideoVotesArePerNode(t *testing.T) {
	f := newMapsFixture(t, "videovotes")
	mapId, root := newNodeAuditMap(t, f)
	a := addAuditNode(t, f, "google_alice", mapId, root, "A")
	b := addAuditNode(t, f, "google_alice", mapId, root, "B")
	const x = "https://youtube.com/watch?v=x"
	for _, n := range []time.Time{a, b} {
		require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, n, x, 1), nil))
	}
	vote := func(n time.Time, v int32) {
		require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoVote", "google_bob", videoReq(mapId, n, x, v), nil))
	}
	bob := func() openapi.User {
		u, err := getUser(f.db, "google_bob")
		require.NoError(t, err)
		return u
	}

	// the old exploit: up on A, up on B, up on A ... must not pile up on A
	vote(a, 1)
	vote(b, 1)
	assert.Equal(t, int32(1), videoVotes(t, f, mapId, a, x))
	assert.Equal(t, int32(1), videoVotes(t, f, mapId, b, x), "a vote on B is a vote, not taking back A's")
	vote(a, 1)
	assert.Equal(t, int32(0), videoVotes(t, f, mapId, a, x), "voting up again takes A's vote back")
	assert.Equal(t, int32(1), videoVotes(t, f, mapId, b, x))
	assert.Equal(t, []string{x}, bob().VideoUp, "still up on B")
	vote(a, 1)
	vote(b, -1)
	assert.Equal(t, int32(1), videoVotes(t, f, mapId, a, x))
	assert.Equal(t, int32(-1), videoVotes(t, f, mapId, b, x))
	assert.Equal(t, []string{x}, bob().VideoUp)
	assert.Equal(t, []string{x}, bob().VideoDown)

	// removing the video from A drops votes on A only
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, a, x, -1), nil))
	assert.Empty(t, bob().VideoUp)
	assert.Equal(t, []string{x}, bob().VideoDown)
	vote(b, -1)
	assert.Equal(t, int32(0), videoVotes(t, f, mapId, b, x), "bob's vote on B survived")
	assert.Empty(t, bob().VideoDown)

	// deleting a node drops votes on it only
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, a, x, 1), nil))
	vote(a, 1)
	vote(b, 1)
	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/node?nodeId="+a.Format(time.RFC3339Nano)+"&tid="+mapId, "google_alice", nil, nil))
	assert.Equal(t, []string{x}, bob().VideoUp)
	vote(b, 1)
	assert.Equal(t, int32(0), videoVotes(t, f, mapId, b, x))
	assert.Empty(t, bob().VideoUp)
}

// F14: a vote from before votes were kept per node counts once, on the first
// node voted on, and then no longer.
func TestLegacyVideoVoteCountsOnce(t *testing.T) {
	f := newMapsFixture(t, "videovoteslegacy")
	mapId, root := newNodeAuditMap(t, f)
	a := addAuditNode(t, f, "google_alice", mapId, root, "A")
	b := addAuditNode(t, f, "google_alice", mapId, root, "B")
	const x = "https://youtube.com/watch?v=x"
	for _, n := range []time.Time{a, b} {
		require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, n, x, 1), nil))
	}
	// bob's old upvote on A: only in his VideoUp list
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		_, u, err := getUserAndBucketRx(tx, "google_bob")
		if err != nil {
			return err
		}
		u.VideoUp = []string{x}
		if err = putJSONTx(tx, KeyUsers, "google_bob", u); err != nil {
			return err
		}
		nodes, n, ok := readNodeTx(tx, mapId, a.Format(time.RFC3339Nano))
		require.True(t, ok)
		n.YoutubeLinks[0].Votes = 1
		return writeNode(nodes, a.Format(time.RFC3339Nano), n)
	}))
	vote := func(n time.Time, v int32) {
		require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoVote", "google_bob", videoReq(mapId, n, x, v), nil))
	}

	vote(a, 1) // taken as taking back the old vote
	assert.Equal(t, int32(0), videoVotes(t, f, mapId, a, x))
	vote(b, 1) // the old vote is used up: this is a new vote
	assert.Equal(t, int32(1), videoVotes(t, f, mapId, b, x))
	vote(a, 1)
	vote(b, 1)
	vote(a, 1)
	assert.Equal(t, int32(0), videoVotes(t, f, mapId, a, x), "no piling up")
	assert.Equal(t, int32(0), videoVotes(t, f, mapId, b, x))
}

// F15/F16: nodes and videos of a deleted account can still be removed, and a
// video added to two nodes can be removed from both.
func TestRemovingNodesAndVideosOfGoneUsers(t *testing.T) {
	f := newMapsFixture(t, "goneusers")
	mapId, root := newNodeAuditMap(t, f)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+mapId+"/members/bob", "google_alice", map[string]int{"role": RoleEditor}, nil))
	n := addAuditNode(t, f, "google_bob", mapId, root, "Bob's")
	m := addAuditNode(t, f, "google_alice", mapId, root, "Alice's")
	const x, y = "https://youtube.com/watch?v=x", "https://youtube.com/watch?v=y"
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_bob", videoReq(mapId, m, x, 1), nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_bob", videoReq(mapId, n, x, 1), nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoVote", "google_bob", videoReq(mapId, m, x, 1), nil))

	// F16: alice adds y to two nodes, then removes it from both
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, m, y, 1), nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, root, y, 1), nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, m, y, -1), nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, root, y, -1), nil))

	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error { return deleteUserTx(tx, "google_bob") }))

	assert.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice", videoReq(mapId, m, x, -1), nil), "removing a gone user's video")
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/node?nodeId="+n.Format(time.RFC3339Nano)+"&tid="+mapId, "google_alice", nil, nil), "deleting a gone user's node")
}

// F9: deleting several nodes in one transaction removes all their edges.
func TestDeleteNodeRemovesEveryEdge(t *testing.T) {
	f := newMapsFixture(t, "deleteedges")
	mapId, root := newNodeAuditMap(t, f)
	c1 := addAuditNode(t, f, "google_alice", mapId, root, "C1")
	c2 := addAuditNode(t, f, "google_alice", mapId, root, "C2")
	var kids []time.Time
	for _, p := range []time.Time{c1, c2} {
		for i := 0; i < 3; i++ {
			kids = append(kids, addAuditNode(t, f, "google_alice", mapId, p, "kid"))
		}
	}
	gone := map[string]bool{c1.Format(time.RFC3339Nano): true, c2.Format(time.RFC3339Nano): true}
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		for id := range gone {
			if err := deleteNodeTx(tx, id, mapId); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, f.db.View(func(tx *bolt.Tx) error {
		edges := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(mapId)).Bucket([]byte(KeyEdges))
		return edges.ForEach(func(k, v []byte) error {
			s, tg, ok := edgeEnds(v)
			require.True(t, ok)
			assert.False(t, gone[s] || gone[tg], "edge %s points at a deleted node", k)
			return nil
		})
	}))
	assert.Len(t, kids, 6)
}
