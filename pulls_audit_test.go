package main

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// F8: merging a PR into a map that is itself a fork stops that map following
// its own upstream for the merged node, so the merged content sticks.
func TestPullMergeIntoForkStopsFollowing(t *testing.T) {
	f := newForkFixture(t, "pull-merge-into-fork")
	mid := f.fork(f.up.ID, "google_bob", ForkRequest{})
	end := f.fork(mid.ID, "google_alice", ForkRequest{})
	require.True(t, f.entries(mid.ID)[f.aK].Follow)

	f.rename(end.ID, "google_alice", f.a, "End's sweep")
	var pr PullView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+mid.ID+"/pulls", "google_alice",
		OpenPullRequest{From: end.ID, Title: "Sweep"}, &pr))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mid.ID+"/pulls/1/merge", "google_bob", nil, nil))

	assert.Equal(t, "End's sweep", f.node(mid.ID, f.a).Title)
	assert.False(t, f.entries(mid.ID)[f.aK].Follow, "mid diverged from its upstream")
	assert.Equal(t, "End's sweep", f.history(mid.ID, f.a)[0].Title)

	// an upstream edit no longer overwrites the merged content
	f.rename(f.up.ID, "google_alice", f.a, "Top's sweep")
	assert.Equal(t, "End's sweep", f.node(mid.ID, f.a).Title)
	var cmp PullChanges
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+mid.ID+"/compare", "", nil, &cmp))
	assert.Contains(t, byKind(&cmp)["node-edited"], f.aK, "mid can propose the merged edit upstream")
}

// F10: merging a picked PR leaves the fork's edge snapshot against its own
// upstream alone.
func TestPickedPullMergeKeepsForkEdgeSnapshot(t *testing.T) {
	f := newForkFixture(t, "picked-pull-snapshot") // root -> a, root -> b
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	edgeRB := f.rootK + "-" + f.bK
	q := url.Values{"edgeId": {edgeRB}}
	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/map/"+fk.ID+"/edge?"+q.Encode(), "google_bob", nil, nil))
	var p SyncPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync?scope=all", "", nil, &p))
	require.Empty(t, p.Edges)

	// Bob picks a node from Alice's other map into his fork and improves it
	var other MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Other"}, &other))
	oRoot := f.nodes(other.ID, "")[0].Id
	x := f.addNode(other.ID, "google_alice", oRoot, "Kimura")
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+fk.ID+"/pick", "google_bob",
		PickRequest{From: other.ID, NodeIds: []string{key(x)}, AttachTo: f.rootK}, nil))
	f.rename(fk.ID, "google_bob", x, "Kimura (better)")
	var pr PullView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+other.ID+"/pulls", "google_bob",
		OpenPullRequest{From: fk.ID, Title: "Kimura"}, &pr))
	require.True(t, pr.Picked)
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+other.ID+"/pulls/"+itoa(pr.Number)+"/merge", "google_alice", nil, nil))
	assert.Equal(t, "Kimura (better)", f.node(other.ID, x).Title)

	// the deleted upstream edge is still the fork's choice, not something new
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync?scope=all", "", nil, &p))
	assert.NotContains(t, p.Edges, edgeRB)
	var cmp PullChanges
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/compare", "", nil, &cmp))
	assert.Contains(t, byKind(&cmp)["edge-removed"], edgeRB)
}

// F11: a merge request only shows the survivor's content to those who can see
// its map, and only they can accept it.
func TestMergeViewHidesPrivateSurvivor(t *testing.T) {
	f := newForkFixture(t, "merge-private-survivor")
	var bobs MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's game"}, &bobs))
	y := f.addNode(bobs.ID, "google_bob", f.nodes(bobs.ID, "")[0].Id, "Bob's choke")
	var res ProposeMergeResult
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/merges", "google_bob",
		ProposeMerge{NodeID: f.bK, From: bobs.ID, SurvivorID: key(y)}, &res))
	require.False(t, res.Applied)
	path := "/api/v1/maps/" + f.up.ID + "/merges/" + itoa(res.Merge.Number)
	var v NodeMergeView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, path, "", nil, &v))
	assert.Equal(t, "Bob's choke", v.Survivor.Title, "public survivor shows")

	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+bobs.ID, "google_bob", MapUpdate{Visibility: &private}, nil))
	f.rename(bobs.ID, "google_bob", y, "Secret choke")

	v = NodeMergeView{}
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, path, "", nil, &v))
	assert.True(t, v.Survivor.Gone)
	assert.Empty(t, v.Survivor.Title)
	var list []NodeMergeView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/merges", "google_alice", nil, &list))
	require.NotEmpty(t, list)
	for _, m := range list {
		assert.NotEqual(t, "Secret choke", m.Survivor.Title)
	}
	v = NodeMergeView{}
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, path, "google_bob", nil, &v))
	assert.Equal(t, "Secret choke", v.Survivor.Title, "bob can see his own map")

	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, path+"/accept", "google_alice", nil, nil))
	assert.Equal(t, "Choke", f.node(f.up.ID, f.b).Title)
}

// F13: authorship alone doesn't let a former fork editor resolve conflicts.
func TestCanResolvePullNeedsForkRole(t *testing.T) {
	pr := PullRequest{Author: "carol", AllowMaintainerEdits: true}
	assert.False(t, canResolvePull(pr, "carol", RoleNone, RoleNone), "author removed from the fork")
	assert.False(t, canResolvePull(pr, "carol", RoleNone, RoleViewer))
	assert.True(t, canResolvePull(pr, "carol", RoleNone, RoleEditor))
	assert.True(t, canResolvePull(pr, "alice", RoleMaintainer, RoleNone))
	pr.AllowMaintainerEdits = false
	assert.False(t, canResolvePull(pr, "alice", RoleMaintainer, RoleNone))
	assert.False(t, canResolvePull(pr, "", RoleMaintainer, RoleOwner))
}
