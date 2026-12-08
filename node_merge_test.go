package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func edgeSet(m openapi.MapData) map[string]bool {
	out := map[string]bool{}
	for _, e := range m.Edges {
		out[key(e.Source)+">"+key(e.Target)] = true
	}
	return out
}

func hasNode(m openapi.MapData, id string) bool {
	for _, n := range m.Nodes {
		if key(n.Id) == id {
			return true
		}
	}
	return false
}

func TestNodeMerge(t *testing.T) {
	f := newForkFixture(t, "node_merge") // Alice's public "Guard": root -> Sweep (a), Choke (b)
	var bobs MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &bobs))
	bRoot := f.nodes(bobs.ID, "")[0].Id
	dup := f.addNode(bobs.ID, "google_bob", bRoot, "sweep!")
	child := f.addNode(bobs.ID, "google_bob", dup, "Sweep follow-up")
	dupK := key(dup)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/title", "google_bob",
		openapi.NodeData{Id: dup, Topic: bobs.ID, Description: "Bob's notes"}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+bobs.ID+"/progress/"+url.PathEscape(dupK), "google_bob",
		map[string]string{"level": ProgressDrilling}, nil))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+bobs.ID+"/discussions", "google_bob",
		NewDiscussion{Title: "Grips?", NodeID: dupK}, nil))
	// the admin forks Bob's map; that copy of the duplicate follows his
	carols := f.fork(bobs.ID, "google_admin", ForkRequest{})

	// the duplicate shows up, matched by title whatever the case and punctuation
	var dups []Duplicate
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/duplicates", "google_bob", nil, &dups))
	require.Len(t, dups, 1)
	assert.Equal(t, dupK, dups[0].Node.ID)
	require.Len(t, dups[0].Matches, 1)
	assert.Equal(t, f.aK, dups[0].Matches[0].NodeID)
	assert.Equal(t, f.up.ID, dups[0].Matches[0].From.ID)

	// Bob maintains his map, so his merge happens at once
	var res ProposeMergeResult
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+bobs.ID+"/merges", "google_bob",
		ProposeMerge{NodeID: dupK, From: f.up.ID, SurvivorID: f.aK, Append: true}, &res))
	assert.True(t, res.Applied)
	assert.Equal(t, MergeMerged, res.Merge.Status)

	m := f.mapData(bobs.ID)
	assert.False(t, hasNode(m, dupK))
	assert.True(t, hasNode(m, f.aK))
	edges := edgeSet(m)
	assert.True(t, edges[key(bRoot)+">"+f.aK], "the parent now leads to the kept node")
	assert.True(t, edges[f.aK+">"+key(child)], "and so does the child")
	kept := f.node(bobs.ID, f.a)
	assert.Equal(t, "Sweep", kept.Title)
	assert.Equal(t, "Bob's notes", kept.Description, "appended")
	assert.Empty(t, f.node(f.up.ID, f.a).Description, "Alice's own node is untouched")

	var prog Progress
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/progress", "google_bob", nil, &prog))
	assert.Equal(t, ProgressDrilling, prog.Nodes[f.aK].Level)
	assert.NotContains(t, prog.Nodes, dupK)
	var ds []DiscussionView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/discussions", "", nil, &ds))
	require.Len(t, ds, 1)
	assert.Equal(t, f.aK, ds[0].NodeID)

	// the fork mirroring Bob's map got the same merge
	cm := f.mapData(carols.ID)
	assert.False(t, hasNode(cm, dupK))
	assert.True(t, hasNode(cm, f.aK))
	assert.True(t, edgeSet(cm)[f.aK+">"+key(child)])

	// both histories record it; the merged-away node's history still reads
	var recs []MergeRecordView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/nodes/"+url.PathEscape(f.aK)+"/merges", "", nil, &recs))
	require.Len(t, recs, 1)
	assert.Equal(t, "sweep!", recs[0].LoserTitle)
	assert.Equal(t, "Guard", recs[0].FromMap.Title)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/nodes/"+url.PathEscape(f.aK)+"/merges", "", nil, &recs))
	assert.Len(t, recs, 1, "the kept node's own map sees it too")
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/nodes/"+url.PathEscape(dupK)+"/merges", "", nil, &recs))
	assert.Len(t, recs, 1)
	var hist []NodeHistoryEntry
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/nodes/"+url.PathEscape(dupK)+"/history", "", nil, &hist))
	assert.NotEmpty(t, hist)

	// someone else's merge is a request the map's maintainers decide on
	armbar := key(f.addNode(f.up.ID, "google_alice", f.root, "Armbar"))
	bobsArmbar := key(f.addNode(bobs.ID, "google_bob", bRoot, "armbar"))
	path := "/api/v1/maps/" + bobs.ID + "/merges"
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, path, "google_alice",
		ProposeMerge{NodeID: bobsArmbar, From: f.up.ID, SurvivorID: armbar, Body: "One armbar"}, &res))
	assert.False(t, res.Applied)
	assert.Equal(t, MergeOpen, res.Merge.Status)
	assert.Equal(t, "armbar", res.Merge.Loser.Title)
	assert.Equal(t, "Armbar", res.Merge.Survivor.Title)
	assert.Equal(t, 1, res.Merge.Loser.Connections)
	n := res.Merge.Number
	assert.Equal(t, http.StatusConflict, f.do(http.MethodPost, path, "google_alice",
		ProposeMerge{NodeID: bobsArmbar, From: f.up.ID, SurvivorID: armbar}, nil), "one open request per node")

	var notes struct {
		Items []NotificationView `json:"items"`
	}
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", "google_bob", nil, &notes))
	require.NotEmpty(t, notes.Items)
	assert.Equal(t, NoteMergeProposed, notes.Items[0].Kind)
	assert.Equal(t, n, notes.Items[0].Merge)

	var open []NodeMergeView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, path+"?status=open", "google_bob", nil, &open))
	require.Len(t, open, 1)
	assert.True(t, open[0].CanAccept)
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, fmt.Sprintf("%s/%d/accept", path, n), "google_alice", nil, nil))
	var v NodeMergeView
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, fmt.Sprintf("%s/%d/accept", path, n), "google_bob", nil, &v))
	assert.Equal(t, MergeMerged, v.Status)
	m = f.mapData(bobs.ID)
	assert.True(t, hasNode(m, armbar))
	assert.False(t, hasNode(m, bobsArmbar))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, fmt.Sprintf("%s/%d/accept", path, n), "google_bob", nil, nil))

	// the author can withdraw a request
	choke := key(f.addNode(bobs.ID, "google_bob", bRoot, "Choke"))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, path, "google_alice",
		ProposeMerge{NodeID: choke, From: f.up.ID, SurvivorID: f.bK}, &res))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, fmt.Sprintf("%s/%d/close", path, res.Merge.Number), "google_alice", nil, &v))
	assert.Equal(t, MergeClosed, v.Status)
	assert.True(t, hasNode(f.mapData(bobs.ID), choke))

	// what can't be merged
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, path, "google_bob",
		ProposeMerge{NodeID: key(bRoot), From: f.up.ID, SurvivorID: f.bK}, nil), "the title node")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPost, path, "google_bob",
		ProposeMerge{NodeID: choke, From: f.up.ID, SurvivorID: "nope"}, nil))
	var secret MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob",
		NewMapRequest{Title: "Secret", Visibility: VisibilityPrivate}, &secret))
	hidden := key(f.addNode(secret.ID, "google_bob", f.nodes(secret.ID, "google_bob")[0].Id, "Choke"))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, path, "google_bob",
		ProposeMerge{NodeID: choke, From: secret.ID, SurvivorID: hidden}, nil), "private into public")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPost, path, "google_alice",
		ProposeMerge{NodeID: choke, From: secret.ID, SurvivorID: hidden}, nil), "a map you can't see")

	// two duplicates on the same map merge into one
	chokeT, err := parseNodeTime(choke)
	require.NoError(t, err)
	again := key(f.addNode(bobs.ID, "google_bob", chokeT, "choke"))
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+bobs.ID+"/duplicates", "google_bob", nil, &dups))
	found := false
	for _, d := range dups {
		for _, mm := range d.Matches {
			if d.Node.ID == again && mm.NodeID == choke && mm.From.ID == bobs.ID {
				found = true
			}
		}
	}
	assert.True(t, found, "a same-titled node on the same map is a duplicate too")
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, path, "google_bob",
		ProposeMerge{NodeID: again, From: bobs.ID, SurvivorID: choke}, &res))
	assert.True(t, res.Applied)
	m = f.mapData(bobs.ID)
	assert.False(t, hasNode(m, again))
	assert.False(t, edgeSet(m)[choke+">"+choke], "no self-loop from the edge between them")
}
