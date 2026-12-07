package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/go-pkgz/auth/token"
	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// forkFixture is alice's map "Guard" with a root, two children and edges
// root->a, root->b.
type forkFixture struct {
	*mapsFixture
	up            MapDetail
	root, a, b    time.Time
	rootK, aK, bK string
}

func newForkFixture(t *testing.T, name string) *forkFixture {
	f := &forkFixture{mapsFixture: newMapsFixture(t, name)}
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Guard", Tags: []string{"bjj"}}, &f.up))
	f.root = f.nodes(f.up.ID, "")[0].Id
	var res openapi.ResponsePostNode
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/node", "google_alice", openapi.NodeData{Id: f.root, Topic: f.up.ID, Title: "Sweep"}, &res))
	f.a = res.TargetId
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/node", "google_alice", openapi.NodeData{Id: f.root, Topic: f.up.ID, Title: "Choke"}, &res))
	f.b = res.TargetId
	f.rootK, f.aK, f.bK = key(f.root), key(f.a), key(f.b)
	return f
}

func key(t time.Time) string { return t.Format(time.RFC3339Nano) }

func (f *forkFixture) nodes(mapId, user string) []openapi.FlowNode {
	var m openapi.MapData
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, "/api/v1/map/"+mapId, user, nil, &m))
	return m.Nodes
}

func (f *forkFixture) mapData(mapId string) openapi.MapData {
	var m openapi.MapData
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, "/api/v1/map/"+mapId, "google_admin", nil, &m))
	return m
}

func (f *forkFixture) node(mapId string, id time.Time) openapi.NodeData {
	var n openapi.NodeData
	q := url.Values{"nodeId": {key(id)}, "tid": {mapId}}
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, "/api/v1/node?"+q.Encode(), "google_admin", nil, &n))
	return n
}

func (f *forkFixture) rename(mapId, user string, id time.Time, title string) {
	require.Equal(f.t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/title", user, openapi.NodeData{Id: id, Topic: mapId, Title: title}, nil))
}

func (f *forkFixture) fork(src, user string, req ForkRequest) MapDetail {
	var d MapDetail
	if code := f.do(http.MethodPost, "/api/v1/maps/"+src+"/forks", user, req, &d); code != http.StatusCreated {
		rec := httptestPost(f.mapsFixture, "/api/v1/maps/"+src+"/forks", user, req)
		f.t.Fatalf("fork: %d %s", code, rec)
	}
	return d
}

func (f *forkFixture) entries(mapId string) map[string]NodeEntry {
	var e map[string]NodeEntry
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+mapId+"/entries", "google_admin", nil, &e))
	return e
}

func (f *forkFixture) history(mapId string, id time.Time) []NodeHistoryEntry {
	var h []NodeHistoryEntry
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+mapId+"/nodes/"+key(id)+"/history", "google_admin", nil, &h))
	return h
}

func TestForkSelectionCopiesNodesAndEdgesBetweenThem(t *testing.T) {
	f := newForkFixture(t, "fork-selection")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{NodeIds: []string{f.rootK, f.aK}})

	assert.Equal(t, "Guard", fk.Title, "a fork takes the source's title by default")
	assert.Equal(t, []string{"bjj"}, fk.Tags)
	assert.Equal(t, "bob", fk.Owner.Handle)
	assert.Equal(t, RoleOwner, fk.MyRole)
	require.NotNil(t, fk.ForkedFrom)
	assert.Equal(t, f.up.ID, fk.ForkedFrom.ID)
	assert.Equal(t, "alice-smith", fk.ForkedFrom.Handle)

	m := f.mapData(fk.ID)
	require.Len(t, m.Nodes, 2)
	assert.ElementsMatch(t, []time.Time{f.root, f.a}, []time.Time{m.Nodes[0].Id, m.Nodes[1].Id}, "same node ids as upstream")
	require.Len(t, m.Edges, 1, "only the edge between picked nodes")
	assert.Equal(t, f.root, m.Edges[0].Source)
	assert.Equal(t, f.a, m.Edges[0].Target)
	assert.Equal(t, fk.ID, f.node(fk.ID, f.a).Topic)

	e := f.entries(fk.ID)
	require.Len(t, e, 2)
	assert.True(t, e[f.aK].Follow)
	assert.Equal(t, "Guard", e[f.aK].Upstream.Title)
	assert.Empty(t, f.entries(f.up.ID), "the original holds no fork entries")

	var up MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID, "", nil, &up))
	assert.Equal(t, 1, up.ForkCount)
	var forks []MapSummary
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID+"/forks", "", nil, &forks))
	require.Len(t, forks, 1)
	assert.Equal(t, fk.ID, forks[0].ID)

	// a second fork of the same map by the same person gets its own URL name
	fk2 := f.fork(f.up.ID, "google_bob", ForkRequest{})
	assert.NotEqual(t, fk.Slug, fk2.Slug)
	assert.Len(t, f.mapData(fk2.ID).Nodes, 3, "no selection forks everything")
}

func TestForkRules(t *testing.T) {
	f := newForkFixture(t, "fork-rules")
	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/forks", "", ForkRequest{}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/forks", "google_bob",
		ForkRequest{NodeIds: []string{"2001-01-01T00:00:00Z"}}, nil), "nothing picked")

	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/forks", "google_bob", ForkRequest{}, nil),
		"can't fork what you can't see")
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/members/bob", "google_alice", map[string]int{"role": RoleViewer}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/forks", "google_bob",
		ForkRequest{NewMapRequest: NewMapRequest{Visibility: VisibilityPublic}}, nil), "a private map's fork can't be public")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	assert.Equal(t, VisibilityPrivate, fk.Visibility)
}

func TestForkFollowsUntilEdited(t *testing.T) {
	f := newForkFixture(t, "fork-follow")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})

	// upstream edits show up in the fork
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep")
	assert.Equal(t, "Scissor sweep", f.node(fk.ID, f.a).Title)
	assert.True(t, f.entries(fk.ID)[f.aK].Follow)
	assert.Len(t, f.history(fk.ID, f.a), 2, "the fork sees upstream's history")

	// the fork's first edit makes the node its own
	f.rename(fk.ID, "google_bob", f.a, "Scissor sweep (bob's way)")
	assert.False(t, f.entries(fk.ID)[f.aK].Follow)
	assert.Equal(t, "Scissor sweep", f.node(f.up.ID, f.a).Title, "the fork's edit stays in the fork")
	h := f.history(fk.ID, f.a)
	require.Len(t, h, 3)
	assert.Equal(t, "Scissor sweep (bob's way)", h[0].Title)
	assert.Equal(t, fk.ID, h[0].MapID)
	assert.Equal(t, h[1].N, h[0].Parent, "built on upstream's version")

	// later upstream edits no longer reach it, and its history stays its own
	f.rename(f.up.ID, "google_alice", f.a, "Scissor sweep v3")
	assert.Equal(t, "Scissor sweep (bob's way)", f.node(fk.ID, f.a).Title)
	assert.Len(t, f.history(fk.ID, f.a), 3)
	uh := f.history(f.up.ID, f.a)
	require.Len(t, uh, 3, "upstream's history leaves out the fork's edit")
	assert.Equal(t, "Scissor sweep v3", uh[0].Title)
	assert.Equal(t, uh[1].N, uh[0].Parent)

	// contributors follow the fork's line
	var contributors []Contributor
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/contributors", "", nil, &contributors))
	byHandle := map[string]Contributor{}
	for _, c := range contributors {
		byHandle[c.User.Handle] = c
	}
	assert.Equal(t, 1, byHandle["bob"].Versions)
	assert.Equal(t, 3+1, byHandle["alice-smith"].Versions, "3 nodes created, plus the rename before bob's edit")

	// a video added upstream reaches a node the fork still follows
	link := "https://www.youtube.com/watch?v=abcdefghijk"
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/videoEdit", "google_alice",
		openapi.NodeData{Id: f.b, Topic: f.up.ID, YoutubeLinks: []openapi.LinkData{{Link: link, Votes: 1}}}, nil))
	require.Len(t, f.node(fk.ID, f.b).YoutubeLinks, 1)
}

func TestForkOfAFork(t *testing.T) {
	f := newForkFixture(t, "fork-chain")
	mid := f.fork(f.up.ID, "google_bob", ForkRequest{})
	end := f.fork(mid.ID, "google_alice", ForkRequest{NodeIds: []string{f.aK, f.bK}})
	assert.Equal(t, mid.ID, end.ForkedFrom.ID)

	f.rename(f.up.ID, "google_alice", f.a, "From the top")
	assert.Equal(t, "From the top", f.node(end.ID, f.a).Title, "edits flow down the chain")

	f.rename(mid.ID, "google_bob", f.b, "Middle's choke")
	f.rename(f.up.ID, "google_alice", f.b, "Top's choke")
	assert.Equal(t, "Middle's choke", f.node(end.ID, f.b).Title, "the end follows the middle, which diverged")
	assert.Equal(t, mid.ID, f.history(end.ID, f.b)[0].MapID)
}

func TestVotesAreSharedAcrossForks(t *testing.T) {
	f := newForkFixture(t, "fork-votes")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.rename(fk.ID, "google_bob", f.a, "Bob's sweep") // votes are shared even once diverged

	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/battleVote", "google_bob",
		openapi.NodeData{Id: f.a, Topic: fk.ID, BattleTested: 1}, nil))
	assert.Equal(t, int32(1), f.node(f.up.ID, f.a).BattleTested)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/battleVote", "google_bob",
		openapi.NodeData{Id: f.a, Topic: f.up.ID, BattleTested: 1}, nil))
	assert.Equal(t, f.node(f.up.ID, f.a).BattleTested, f.node(fk.ID, f.a).BattleTested,
		"one person, one vote, whichever map they vote from")
}

func TestDeletingNodesAcrossForks(t *testing.T) {
	f := newForkFixture(t, "fork-delete")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/node/battleVote", "google_bob",
		openapi.NodeData{Id: f.b, Topic: f.up.ID, BattleTested: 1}, nil))

	// the fork removing a node leaves upstream, and bob's vote on it, alone
	del := func(mapId, user string, id time.Time) int {
		q := url.Values{"nodeId": {key(id)}, "tid": {mapId}}
		return f.do(http.MethodDelete, "/api/v1/node?"+q.Encode(), user, nil, nil)
	}
	require.Equal(t, http.StatusNoContent, del(fk.ID, "google_bob", f.b))
	assert.Len(t, f.mapData(fk.ID).Nodes, 2)
	assert.Len(t, f.mapData(f.up.ID).Nodes, 3)
	var bob openapi.User
	require.NoError(t, f.db.View(func(tx *bolt.Tx) (err error) { bob, err = getUserRx(tx, "google_bob"); return }))
	assert.Len(t, bob.BattleTestedUp, 1)
	_, has := f.entries(fk.ID)[f.bK]
	assert.False(t, has, "removed nodes aren't listed")

	// upstream removing a node the fork follows: the fork keeps it, marked
	f.rename(f.up.ID, "google_alice", f.a, "Last words")
	require.Equal(t, http.StatusNoContent, del(f.up.ID, "google_alice", f.a))
	assert.Equal(t, "Last words", f.node(fk.ID, f.a).Title)
	e := f.entries(fk.ID)[f.aK]
	assert.True(t, e.RemovedUpstream)
	assert.False(t, e.Follow)
	assert.Len(t, f.history(fk.ID, f.a), 2)
}

func TestPrivateOrDeletedUpstreamFreezesForks(t *testing.T) {
	f := newForkFixture(t, "fork-pin")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})

	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	f.rename(f.up.ID, "google_alice", f.a, "Secret")
	assert.Equal(t, "Sweep", f.node(fk.ID, f.a).Title, "a fork stops following a map that went private")
	assert.Len(t, f.history(fk.ID, f.a), 1)
	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID, "google_bob", nil, &d))
	assert.True(t, d.ForkedFrom.Gone, "bob can't see where it came from any more")

	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/maps/"+f.up.ID, "google_alice", nil, nil))
	assert.Len(t, f.mapData(fk.ID).Nodes, 3, "the fork outlives its upstream")
	f.rename(fk.ID, "google_bob", f.a, "Mine now")
	assert.Equal(t, "Mine now", f.node(fk.ID, f.a).Title)
}

func httptestPost(f *mapsFixture, path, userId string, body interface{}) string {
	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(body)
	req := httptest.NewRequest(http.MethodPost, path, &buf)
	jwt, _ := createUserToken(token.User{ID: userId, Name: userId}, f.secret)
	req.AddCookie(&http.Cookie{Name: "flow_jwt", Value: jwt})
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec.Body.String()
}
