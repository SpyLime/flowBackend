package main

// Phase 5 extras: syncing a fork with nodes added upstream, restoring a node
// to an earlier version, and notifications.
//
//	notifications/<user id>/<sequence, zero padded> -> Notification

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

// ---------- sync fork ----------

// Sync scopes. A fork made from part of a map syncs "branch" by default:
// only what grew off its own nodes. "all" brings in the whole map.
const (
	SyncBranch = "branch"
	SyncAll    = "all"
)

// SyncPreview says what syncing a fork would bring in from upstream.
type SyncPreview struct {
	Nodes    []string `json:"nodes"` // upstream nodes the fork doesn't have
	Edges    []string `json:"edges"` // upstream connections the fork doesn't have
	Scope    string   `json:"scope"`
	Partial  bool     `json:"partial"`  // the fork was made from part of the map
	AllNodes int      `json:"allNodes"` // what syncing the whole map would bring in
	AllEdges int      `json:"allEdges"`
	// Nodes the fork edited that upstream has changed (or deleted) since: the
	// fork chooses, node by node, to keep its version or take upstream's.
	Updates []NodeChange `json:"updates"`
}

// syncPreviewTx lists what syncing fork would bring in. Nodes and edges the
// fork deleted are left out: syncing doesn't undo its choices.
//
// With scope "branch" a fork made from part of a map gets only nodes added
// upstream since it was forked that connect to its nodes (directly or through
// other new nodes), and connections between nodes it has or gets. Nodes left
// out when forking stay out. For a fork of the whole map both scopes match.
func syncPreviewTx(tx *bolt.Tx, fork MapMeta, scope string) (SyncPreview, error) {
	if scope != SyncAll {
		scope = SyncBranch
	}
	out := SyncPreview{Nodes: []string{}, Edges: []string{}, Scope: scope, Updates: []NodeChange{}}
	if fork.ForkedFrom == "" {
		return out, errors.New("this map isn't a fork")
	}
	upTopic, upNodes, ok := readNodesBucketTx(tx, fork.ForkedFrom)
	if !ok {
		return out, nil // upstream is gone
	}
	if up, err := getMapMetaTx(tx, fork.ForkedFrom); err != nil || up.Visibility == VisibilityPrivate && roleOnMapTx(tx, up, fork.Namespace) == RoleNone {
		return out, nil // the fork's owner can no longer see upstream
	}
	forkTopic, forkNodes, ok := readNodesBucketTx(tx, fork.ID)
	if !ok {
		return out, errMapNotFound
	}
	entries := forkEntriesTx(tx, fork.ID)
	have := map[string]bool{}
	forkNodes.ForEach(func(k, _ []byte) error { have[string(k)] = true; return nil })

	// every upstream node the fork could take, oldest first (keys are creation times)
	candidates := []string{}
	isCandidate := map[string]bool{}
	upNodes.ForEach(func(k, _ []byte) error {
		id := string(k)
		if have[id] {
			return nil
		}
		if _, had := entries[id]; had {
			return nil // the fork removed it
		}
		candidates = append(candidates, id)
		isCandidate[id] = true
		if !createdAfter(id, fork.CreatedAt) {
			out.Partial = true // it was there when the fork was made, and wasn't picked
		}
		return nil
	})

	var snap *bolt.Bucket
	if root := tx.Bucket([]byte(KeyForkEdges)); root != nil {
		snap = root.Bucket([]byte(fork.ID))
	}
	forkEdges := forkTopic.Bucket([]byte(KeyEdges))
	type edge struct{ id, s, t string }
	newEdges := []edge{} // upstream connections the fork doesn't have and didn't remove
	if upEdges := upTopic.Bucket([]byte(KeyEdges)); upEdges != nil {
		upEdges.ForEach(func(k, v []byte) error {
			if forkEdges != nil && forkEdges.Get(k) != nil {
				return nil
			}
			if snap != nil && snap.Get(k) != nil {
				return nil // the fork removed it
			}
			if s, t, ok := edgeEnds(v); ok {
				newEdges = append(newEdges, edge{string(k), s, t})
			}
			return nil
		})
	}
	edgesWithin := func(will map[string]bool) []string {
		ids := []string{}
		for _, e := range newEdges {
			if will[e.s] && will[e.t] {
				ids = append(ids, e.id)
			}
		}
		return ids
	}

	all := map[string]bool{}
	for id := range have {
		all[id] = true
	}
	for _, id := range candidates {
		all[id] = true
	}
	allEdges := edgesWithin(all)
	out.AllNodes, out.AllEdges = len(candidates), len(allEdges)
	changes, err := pullChangesTx(tx, fork.ID, fork.ForkedFrom)
	if err != nil {
		return out, err
	}
	for _, c := range changes.Nodes {
		if c.Conflict == ConflictUpstreamChanged || c.Conflict == ConflictDeletedUpstream {
			out.Updates = append(out.Updates, c)
		}
	}

	if scope == SyncAll || !out.Partial {
		out.Nodes, out.Edges = candidates, allEdges
		return out, nil
	}
	// grow outward from the fork's nodes through nodes added since the fork
	will := map[string]bool{}
	for id := range have {
		will[id] = true
	}
	for grew := true; grew; {
		grew = false
		for _, e := range newEdges {
			for _, p := range [][2]string{{e.s, e.t}, {e.t, e.s}} {
				from, to := p[0], p[1]
				if will[from] && !will[to] && isCandidate[to] && createdAfter(to, fork.CreatedAt) {
					will[to] = true
					grew = true
				}
			}
		}
	}
	for _, id := range candidates {
		if will[id] {
			out.Nodes = append(out.Nodes, id)
		}
	}
	out.Edges = edgesWithin(will)
	return out, nil
}

// createdAfter says whether node id (its creation time) is later than t.
func createdAfter(id string, t time.Time) bool {
	at, err := time.Parse(time.RFC3339Nano, id)
	return err == nil && at.After(t)
}

// syncForkTx brings upstream's new nodes (as mirrored nodes) and connections
// into the fork, in the given scope.
func syncForkTx(tx *bolt.Tx, clock Clock, fork MapMeta, scope string) (SyncPreview, error) {
	p, err := syncPreviewTx(tx, fork, scope)
	if err != nil || len(p.Nodes)+len(p.Edges) == 0 {
		return p, err
	}
	upTopic, upNodes, _ := readNodesBucketTx(tx, fork.ForkedFrom)
	forkTopic, forkNodes, _ := readNodesBucketTx(tx, fork.ID)
	for _, id := range p.Nodes {
		var n openapi.NodeData
		if err := json.Unmarshal(upNodes.Get([]byte(id)), &n); err != nil {
			return p, err
		}
		n.Topic = fork.ID
		if err := writeNode(forkNodes, id, n); err != nil {
			return p, err
		}
		versions, err := nodeVersionsTx(tx, id)
		if err != nil {
			return p, err
		}
		e := ForkEntry{Upstream: fork.ForkedFrom, Follow: true, Base: headVersionTx(tx, fork.ForkedFrom, id, versions)}
		if err := putForkEntryTx(tx, fork.ID, id, e); err != nil {
			return p, err
		}
		if err := addNodeCopyTx(tx, id, fork.ForkedFrom); err != nil {
			return p, err
		}
		if err := addNodeCopyTx(tx, id, fork.ID); err != nil {
			return p, err
		}
	}
	forkEdges, err := forkTopic.CreateBucketIfNotExists([]byte(KeyEdges))
	if err != nil {
		return p, err
	}
	snapRoot, err := tx.CreateBucketIfNotExists([]byte(KeyForkEdges))
	if err != nil {
		return p, err
	}
	snap, err := snapRoot.CreateBucketIfNotExists([]byte(fork.ID))
	if err != nil {
		return p, err
	}
	upEdges := upTopic.Bucket([]byte(KeyEdges))
	for _, id := range p.Edges {
		if err := forkEdges.Put([]byte(id), upEdges.Get([]byte(id))); err != nil {
			return p, err
		}
		if err := snap.Put([]byte(id), []byte{}); err != nil {
			return p, err
		}
	}
	fork.UpdatedAt = clock.Now()
	return p, putMapMetaTx(tx, fork)
}

// ---------- restore ----------

const VersionRestored = "restored" // title and description set back to an earlier version

// restoreNodeTx sets a node's title and description back to version n of its
// history in this map, as a new version. Videos are left alone: they carry
// votes and have their own add and remove.
func restoreNodeTx(tx *bolt.Tx, clock Clock, mapId, nodeId string, n int, user openapi.User) error {
	nodes, node, ok := readNodeTx(tx, mapId, nodeId)
	if !ok {
		return errMapNotFound
	}
	all, err := nodeVersionsTx(tx, nodeId)
	if err != nil {
		return err
	}
	var target *NodeVersion
	for _, v := range lineageTx(tx, mapId, nodeId, all) {
		if v.N == n {
			v := v
			target = &v
		}
	}
	if target == nil {
		return &mapAccessError{http.StatusNotFound, "that version isn't in this node's history here"}
	}
	if target.Title == node.Title && target.Description == node.Description {
		return errors.New("the node already has that title and description")
	}
	node.Title, node.Description = target.Title, target.Description
	if err := writeNode(nodes, nodeId, node); err != nil {
		return err
	}
	if _, err := recordVersionTx(tx, clock.Now(), mapId, nodeId, node,
		openapi.UserIdentifier{Id: user.Id, Username: user.Username}, VersionRestored, fmt.Sprintf("v%d", n)); err != nil {
		return err
	}
	if err := updateUserNodeTitleTx(tx, node.Id, node.Topic, node.Title); err != nil {
		return err
	}
	return nodeContentChangedTx(tx, mapId, nodeId)
}

// ---------- notifications ----------

const KeyNotifications = "notifications"

const (
	NotePullOpened   = "pull-opened"  // to the upstream map's maintainers and owner
	NotePullComment  = "pull-comment" // to the author and earlier commenters
	NotePullReview   = "pull-review"  // to the author
	NotePullMerged   = "pull-merged"  // to the author
	NotePullClosed   = "pull-closed"  // to the author
	NoteMapForked    = "map-forked"   // to the map's owner
	NoteMemberAdded  = "member-added" // to the person given a role
	maxNotifications = 200
	readNoteKeep     = 7 * 24 * time.Hour // read notifications are deleted this long after being read
)

type Notification struct {
	Seq        int       `json:"seq"`
	Kind       string    `json:"kind"`
	Actor      string    `json:"actor"` // user id
	MapID      string    `json:"mapId"`
	Pull       int       `json:"pull,omitempty"`
	Discussion int       `json:"discussion,omitempty"`
	Merge      int       `json:"merge,omitempty"` // a node merge request
	Issue      int       `json:"issue,omitempty"` // a site issue (no map)
	Text       string    `json:"text"`            // what happened, e.g. a PR title or review kind
	CreatedAt  time.Time `json:"createdAt"`
	Read       bool       `json:"read"`
	ReadAt     *time.Time `json:"readAt,omitempty"`
}

// expired: read more than readNoteKeep ago.
func (n Notification) expired(now time.Time) bool {
	return n.Read && n.ReadAt != nil && now.Sub(*n.ReadAt) > readNoteKeep
}

// stampReadAtTx gives notifications read before ReadAt was kept a read time of
// now, so they're deleted a week from now. Run at startup; it only touches ones without one.
func stampReadAtTx(tx *bolt.Tx, now time.Time) error {
	root := tx.Bucket([]byte(KeyNotifications))
	if root == nil {
		return nil
	}
	return root.ForEachBucket(func(user []byte) error {
		b := root.Bucket(user)
		type upd struct{ k, v []byte }
		var todo []upd
		b.ForEach(func(k, v []byte) error {
			var n Notification
			if json.Unmarshal(v, &n) != nil || !n.Read || n.ReadAt != nil {
				return nil
			}
			at := now
			n.ReadAt = &at
			data, err := json.Marshal(n)
			if err == nil {
				todo = append(todo, upd{append([]byte{}, k...), data})
			}
			return nil
		})
		for _, u := range todo {
			if err := b.Put(u.k, u.v); err != nil {
				return err
			}
		}
		return nil
	})
}

// pruneReadTx deletes the user's notifications that were read over a week ago.
func pruneReadTx(b *bolt.Bucket, now time.Time) error {
	var gone [][]byte
	b.ForEach(func(k, v []byte) error {
		var n Notification
		if json.Unmarshal(v, &n) == nil && n.expired(now) {
			gone = append(gone, append([]byte{}, k...))
		}
		return nil
	})
	for _, k := range gone {
		if err := b.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// NotificationView adds what the app needs to show and link a notification.
type NotificationView struct {
	Notification
	ActorRef UserRef     `json:"actorRef"`
	Map      *MapPointer `json:"map"`
}

// notifyTx tells each of users (but not the actor) about something. It keeps
// the newest maxNotifications per person.
func notifyTx(tx *bolt.Tx, clock Clock, users []string, n Notification) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyNotifications))
	if err != nil {
		return err
	}
	n.CreatedAt = clock.Now()
	seen := map[string]bool{n.Actor: true}
	for _, u := range users {
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		b, err := root.CreateBucketIfNotExists([]byte(u))
		if err != nil {
			return err
		}
		seq, _ := b.NextSequence()
		n.Seq = int(seq)
		data, err := json.Marshal(n)
		if err != nil {
			return err
		}
		if err := b.Put([]byte(fmt.Sprintf("%012d", seq)), data); err != nil {
			return err
		}
		if err := pruneReadTx(b, n.CreatedAt); err != nil {
			return err
		}
		count := 0
		b.ForEach(func(_, _ []byte) error { count++; return nil })
		for ; count > maxNotifications; count-- {
			k, _ := b.Cursor().First()
			if k == nil || b.Delete(k) != nil {
				break
			}
		}
	}
	return nil
}

// mapMaintainersTx is the map's owner and maintainers; for an org's map, its admins.
func mapMaintainersTx(tx *bolt.Tx, meta MapMeta) []string {
	var out []string
	for id, r := range meta.Roles {
		if r >= RoleMaintainer {
			out = append(out, ownerPeopleTx(tx, id)...)
		}
	}
	return out
}

// notificationsTx returns userId's notifications, newest first, and how many
// are unread. Ones read over a week ago are left out (and deleted on the next write).
func notificationsTx(tx *bolt.Tx, now time.Time, userId string) ([]NotificationView, int) {
	out := []NotificationView{}
	unread := 0
	root := tx.Bucket([]byte(KeyNotifications))
	if root == nil || root.Bucket([]byte(userId)) == nil {
		return out, 0
	}
	c := root.Bucket([]byte(userId)).Cursor()
	for k, v := c.Last(); k != nil; k, v = c.Prev() {
		var n Notification
		if json.Unmarshal(v, &n) != nil || n.expired(now) {
			continue
		}
		if !n.Read {
			unread++
		}
		out = append(out, NotificationView{Notification: n, ActorRef: userRefTx(tx, n.Actor), Map: mapPointerTx(tx, n.MapID, userId)})
	}
	return out, unread
}

// markReadTx marks userId's notifications read: those with the given
// sequence numbers, or all of them when seqs is empty. It also deletes ones read over a week ago.
func markReadTx(tx *bolt.Tx, now time.Time, userId string, seqs []int) error {
	root := tx.Bucket([]byte(KeyNotifications))
	if root == nil || root.Bucket([]byte(userId)) == nil {
		return nil
	}
	b := root.Bucket([]byte(userId))
	want := map[int]bool{}
	for _, s := range seqs {
		want[s] = true
	}
	type upd struct {
		k []byte
		v []byte
	}
	var todo []upd
	b.ForEach(func(k, v []byte) error {
		var n Notification
		if json.Unmarshal(v, &n) != nil || n.Read || (len(want) > 0 && !want[n.Seq]) {
			return nil
		}
		n.Read = true
		at := now
		n.ReadAt = &at
		data, _ := json.Marshal(n)
		todo = append(todo, upd{append([]byte{}, k...), data})
		return nil
	})
	for _, u := range todo {
		if err := b.Put(u.k, u.v); err != nil {
			return err
		}
	}
	return pruneReadTx(b, now)
}

// ---------- stars ----------
//
// Stars rate a whole map; battle tested and fresh rate its nodes.
//
//	stars/<map id>/<user id>      -> ""
//	userstars/<user id>/<map id>  -> ""

const (
	KeyStars     = "stars"
	KeyUserStars = "userstars"
)

func starCountTx(tx *bolt.Tx, mapId string) int {
	root := tx.Bucket([]byte(KeyStars))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return 0
	}
	n := 0
	root.Bucket([]byte(mapId)).ForEach(func(_, _ []byte) error { n++; return nil })
	return n
}

func hasStarredTx(tx *bolt.Tx, mapId, userId string) bool {
	root := tx.Bucket([]byte(KeyStars))
	return userId != "" && root != nil && root.Bucket([]byte(mapId)) != nil && root.Bucket([]byte(mapId)).Get([]byte(userId)) != nil
}

func starredByTx(tx *bolt.Tx, userId string) map[string]bool {
	out := map[string]bool{}
	root := tx.Bucket([]byte(KeyUserStars))
	if root == nil || root.Bucket([]byte(userId)) == nil {
		return out
	}
	root.Bucket([]byte(userId)).ForEach(func(k, _ []byte) error { out[string(k)] = true; return nil })
	return out
}

// setStarTx stars (on) or unstars mapId for userId.
func setStarTx(tx *bolt.Tx, mapId, userId string, on bool) error {
	for _, p := range [][2]string{{KeyStars, mapId}, {KeyUserStars, userId}} {
		root, err := tx.CreateBucketIfNotExists([]byte(p[0]))
		if err != nil {
			return err
		}
		b, err := root.CreateBucketIfNotExists([]byte(p[1]))
		if err != nil {
			return err
		}
		other := userId
		if p[0] == KeyUserStars {
			other = mapId
		}
		if on {
			err = b.Put([]byte(other), []byte{})
		} else {
			err = b.Delete([]byte(other))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// forgetStarsTx removes a deleted map's stars.
func forgetStarsTx(tx *bolt.Tx, mapId string) error {
	root := tx.Bucket([]byte(KeyStars))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return nil
	}
	var users []string
	root.Bucket([]byte(mapId)).ForEach(func(k, _ []byte) error { users = append(users, string(k)); return nil })
	for _, u := range users {
		if us := tx.Bucket([]byte(KeyUserStars)); us != nil && us.Bucket([]byte(u)) != nil {
			if err := us.Bucket([]byte(u)).Delete([]byte(mapId)); err != nil {
				return err
			}
		}
	}
	return root.DeleteBucket([]byte(mapId))
}
