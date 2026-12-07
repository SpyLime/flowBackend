package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *forkFixture) pullPath(n int, rest string) string {
	return fmt.Sprintf("/api/v1/maps/%s/pulls/%d%s", f.up.ID, n, rest)
}

func (f *forkFixture) open(fork, user, title string) PullView {
	var v PullView
	code := f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/pulls", user, OpenPullRequest{From: fork, Title: title}, &v)
	require.Equal(f.t, http.StatusCreated, code)
	return v
}

func (f *forkFixture) getPull(n int, user string) PullView {
	var v PullView
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, f.pullPath(n, ""), user, nil, &v))
	return v
}

func (f *forkFixture) addNode(mapId, user string, from time.Time, title string) time.Time {
	var res openapi.ResponsePostNode
	require.Equal(f.t, http.StatusOK, f.do(http.MethodPost, "/api/v1/node", user, openapi.NodeData{Id: from, Topic: mapId, Title: title}, &res))
	return res.TargetId
}

func (f *forkFixture) delNode(mapId, user string, id time.Time) {
	q := url.Values{"nodeId": {key(id)}, "tid": {mapId}}
	require.Equal(f.t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/node?"+q.Encode(), user, nil, nil))
}

func byKind(c *PullChanges) map[string][]string {
	out := map[string][]string{}
	for _, n := range c.Nodes {
		out["node-"+n.Kind] = append(out["node-"+n.Kind], n.NodeID)
	}
	for _, e := range c.Edges {
		out["edge-"+e.Kind] = append(out["edge-"+e.Kind], e.ID)
	}
	return out
}

func TestPullRequestChangesAndMerge(t *testing.T) {
	f := newForkFixture(t, "pull-merge")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})

	// nothing to propose yet
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/pulls", "google_bob",
		OpenPullRequest{From: fk.ID, Title: "Empty"}, nil))

	f.rename(fk.ID, "google_bob", f.a, "Better sweep")
	added := f.addNode(fk.ID, "google_bob", f.a, "Follow-up")
	f.delNode(fk.ID, "google_bob", f.b)
	var cmp PullChanges
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/compare", "", nil, &cmp))
	k := byKind(&cmp)
	assert.Equal(t, []string{f.aK}, k["node-edited"])
	assert.Equal(t, []string{key(added)}, k["node-added"])
	assert.Equal(t, []string{f.bK}, k["node-removed"])
	assert.Equal(t, []string{f.aK + "-" + key(added)}, k["edge-added"])
	assert.Empty(t, k["edge-removed"], "root->b goes with b")
	assert.Zero(t, cmp.Conflicts)

	// only the fork's editors can open it, and only to its upstream
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/pulls", "google_alice",
		OpenPullRequest{From: fk.ID, Title: "Not mine"}, nil))
	pr := f.open(fk.ID, "google_bob", "Sweeps, improved")
	assert.Equal(t, 1, pr.Number)
	assert.Equal(t, PullOpen, pr.Status)
	assert.True(t, pr.AllowMaintainerEdits)
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/pulls", "google_bob",
		OpenPullRequest{From: fk.ID, Title: "Again"}, nil), "one open PR per fork")

	// the PR follows the fork live
	f.rename(fk.ID, "google_bob", f.root, "Guard (bob)")
	v := f.getPull(1, "")
	require.NotNil(t, v.Changes)
	assert.Len(t, v.Changes.Nodes, 4)
	assert.False(t, v.CanMerge, "anonymous")
	for _, c := range v.Changes.Nodes {
		if c.Kind == ChangeEdited {
			assert.NotNil(t, c.Before, "edits show upstream's side")
		}
	}

	// reviews: not by the author; bob can't merge into alice's map
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, f.pullPath(1, "/comments"), "google_bob", map[string]string{"review": ReviewApprove}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/comments"), "google_bob", map[string]string{"body": "Ready when you are"}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/comments"), "google_alice", map[string]string{"review": ReviewApprove, "body": "Nice"}, nil))
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, f.pullPath(1, "/merge"), "google_bob", nil, nil))

	var merged PullView
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/merge"), "google_alice", nil, &merged))
	assert.Equal(t, PullMerged, merged.Status)
	assert.Nil(t, merged.Changes)
	assert.Len(t, merged.Comments, 2)

	// upstream now has the fork's content, and they're in step again
	assert.Equal(t, "Better sweep", f.node(f.up.ID, f.a).Title)
	assert.Equal(t, "Guard (bob)", f.node(f.up.ID, f.root).Title)
	assert.Equal(t, "Follow-up", f.node(f.up.ID, added).Title)
	assert.Equal(t, f.up.ID, f.node(f.up.ID, added).Topic)
	up := f.mapData(f.up.ID)
	assert.Len(t, up.Nodes, 3, "root, a, the new node; b removed")
	assert.Len(t, up.Edges, 2)
	e := f.entries(fk.ID)
	assert.True(t, e[f.aK].Follow)
	assert.True(t, e[key(added)].Follow)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/compare", "", nil, &cmp))
	assert.Empty(t, cmp.Nodes)
	assert.Empty(t, cmp.Edges)

	// histories line up: upstream's line now runs through bob's version
	h := f.history(f.up.ID, f.a)
	assert.Equal(t, "Better sweep", h[0].Title)
	assert.Equal(t, fk.ID, h[0].MapID)
	var contributors []Contributor
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/contributors", "", nil, &contributors))
	handles := []string{}
	for _, c := range contributors {
		handles = append(handles, c.User.Handle)
	}
	assert.Contains(t, handles, "bob", "merged work is credited")

	// and upstream edits reach the fork again
	f.rename(f.up.ID, "google_alice", f.a, "Alice's again")
	assert.Equal(t, "Alice's again", f.node(fk.ID, f.a).Title)

	// a second PR from the same fork is fine now
	f.rename(fk.ID, "google_bob", f.root, "Guard v3")
	assert.Equal(t, 2, f.open(fk.ID, "google_bob", "More").Number)
	var list []PullView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/pulls", "", nil, &list))
	require.Len(t, list, 2)
	assert.Equal(t, 2, list[0].Number)
	assert.Equal(t, "bob", list[0].AuthorRef.Handle)
}

func TestPullRequestConflicts(t *testing.T) {
	f := newForkFixture(t, "pull-conflict")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.rename(fk.ID, "google_bob", f.a, "Bob's sweep")
	f.rename(fk.ID, "google_bob", f.b, "Bob's choke")
	f.rename(fk.ID, "google_bob", f.root, "Bob's guard")
	f.open(fk.ID, "google_bob", "Bob's ideas")

	// upstream moves on: a and root edited, b deleted
	f.rename(f.up.ID, "google_alice", f.a, "Alice's sweep")
	f.rename(f.up.ID, "google_alice", f.root, "Alice's guard")
	f.delNode(f.up.ID, "google_alice", f.b)

	v := f.getPull(1, "google_alice")
	require.NotNil(t, v.Changes)
	assert.Equal(t, 3, v.Changes.Conflicts)
	conflicts := map[string]NodeChange{}
	for _, c := range v.Changes.Nodes {
		conflicts[c.NodeID] = c
	}
	assert.Equal(t, ConflictUpstreamChanged, conflicts[f.aK].Conflict)
	assert.Equal(t, "Alice's sweep", conflicts[f.aK].Before.Title)
	assert.Equal(t, "Bob's sweep", conflicts[f.aK].After.Title)
	assert.Equal(t, "Sweep", conflicts[f.aK].Base.Title)
	assert.Equal(t, ConflictDeletedUpstream, conflicts[f.bK].Conflict)
	assert.True(t, v.CanMerge, "alice owns upstream")
	assert.True(t, v.CanResolve, "maintainer edits are allowed by default")

	assert.Equal(t, http.StatusConflict, f.do(http.MethodPost, f.pullPath(1, "/merge"), "google_alice", nil, nil))

	// a: keep bob's; root: write a new version; b: keep it as a new node
	resolve := func(user string, req ResolveRequest) int {
		return f.do(http.MethodPost, f.pullPath(1, "/resolve"), user, req, nil)
	}
	require.Equal(t, http.StatusOK, resolve("google_bob", ResolveRequest{NodeID: f.aK, Choice: "mine"}))
	require.Equal(t, http.StatusOK, resolve("google_alice", ResolveRequest{NodeID: f.rootK, Choice: "edit", Title: "Guard (both)"}))
	require.Equal(t, http.StatusOK, resolve("google_bob", ResolveRequest{NodeID: f.bK, Choice: "mine"}))
	assert.Equal(t, http.StatusNotFound, resolve("google_bob", ResolveRequest{NodeID: f.aK, Choice: "mine"}), "already resolved")

	v = f.getPull(1, "google_alice")
	assert.Zero(t, v.Changes.Conflicts)
	k := byKind(v.Changes)
	assert.ElementsMatch(t, []string{f.aK, f.rootK}, k["node-edited"])
	assert.Equal(t, []string{f.bK}, k["node-added"])
	assert.Equal(t, []string{f.rootK + "-" + f.bK}, k["edge-added"])

	h := f.history(fk.ID, f.a)
	assert.Equal(t, VersionResolved, h[0].Kind)
	assert.Equal(t, "Alice's sweep", h[1].Title, "built on upstream's version")

	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/merge"), "google_alice", nil, nil))
	assert.Equal(t, "Bob's sweep", f.node(f.up.ID, f.a).Title)
	assert.Equal(t, "Guard (both)", f.node(f.up.ID, f.root).Title)
	assert.Equal(t, "Bob's choke", f.node(f.up.ID, f.b).Title, "brought back")
	assert.Len(t, f.mapData(f.up.ID).Edges, 2)
}

func TestPullRequestTheirsAndClose(t *testing.T) {
	f := newForkFixture(t, "pull-theirs")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.rename(fk.ID, "google_bob", f.a, "Bob's sweep")
	f.rename(fk.ID, "google_bob", f.b, "Bob's choke")
	f.open(fk.ID, "google_bob", "Two edits")
	f.rename(f.up.ID, "google_alice", f.a, "Alice's sweep")

	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/resolve"), "google_bob",
		ResolveRequest{NodeID: f.aK, Choice: "theirs"}, nil))
	assert.Equal(t, "Alice's sweep", f.node(fk.ID, f.a).Title)
	assert.True(t, f.entries(fk.ID)[f.aK].Follow, "following again")
	f.rename(f.up.ID, "google_alice", f.a, "Alice's sweep v2")
	assert.Equal(t, "Alice's sweep v2", f.node(fk.ID, f.a).Title)

	v := f.getPull(1, "")
	assert.Equal(t, []string{f.bK}, byKind(v.Changes)["node-edited"])

	// the author can close it
	var closed PullView
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/close"), "google_bob", nil, &closed))
	assert.Equal(t, PullClosed, closed.Status)
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, f.pullPath(1, "/merge"), "google_alice", nil, nil))
	assert.Equal(t, "Alice's sweep v2", f.node(f.up.ID, f.a).Title)
	assert.Equal(t, "Choke", f.node(f.up.ID, f.b).Title, "closing changes nothing upstream")
}

func TestPullRequestVisibility(t *testing.T) {
	f := newForkFixture(t, "pull-visibility")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.rename(fk.ID, "google_bob", f.a, "Bob's sweep")
	f.open(fk.ID, "google_bob", "Hi")

	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, f.pullPath(1, ""), "", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, f.pullPath(1, ""), "google_bob", nil, nil), "bob lost access to upstream")
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, f.pullPath(1, ""), "google_alice", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, f.pullPath(9, ""), "google_alice", nil, nil))
}
