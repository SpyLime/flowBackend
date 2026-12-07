package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncForkBringsInNewUpstreamNodes(t *testing.T) {
	f := newForkFixture(t, "sync")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{NodeIds: []string{f.rootK, f.aK}})
	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID, "google_bob", nil, &d))
	assert.Equal(t, 0, d.Behind, "nothing grew off the picked nodes")
	assert.Equal(t, 2, d.BehindAll, "b and root->b weren't picked")

	later := f.addNode(f.up.ID, "google_alice", f.a, "Upstream later")
	f.delNode(fk.ID, "google_bob", f.a) // the fork's own choice: syncing doesn't undo it
	var p SyncPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync?scope=all", "", nil, &p))
	assert.ElementsMatch(t, []string{f.bK, key(later)}, p.Nodes)
	assert.Equal(t, []string{f.rootK + "-" + f.bK}, p.Edges, "a->later needs a, which the fork removed")

	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, "/api/v1/maps/"+fk.ID+"/sync?scope=all", "google_alice", nil, nil), "only the fork's editors")
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+fk.ID+"/sync?scope=all", "google_bob", nil, &p))
	m := f.mapData(fk.ID)
	assert.Len(t, m.Nodes, 3)
	assert.Len(t, m.Edges, 1)
	assert.True(t, f.entries(fk.ID)[f.bK].Follow, "synced nodes mirror upstream")
	f.rename(f.up.ID, "google_alice", f.b, "Choke v2")
	assert.Equal(t, "Choke v2", f.node(fk.ID, f.b).Title)

	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync?scope=all", "", nil, &p))
	assert.Empty(t, p.Nodes)
	assert.Empty(t, p.Edges)
	var cmp PullChanges
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/compare", "", nil, &cmp))
	assert.Equal(t, []string{f.aK}, byKind(&cmp)["node-removed"], "synced nodes aren't proposed back")
	assert.Empty(t, byKind(&cmp)["node-added"])
}

func TestSyncPartialForkBringsInOnlyWhatGrewOffIt(t *testing.T) {
	f := newForkFixture(t, "syncbranch") // root -> a, root -> b
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{NodeIds: []string{f.aK}})
	f.clock.TickOne(time.Minute)

	// after the fork: a -> x -> y grows off bob's node; b -> z grows off one he skipped
	x := f.addNode(f.up.ID, "google_alice", f.a, "Off a")
	f.clock.TickOne(time.Second)
	y := f.addNode(f.up.ID, "google_alice", x, "Off x")
	f.clock.TickOne(time.Second)
	z := f.addNode(f.up.ID, "google_alice", f.b, "Off b")

	var p SyncPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync", "", nil, &p))
	assert.Equal(t, SyncBranch, p.Scope)
	assert.True(t, p.Partial)
	assert.ElementsMatch(t, []string{key(x), key(y)}, p.Nodes, "a chain of new nodes off a; not root, b or z")
	assert.ElementsMatch(t, []string{f.aK + "-" + key(x), key(x) + "-" + key(y)}, p.Edges)
	assert.Equal(t, 5, p.AllNodes, "root, b, x, y, z")
	assert.Equal(t, 5, p.AllEdges)
	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID, "google_bob", nil, &d))
	assert.Equal(t, 4, d.Behind)
	assert.Equal(t, 10, d.BehindAll)

	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+fk.ID+"/sync", "google_bob", nil, &p))
	assert.Len(t, f.mapData(fk.ID).Nodes, 3, "a, x, y")
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync", "", nil, &p))
	assert.Empty(t, p.Nodes)
	assert.Empty(t, p.Edges)

	// the whole map is still one click away
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+fk.ID+"/sync?scope=all", "google_bob", nil, &p))
	assert.ElementsMatch(t, []string{f.rootK, f.bK, key(z)}, p.Nodes)
	assert.Len(t, f.mapData(fk.ID).Nodes, 6)
}

func TestSyncWholeForkScopesMatch(t *testing.T) {
	f := newForkFixture(t, "syncwhole")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.clock.TickOne(time.Minute)
	loose := f.addNode(f.up.ID, "google_alice", f.b, "New")
	var p SyncPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync", "", nil, &p))
	assert.False(t, p.Partial)
	assert.Equal(t, []string{key(loose)}, p.Nodes)
	assert.Equal(t, p.AllNodes, len(p.Nodes))
}

func TestRestoreNodeVersion(t *testing.T) {
	f := newForkFixture(t, "restore")
	f.rename(f.up.ID, "google_alice", f.a, "Sweep v2")
	f.rename(f.up.ID, "google_alice", f.a, "Sweep v3")
	path := "/api/v1/maps/" + f.up.ID + "/nodes/" + f.aK + "/restore"

	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, path, "google_bob", map[string]int{"version": 1}, nil), "editors only")
	var h []NodeHistoryEntry
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, path, "google_alice", map[string]int{"version": 1}, &h))
	assert.Equal(t, "Sweep", f.node(f.up.ID, f.a).Title)
	require.Len(t, h, 4)
	assert.Equal(t, VersionRestored, h[0].Kind)
	assert.Equal(t, "v1", h[0].Video)
	assert.Equal(t, 3, h[0].Parent)
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, path, "google_alice", map[string]int{"version": 1}, nil), "already like that")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPost, path, "google_alice", map[string]int{"version": 9}, nil))

	// restoring in a fork makes the node its own, like any edit
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+fk.ID+"/nodes/"+f.aK+"/restore", "google_bob", map[string]int{"version": 3}, nil))
	assert.Equal(t, "Sweep v3", f.node(fk.ID, f.a).Title)
	assert.Equal(t, "Sweep", f.node(f.up.ID, f.a).Title)
	assert.False(t, f.entries(fk.ID)[f.aK].Follow)
}

func TestStars(t *testing.T) {
	f := newForkFixture(t, "stars")
	var other MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Leg locks"}, &other))

	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/star", "", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/star", "google_bob", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/star", "google_admin", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/star", "google_bob", nil, nil), "starring twice counts once")

	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID, "google_bob", nil, &d))
	assert.Equal(t, 2, d.Stars)
	assert.True(t, d.Starred)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID, "google_alice", nil, &d))
	assert.False(t, d.Starred)

	var list []MapSummary
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps?sort=stars", "", nil, &list))
	require.Len(t, list, 2)
	assert.Equal(t, f.up.ID, list[0].ID, "most starred first")
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps?starred=me", "google_bob", nil, &list))
	require.Len(t, list, 1)
	assert.Equal(t, f.up.ID, list[0].ID)

	require.Equal(t, http.StatusOK, f.do(http.MethodDelete, "/api/v1/maps/"+f.up.ID+"/star", "google_bob", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID, "google_bob", nil, &d))
	assert.Equal(t, 1, d.Stars)
	assert.False(t, d.Starred)

	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/maps/"+f.up.ID, "google_alice", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps?starred=me", "google_admin", nil, &list))
	assert.Empty(t, list, "a deleted map's stars go with it")
}

func TestNotifications(t *testing.T) {
	f := newForkFixture(t, "notes")
	type notes struct {
		Items  []NotificationView `json:"items"`
		Unread int                `json:"unread"`
	}
	get := func(user string) notes {
		var n notes
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", user, nil, &n))
		return n
	}
	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodGet, "/api/v1/me/notifications", "", nil, nil))

	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.rename(fk.ID, "google_bob", f.a, "Bob's sweep")
	f.open(fk.ID, "google_bob", "Bob's idea")
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/comments"), "google_alice", map[string]string{"review": ReviewChanges, "body": "Hmm"}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/comments"), "google_bob", map[string]string{"body": "Fixed"}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, f.pullPath(1, "/merge"), "google_alice", nil, nil))

	a := get("google_alice")
	kinds := []string{}
	for _, n := range a.Items {
		kinds = append(kinds, n.Kind)
	}
	assert.Equal(t, []string{NotePullComment, NotePullOpened, NoteMapForked}, kinds, "newest first, nothing about her own actions")
	assert.Equal(t, 3, a.Unread)
	assert.Equal(t, "bob", a.Items[0].ActorRef.Handle)
	assert.Equal(t, 1, a.Items[1].Pull)
	assert.Equal(t, "Bob's idea", a.Items[1].Text)
	assert.Equal(t, fk.ID, a.Items[2].MapID, "links to the new fork")

	b := get("google_bob")
	kinds = []string{}
	for _, n := range b.Items {
		kinds = append(kinds, n.Kind)
	}
	assert.Equal(t, []string{NotePullMerged, NotePullReview}, kinds)
	assert.Equal(t, ReviewChanges, b.Items[1].Text)

	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/members/bob", "google_alice", map[string]int{"role": RoleEditor}, nil))
	b = get("google_bob")
	assert.Equal(t, NoteMemberAdded, b.Items[0].Kind)
	assert.Equal(t, "editor", b.Items[0].Text)
	assert.Equal(t, 3, b.Unread)

	require.Equal(t, http.StatusNoContent, f.do(http.MethodPost, "/api/v1/me/notifications/read", "google_bob", map[string][]int{"seqs": {b.Items[0].Seq}}, nil))
	assert.Equal(t, 2, get("google_bob").Unread)
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPost, "/api/v1/me/notifications/read", "google_bob", map[string][]int{}, nil))
	assert.Zero(t, get("google_bob").Unread)
	assert.Equal(t, 3, get("google_alice").Unread, "each person's are their own")
}

func TestPopularSort(t *testing.T) {
	f := newForkFixture(t, "popular") // alice's "Guard": 3 nodes
	mk := func(user, title string) MapDetail {
		var d MapDetail
		require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", user, NewMapRequest{Title: title}, &d))
		return d
	}
	starred := mk("google_bob", "Starred") // 1 node, 1 star
	forked := mk("google_bob", "Forked")   // 1 node, 1 public fork
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+starred.ID+"/star", "google_alice", nil, nil))
	f.fork(forked.ID, "google_alice", ForkRequest{NewMapRequest: NewMapRequest{Title: "Forked copy"}})
	private := VisibilityPrivate
	secret := mk("google_bob", "Secret fork source")
	fk := f.fork(secret.ID, "google_alice", ForkRequest{NewMapRequest: NewMapRequest{Title: "Hidden"}})
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+fk.ID, "google_alice", MapUpdate{Visibility: &private}, nil))

	var list []MapSummary
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps?sort=popular", "", nil, &list))
	titles := []string{}
	for _, m := range list {
		titles = append(titles, m.Title)
		if m.ID == forked.ID {
			assert.Equal(t, 1, m.Forks)
		}
		if m.ID == secret.ID {
			assert.Equal(t, 0, m.Forks, "private forks aren't counted")
		}
	}
	require.GreaterOrEqual(t, len(titles), 3)
	assert.Equal(t, []string{"Starred", "Forked", "Guard"}, titles[:3], "stars, then forks, then nodes")
}

func TestSyncOffersUpstreamUpdatesToEditedNodes(t *testing.T) {
	f := newForkFixture(t, "syncupdates") // alice's map: root -> a (Sweep), root -> b (Choke)
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.clock.TickOne(time.Minute)

	// bob edits a and b in his fork; then alice edits a and deletes b in hers
	f.rename(fk.ID, "google_bob", f.a, "Sweep (bob)")
	f.rename(fk.ID, "google_bob", f.b, "Choke (bob)")
	f.clock.TickOne(time.Second)
	f.rename(f.up.ID, "google_alice", f.a, "Sweep (alice)")
	f.delNode(f.up.ID, "google_alice", f.b)
	f.rename(f.up.ID, "google_alice", f.root, "Root (alice)") // bob never edited root: it just mirrors

	var p SyncPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync", "", nil, &p))
	require.Len(t, p.Updates, 2)
	byNode := map[string]NodeChange{}
	for _, c := range p.Updates {
		byNode[c.NodeID] = c
	}
	assert.Equal(t, ConflictUpstreamChanged, byNode[f.aK].Conflict)
	assert.Equal(t, "Sweep (alice)", byNode[f.aK].Before.Title, "theirs")
	assert.Equal(t, "Sweep (bob)", byNode[f.aK].After.Title, "mine")
	assert.Equal(t, ConflictDeletedUpstream, byNode[f.bK].Conflict)
	assert.Equal(t, "Root (alice)", f.node(fk.ID, f.root).Title, "mirrored nodes need no sync")
	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID, "google_bob", nil, &d))
	assert.Equal(t, 2, d.Updates)
	assert.Equal(t, 2, d.Behind)

	resolve := "/api/v1/maps/" + fk.ID + "/sync/resolve"
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, resolve, "google_alice", ResolveRequest{NodeID: f.aK, Choice: "theirs"}, nil), "only the fork's editors")
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, resolve, "google_bob", ResolveRequest{NodeID: f.aK, Choice: "edit"}, nil))

	// take theirs on a: it mirrors alice's map again
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, resolve, "google_bob", ResolveRequest{NodeID: f.aK, Choice: "theirs"}, &p))
	assert.Len(t, p.Updates, 1)
	assert.Equal(t, "Sweep (alice)", f.node(fk.ID, f.a).Title)
	assert.True(t, f.entries(fk.ID)[f.aK].Follow)
	f.rename(f.up.ID, "google_alice", f.a, "Sweep v3")
	assert.Equal(t, "Sweep v3", f.node(fk.ID, f.a).Title, "and follows later edits")

	// keep mine on b: alice deleted it, bob keeps it as his own node
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, resolve, "google_bob", ResolveRequest{NodeID: f.bK, Choice: "mine"}, &p))
	assert.Empty(t, p.Updates)
	assert.Equal(t, "Choke (bob)", f.node(fk.ID, f.b).Title)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPost, resolve, "google_bob", ResolveRequest{NodeID: f.bK, Choice: "mine"}, nil), "nothing left to settle")
}

func TestSyncKeepMineStopsAskingUntilUpstreamChangesAgain(t *testing.T) {
	f := newForkFixture(t, "synckeep")
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	f.clock.TickOne(time.Minute)
	f.rename(fk.ID, "google_bob", f.a, "Sweep (bob)")
	f.clock.TickOne(time.Second)
	f.rename(f.up.ID, "google_alice", f.a, "Sweep (alice)")

	var p SyncPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+fk.ID+"/sync/resolve", "google_bob", ResolveRequest{NodeID: f.aK, Choice: "mine"}, &p))
	assert.Empty(t, p.Updates)
	assert.Equal(t, "Sweep (bob)", f.node(fk.ID, f.a).Title)
	assert.Equal(t, "Sweep (alice)", f.node(f.up.ID, f.a).Title, "only the fork changes")

	f.clock.TickOne(time.Second)
	f.rename(f.up.ID, "google_alice", f.a, "Sweep (alice v2)")
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync", "", nil, &p))
	require.Len(t, p.Updates, 1, "a newer upstream change asks again")
	assert.Equal(t, "Sweep (alice v2)", p.Updates[0].Before.Title)
}
