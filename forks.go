package main

// Forks. A fork is a map made from some or all of another map's nodes. It
// keeps the same node ids, so votes (D1) and version history are shared.
//
//	forks/<upstream map id>/<fork map id>      -> ""        forks of a map
//	forkentries/<fork map id>/<node id>        -> ForkEntry how a fork holds a node
//	nodecopies/<node id>/<map id>              -> ""        maps holding a node, once forked
//
// A node the fork hasn't edited "follows" upstream: upstream edits are copied
// into the fork as they happen. The fork's first edit makes the node its own.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

const (
	KeyForks       = "forks"
	KeyPickers     = "pickers" // pickers/<source map>/<map that picked from it>
	KeyForkEntries = "forkentries"
	KeyNodeCopies  = "nodecopies"
	KeyHeads       = "heads"     // heads/<map id>/<node id> -> version the map shows
	KeyForkEdges   = "forkedges" // forkedges/<fork id>/<edge id> -> edges it was forked with
)

// ForkEntry is how a fork holds one of the nodes it was forked with.
type ForkEntry struct {
	Upstream        string `json:"upstream"`                  // map it came from
	Follow          bool   `json:"follow"`                    // still mirrors upstream
	Base            int    `json:"base"`                      // upstream version it last had
	RemovedUpstream bool   `json:"removedUpstream,omitempty"` // upstream deleted the node
	Removed         bool   `json:"removed,omitempty"`         // the fork deleted the node
}

// ForkRequest is the body of POST /api/v1/maps/{id}/forks.
type ForkRequest struct {
	NewMapRequest
	NodeIds []string `json:"nodeIds"`           // empty: the whole map
	Release string   `json:"release,omitempty"` // fork a release of the map instead of the live map
}

func forkEntryTx(tx *bolt.Tx, mapId, nodeId string) (ForkEntry, bool) {
	var e ForkEntry
	root := tx.Bucket([]byte(KeyForkEntries))
	if root == nil {
		return e, false
	}
	b := root.Bucket([]byte(mapId))
	if b == nil {
		return e, false
	}
	v := b.Get([]byte(nodeId))
	if v == nil || json.Unmarshal(v, &e) != nil {
		return e, false
	}
	return e, true
}

func putForkEntryTx(tx *bolt.Tx, mapId, nodeId string, e ForkEntry) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyForkEntries))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(mapId))
	if err != nil {
		return err
	}
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	return b.Put([]byte(nodeId), data)
}

// forkEntriesTx returns all of a map's fork entries by node id.
func forkEntriesTx(tx *bolt.Tx, mapId string) map[string]ForkEntry {
	out := map[string]ForkEntry{}
	root := tx.Bucket([]byte(KeyForkEntries))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	root.Bucket([]byte(mapId)).ForEach(func(k, v []byte) error {
		var e ForkEntry
		if json.Unmarshal(v, &e) == nil {
			out[string(k)] = e
		}
		return nil
	})
	return out
}

// forksOfTx lists the ids of maps forked directly from mapId.
func forksOfTx(tx *bolt.Tx, mapId string) []string {
	var out []string
	root := tx.Bucket([]byte(KeyForks))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	root.Bucket([]byte(mapId)).ForEach(func(k, _ []byte) error {
		out = append(out, string(k))
		return nil
	})
	return out
}

func addNodeCopyTx(tx *bolt.Tx, nodeId, mapId string) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyNodeCopies))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(nodeId))
	if err != nil {
		return err
	}
	return b.Put([]byte(mapId), []byte{})
}

// nodeCopiesTx lists the maps that hold nodeId. Empty if it was never forked.
func nodeCopiesTx(tx *bolt.Tx, nodeId string) []string {
	var out []string
	root := tx.Bucket([]byte(KeyNodeCopies))
	if root == nil || root.Bucket([]byte(nodeId)) == nil {
		return out
	}
	root.Bucket([]byte(nodeId)).ForEach(func(k, _ []byte) error {
		out = append(out, string(k))
		return nil
	})
	return out
}

// dropNodeCopyTx records that mapId no longer holds nodeId, and reports
// whether another map still does.
func dropNodeCopyTx(tx *bolt.Tx, nodeId, mapId string) (heldElsewhere bool, err error) {
	root := tx.Bucket([]byte(KeyNodeCopies))
	if root == nil || root.Bucket([]byte(nodeId)) == nil {
		return false, nil
	}
	b := root.Bucket([]byte(nodeId))
	if err = b.Delete([]byte(mapId)); err != nil {
		return
	}
	k, _ := b.Cursor().First()
	if k == nil {
		return false, root.DeleteBucket([]byte(nodeId))
	}
	return true, nil
}

func readNodeTx(tx *bolt.Tx, mapId, nodeId string) (*bolt.Bucket, openapi.NodeData, bool) {
	var node openapi.NodeData
	topics := tx.Bucket([]byte(KeyTopics))
	if topics == nil || topics.Bucket([]byte(mapId)) == nil {
		return nil, node, false
	}
	nodes := topics.Bucket([]byte(mapId)).Bucket([]byte(KeyNodes))
	if nodes == nil {
		return nil, node, false
	}
	v := nodes.Get([]byte(nodeId))
	if v == nil || json.Unmarshal(v, &node) != nil {
		return nodes, node, false
	}
	return nodes, node, true
}

func writeNode(nodes *bolt.Bucket, nodeId string, node openapi.NodeData) error {
	data, err := json.Marshal(node)
	if err != nil {
		return err
	}
	return nodes.Put([]byte(nodeId), data)
}

// ---------- versions along a map's line ----------

// headVersionTx is the version of nodeId that mapId currently shows: its own
// latest, or for a node it holds from upstream, upstream's (while following)
// or the one it last had (once it stopped following).
func headVersionTx(tx *bolt.Tx, mapId, nodeId string, versions []NodeVersion) int {
	if len(versions) == 0 {
		return 0
	}
	seen := map[string]bool{}
	for m := mapId; m != "" && !seen[m]; {
		seen[m] = true
		e, forked := forkEntryTx(tx, m, nodeId)
		if forked && e.Follow {
			m = e.Upstream
			continue
		}
		if h := ownHeadTx(tx, m, nodeId, versions); h > 0 {
			return h
		}
		if !forked {
			break
		}
		if e.Base > 0 {
			return e.Base
		}
		m = e.Upstream
	}
	return versions[len(versions)-1].N
}

// ownHeadTx is the version mapId itself last set for nodeId: its stored head,
// or for data from before heads were stored, its latest own version. 0 if none.
func ownHeadTx(tx *bolt.Tx, mapId, nodeId string, versions []NodeVersion) int {
	if root := tx.Bucket([]byte(KeyHeads)); root != nil {
		if b := root.Bucket([]byte(mapId)); b != nil {
			if v := b.Get([]byte(nodeId)); v != nil {
				var n int
				fmt.Sscanf(string(v), "%d", &n)
				return n
			}
		}
	}
	for i := len(versions) - 1; i >= 0; i-- {
		if versions[i].MapID == mapId {
			return versions[i].N
		}
	}
	return 0
}

// setHeadTx records that mapId shows version n of nodeId.
func setHeadTx(tx *bolt.Tx, mapId, nodeId string, n int) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyHeads))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(mapId))
	if err != nil {
		return err
	}
	return b.Put([]byte(nodeId), []byte(fmt.Sprint(n)))
}

// dropHeadTx forgets mapId's own head for nodeId, e.g. when it goes back to
// following upstream.
func dropHeadTx(tx *bolt.Tx, mapId, nodeId string) error {
	if root := tx.Bucket([]byte(KeyHeads)); root != nil {
		if b := root.Bucket([]byte(mapId)); b != nil {
			return b.Delete([]byte(nodeId))
		}
	}
	return nil
}

// lineageTx is the chain of versions leading to what mapId shows, newest first.
func lineageTx(tx *bolt.Tx, mapId, nodeId string, versions []NodeVersion) []NodeVersion {
	var out []NodeVersion
	n := headVersionTx(tx, mapId, nodeId, versions)
	for n > 0 && n <= len(versions) {
		v := versions[n-1]
		if v.N != n { // versions are numbered 1..N; bail out if not
			break
		}
		out = append(out, v)
		if v.Parent >= n {
			break
		}
		n = v.Parent
	}
	return out
}

// ---------- forking ----------

// forkMapTx forks src into a new map owned by user, taking nodeIds (all of
// src's nodes when empty) and the edges between them.
func forkMapTx(tx *bolt.Tx, clock Clock, src MapMeta, req ForkRequest, user openapi.User) (MapMeta, error) {
	if src.Visibility == VisibilityPrivate {
		if req.Visibility == VisibilityPublic {
			return MapMeta{}, errors.New("a fork of a private map must be private")
		}
		req.Visibility = VisibilityPrivate
	}
	if strings.TrimSpace(req.Title) == "" {
		req.Title = src.Title
	}
	if req.Tags == nil {
		req.Tags = src.Tags
	}
	if strings.TrimSpace(req.Description) == "" {
		req.Description = src.Description
	}
	_, srcNodes, ok := readNodesBucketTx(tx, src.ID)
	if !ok {
		return MapMeta{}, errMapNotFound
	}

	want := map[string]bool{}
	for _, id := range req.NodeIds {
		want[id] = true
	}
	type picked struct {
		key  string
		node openapi.NodeData
	}
	var nodes []picked
	// a release supplies the nodes and edges as they were then; the fork
	// holds each at the release's version, no longer following the live map
	var rel *Release
	if req.Release != "" {
		r, err := getReleaseTx(tx, src.ID, req.Release)
		if err != nil {
			return MapMeta{}, err
		}
		rel = &r
		for id, raw := range r.Nodes {
			if len(want) > 0 && !want[id] {
				continue
			}
			var n openapi.NodeData
			if json.Unmarshal(raw, &n) == nil {
				nodes = append(nodes, picked{id, n})
			}
		}
	} else {
		err := srcNodes.ForEach(func(k, v []byte) error {
			if len(want) > 0 && !want[string(k)] {
				return nil
			}
			var n openapi.NodeData
			if json.Unmarshal(v, &n) == nil {
				nodes = append(nodes, picked{string(k), n})
			}
			return nil
		})
		if err != nil {
			return MapMeta{}, err
		}
	}
	if len(nodes) == 0 {
		return MapMeta{}, errors.New("pick at least one node to fork")
	}

	meta, err := newMapRecordTx(tx, clock, "", req.NewMapRequest, user)
	if err != nil {
		return meta, err
	}
	meta.ForkedFrom = src.ID
	if root := firstNodeKeyTx(tx, src.ID); root != "" {
		for _, p := range nodes { // the fork starts where its source does, when it took that node
			if p.key == root {
				meta.RootNode = root
				break
			}
		}
	}
	if err = putMapMetaTx(tx, meta); err != nil {
		return meta, err
	}
	topic, err := createMapBucketsTx(tx, meta.ID)
	if err != nil {
		return meta, err
	}
	dst := topic.Bucket([]byte(KeyNodes))

	held := map[string]bool{}
	for _, p := range nodes {
		versions, err := nodeVersionsTx(tx, p.key)
		if err != nil {
			return meta, err
		}
		n := p.node
		n.Topic = meta.ID
		if err = writeNode(dst, p.key, n); err != nil {
			return meta, err
		}
		e := ForkEntry{Upstream: src.ID, Follow: true, Base: headVersionTx(tx, src.ID, p.key, versions)}
		if rel != nil {
			e.Follow, e.Base = false, rel.Heads[p.key]
			e.RemovedUpstream = srcNodes.Get([]byte(p.key)) == nil
		}
		if err = putForkEntryTx(tx, meta.ID, p.key, e); err != nil {
			return meta, err
		}
		if err = addNodeCopyTx(tx, p.key, src.ID); err != nil {
			return meta, err
		}
		if err = addNodeCopyTx(tx, p.key, meta.ID); err != nil {
			return meta, err
		}
		held[p.key] = true
	}

	edgeSource := map[string][]byte{}
	if rel != nil {
		for k, v := range rel.Edges {
			edgeSource[k] = v
		}
	} else if srcEdges := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(src.ID)).Bucket([]byte(KeyEdges)); srcEdges != nil {
		srcEdges.ForEach(func(k, v []byte) error {
			edgeSource[string(k)] = append([]byte{}, v...)
			return nil
		})
	}
	if len(edgeSource) > 0 {
		dstEdges := topic.Bucket([]byte(KeyEdges))
		snapRoot, err := tx.CreateBucketIfNotExists([]byte(KeyForkEdges))
		if err != nil {
			return meta, err
		}
		snap, err := snapRoot.CreateBucketIfNotExists([]byte(meta.ID))
		if err != nil {
			return meta, err
		}
		for k, v := range edgeSource {
			var e openapi.Edge
			if json.Unmarshal(v, &e) != nil {
				continue
			}
			if held[e.Source.Format(time.RFC3339Nano)] && held[e.Target.Format(time.RFC3339Nano)] {
				if err := snap.Put([]byte(k), []byte{}); err != nil {
					return meta, err
				}
				if err := dstEdges.Put([]byte(k), v); err != nil {
					return meta, err
				}
			}
		}
	}

	forks, err := tx.CreateBucketIfNotExists([]byte(KeyForks))
	if err != nil {
		return meta, err
	}
	of, err := forks.CreateBucketIfNotExists([]byte(src.ID))
	if err != nil {
		return meta, err
	}
	return meta, of.Put([]byte(meta.ID), []byte{})
}

func readNodesBucketTx(tx *bolt.Tx, mapId string) (*bolt.Bucket, *bolt.Bucket, bool) {
	topics := tx.Bucket([]byte(KeyTopics))
	if topics == nil || topics.Bucket([]byte(mapId)) == nil {
		return nil, nil, false
	}
	t := topics.Bucket([]byte(mapId))
	if t.Bucket([]byte(KeyNodes)) == nil {
		return t, nil, false
	}
	return t, t.Bucket([]byte(KeyNodes)), true
}

// ---------- keeping forks in step ----------

// nodeContentChangedTx runs after a node's title, description or videos change
// in mapId: the node becomes the map's own, and forks still following it get
// the new content.
func nodeContentChangedTx(tx *bolt.Tx, mapId, nodeId string) error {
	if e, ok := forkEntryTx(tx, mapId, nodeId); ok && e.Follow {
		e.Follow = false
		versions, err := nodeVersionsTx(tx, nodeId)
		if err != nil {
			return err
		}
		if len(versions) > 0 {
			e.Base = versions[len(versions)-1].Parent
		}
		if err := putForkEntryTx(tx, mapId, nodeId, e); err != nil {
			return err
		}
	}
	return propagateTx(tx, mapId, nodeId, map[string]bool{})
}

func propagateTx(tx *bolt.Tx, mapId, nodeId string, seen map[string]bool) error {
	if seen[mapId] {
		return nil
	}
	seen[mapId] = true
	_, src, ok := readNodeTx(tx, mapId, nodeId)
	if !ok {
		return nil
	}
	versions, err := nodeVersionsTx(tx, nodeId)
	if err != nil {
		return err
	}
	head := headVersionTx(tx, mapId, nodeId, versions)
	for _, fork := range followersOfTx(tx, mapId) {
		e, ok := forkEntryTx(tx, fork, nodeId)
		if !ok || !e.Follow || e.Upstream != mapId {
			continue
		}
		if !forkOwnerSeesTx(tx, mapId, fork) {
			continue // the fork's owner can no longer see this private map
		}
		nodes, n, ok := readNodeTx(tx, fork, nodeId)
		if !ok {
			continue
		}
		n.Title, n.Description, n.YoutubeLinks, n.EditedBy = src.Title, src.Description, src.YoutubeLinks, src.EditedBy
		if err := writeNode(nodes, nodeId, n); err != nil {
			return err
		}
		e.Base = head
		if err := putForkEntryTx(tx, fork, nodeId, e); err != nil {
			return err
		}
		if err := propagateTx(tx, fork, nodeId, seen); err != nil {
			return err
		}
	}
	return nil
}

// forkOwnerSeesTx reports whether the owner of map other can still see map
// src, the rule syncPreviewTx uses: a private src stops reaching maps whose
// owner has no role on it any more.
func forkOwnerSeesTx(tx *bolt.Tx, src, other string) bool {
	up, err := getMapMetaTx(tx, src)
	if err != nil || up.Visibility != VisibilityPrivate {
		return true
	}
	o, err := getMapMetaTx(tx, other)
	if err != nil {
		return false
	}
	return namespaceSeesTx(tx, up, o.Namespace)
}

// namespaceSeesTx reports whether the owner of namespace has a role on up: the
// user, or for an org (never a member of a map itself) one of its admins.
func namespaceSeesTx(tx *bolt.Tx, up MapMeta, namespace string) bool {
	for _, p := range ownerPeopleTx(tx, namespace) {
		if roleOnMapTx(tx, up, p) != RoleNone {
			return true
		}
	}
	return false
}

// nodeVotesChangedTx copies a node's vote counts from mapId to every other map
// holding it, since votes belong to the node rather than the map (D1).
func nodeVotesChangedTx(tx *bolt.Tx, mapId, nodeId string) error {
	copies := nodeCopiesTx(tx, nodeId)
	if len(copies) == 0 {
		return nil
	}
	_, src, ok := readNodeTx(tx, mapId, nodeId)
	if !ok {
		return nil
	}
	votes := map[string]int32{}
	for _, l := range src.YoutubeLinks {
		votes[l.Link] = l.Votes
	}
	for _, m := range copies {
		if m == mapId {
			continue
		}
		if e, ok := forkEntryTx(tx, m, nodeId); ok && e.Upstream == mapId && !forkOwnerSeesTx(tx, mapId, m) {
			continue // a fork whose owner was removed from this private map
		}
		nodes, n, ok := readNodeTx(tx, m, nodeId)
		if !ok {
			continue
		}
		n.BattleTested, n.Fresh, n.Speed = src.BattleTested, src.Fresh, src.Speed
		for i, l := range n.YoutubeLinks {
			if v, ok := votes[l.Link]; ok {
				n.YoutubeLinks[i].Votes = v
			}
		}
		if err := writeNode(nodes, nodeId, n); err != nil {
			return err
		}
	}
	return nil
}

// nodeRemovingTx runs before nodeId is deleted from mapId. Forks keep their
// copy, marked removed upstream; a fork deleting a node leaves a marker so a
// pull request can propose the removal. It reports whether another map still
// holds the node, in which case people's votes on it must be kept.
func nodeRemovingTx(tx *bolt.Tx, mapId, nodeId string) (heldElsewhere bool, err error) {
	versions, err := nodeVersionsTx(tx, nodeId)
	if err != nil {
		return
	}
	head := headVersionTx(tx, mapId, nodeId, versions)
	for _, fork := range followersOfTx(tx, mapId) {
		e, ok := forkEntryTx(tx, fork, nodeId)
		if !ok || e.Upstream != mapId || e.Removed {
			continue
		}
		if e.Follow {
			e.Base = head
		}
		e.Follow, e.RemovedUpstream = false, true
		if err = putForkEntryTx(tx, fork, nodeId, e); err != nil {
			return
		}
	}
	if e, ok := forkEntryTx(tx, mapId, nodeId); ok {
		if e.Follow {
			e.Base = head
		}
		e.Follow, e.Removed = false, true
		if err = putForkEntryTx(tx, mapId, nodeId, e); err != nil {
			return
		}
	}
	return dropNodeCopyTx(tx, nodeId, mapId)
}

// privateSourcesTx lists the private maps that mapId holds nodes from (forked,
// picked or merged in, edited or not) which userId doesn't maintain. Making
// mapId public would publish their content, so only their maintainers may.
func privateSourcesTx(tx *bolt.Tx, mapId, userId string) []string {
	count := map[string]int{}
	var order []string
	for _, e := range forkEntriesTx(tx, mapId) {
		if e.Removed {
			continue
		}
		if _, ok := count[e.Upstream]; !ok {
			order = append(order, e.Upstream)
		}
		count[e.Upstream]++
	}
	var out []string
	for _, id := range order {
		src, err := getMapMetaTx(tx, id)
		if err != nil || src.Visibility != VisibilityPrivate || roleOnMapTx(tx, src, userId) >= RoleMaintainer {
			continue
		}
		name := src.Title
		if h := handleOfTx(tx, src.Namespace); h != "" {
			name = h + "/" + src.Slug
		}
		n := count[id]
		out = append(out, fmt.Sprintf("%s (%d node%s)", name, n, map[bool]string{true: "", false: "s"}[n == 1]))
	}
	return out
}

// pinFollowingPrivateTx stops mapId's nodes from following private maps, for
// when mapId goes public: a public map mustn't keep showing a private map's
// later edits.
func pinFollowingPrivateTx(tx *bolt.Tx, mapId string) error {
	for nodeId, e := range forkEntriesTx(tx, mapId) {
		if !e.Follow {
			continue
		}
		up, err := getMapMetaTx(tx, e.Upstream)
		if err != nil || up.Visibility != VisibilityPrivate {
			continue
		}
		versions, err := nodeVersionsTx(tx, nodeId)
		if err != nil {
			return err
		}
		e.Base = headVersionTx(tx, e.Upstream, nodeId, versions)
		e.Follow = false
		if err := putForkEntryTx(tx, mapId, nodeId, e); err != nil {
			return err
		}
	}
	return nil
}

// pinForksTx stops mapId's forks from following it, for when it goes private
// or is deleted: they keep what they have and become independent.
func pinForksTx(tx *bolt.Tx, mapId string) error {
	for _, fork := range followersOfTx(tx, mapId) {
		for nodeId, e := range forkEntriesTx(tx, fork) {
			if !e.Follow || e.Upstream != mapId {
				continue
			}
			versions, err := nodeVersionsTx(tx, nodeId)
			if err != nil {
				return err
			}
			e.Base = headVersionTx(tx, mapId, nodeId, versions)
			e.Follow = false
			if err := putForkEntryTx(tx, fork, nodeId, e); err != nil {
				return err
			}
		}
	}
	return nil
}

// forgetMapForksTx removes a deleted map from the fork indexes.
func forgetMapForksTx(tx *bolt.Tx, meta MapMeta) error {
	if err := pinForksTx(tx, meta.ID); err != nil {
		return err
	}
	if err := forgetPickersTx(tx, meta.ID); err != nil {
		return err
	}
	if root := tx.Bucket([]byte(KeyForks)); root != nil {
		if root.Bucket([]byte(meta.ID)) != nil {
			if err := root.DeleteBucket([]byte(meta.ID)); err != nil {
				return err
			}
		}
		if meta.ForkedFrom != "" && root.Bucket([]byte(meta.ForkedFrom)) != nil {
			if err := root.Bucket([]byte(meta.ForkedFrom)).Delete([]byte(meta.ID)); err != nil {
				return err
			}
		}
	}
	if root := tx.Bucket([]byte(KeyForkEntries)); root != nil && root.Bucket([]byte(meta.ID)) != nil {
		if err := root.DeleteBucket([]byte(meta.ID)); err != nil {
			return err
		}
	}
	for _, name := range []string{KeyHeads, KeyForkEdges} {
		if root := tx.Bucket([]byte(name)); root != nil && root.Bucket([]byte(meta.ID)) != nil {
			if err := root.DeleteBucket([]byte(meta.ID)); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------- reading ----------

// NodeEntry is how a fork shows one of its nodes.
type NodeEntry struct {
	Follow          bool        `json:"follow"`
	RemovedUpstream bool        `json:"removedUpstream,omitempty"`
	Upstream        *MapPointer `json:"upstream,omitempty"`
}

// MapPointer names a map for links, or says it is gone or hidden.
type MapPointer struct {
	ID     string `json:"id"`
	Title  string `json:"title,omitempty"`
	Handle string `json:"handle,omitempty"`
	Slug   string `json:"slug,omitempty"`
	Gone   bool   `json:"gone,omitempty"` // deleted, or not visible to the reader
}

func mapPointerTx(tx *bolt.Tx, mapId, userId string) *MapPointer {
	if mapId == "" {
		return nil
	}
	meta, err := getMapMetaTx(tx, mapId)
	if err != nil || !canViewMap(meta, roleOnMapTx(tx, meta, userId)) {
		return &MapPointer{ID: mapId, Gone: true}
	}
	return &MapPointer{ID: mapId, Title: meta.Title, Handle: handleOfTx(tx, meta.Namespace), Slug: meta.Slug}
}

// nodeEntriesTx lists how mapId holds each node it was forked with and still has.
func nodeEntriesTx(tx *bolt.Tx, mapId, userId string) map[string]NodeEntry {
	out := map[string]NodeEntry{}
	pointers := map[string]*MapPointer{}
	for nodeId, e := range forkEntriesTx(tx, mapId) {
		if e.Removed {
			continue
		}
		p, ok := pointers[e.Upstream]
		if !ok {
			p = mapPointerTx(tx, e.Upstream, userId)
			pointers[e.Upstream] = p
		}
		out[nodeId] = NodeEntry{Follow: e.Follow, RemovedUpstream: e.RemovedUpstream, Upstream: p}
	}
	return out
}

// forkListTx lists mapId's forks that userId can see.
func forkListTx(tx *bolt.Tx, mapId, userId string) []MapSummary {
	out := []MapSummary{}
	for _, id := range forksOfTx(tx, mapId) {
		meta, err := getMapMetaTx(tx, id)
		if err != nil {
			continue
		}
		role := roleOnMapTx(tx, meta, userId)
		if canViewMap(meta, role) {
			out = append(out, withRealRole(tx, summaryTx(tx, meta, role), meta, userId))
		}
	}
	return out
}

// videoHeldElsewhereTx reports whether a map other than mapId still shows
// link on nodeId, so people's votes on the video should be kept.
func videoHeldElsewhereTx(tx *bolt.Tx, mapId, nodeId, link string) bool {
	for _, m := range nodeCopiesTx(tx, nodeId) {
		if m == mapId {
			continue
		}
		if _, n, ok := readNodeTx(tx, m, nodeId); ok {
			for _, l := range n.YoutubeLinks {
				if areSameYouTubeVideo(l.Link, link) {
					return true
				}
			}
		}
	}
	return false
}
