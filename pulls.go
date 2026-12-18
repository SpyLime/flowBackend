package main

// Pull requests: a fork proposes its changes back to the map it was forked
// from. What's in a PR isn't stored; it is worked out from the fork each time,
// so the PR follows the fork as its author keeps editing.
//
//	pulls/<upstream map id>/<number, zero padded> -> PullRequest

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

const KeyPulls = "pulls"

const (
	PullOpen   = "open"
	PullMerged = "merged"
	PullClosed = "closed"

	ReviewApprove = "approve"
	ReviewChanges = "changes" // changes requested
	ReviewComment = "comment"

	ChangeEdited  = "edited"
	ChangeAdded   = "added"
	ChangeRemoved = "removed"

	ConflictUpstreamChanged = "upstream-changed" // upstream edited the node too
	ConflictDeletedUpstream = "deleted-upstream" // upstream deleted the node
	ConflictMissingNode     = "missing-node"     // an edge points at a node upstream doesn't have
)

type PullComment struct {
	Author    string    `json:"author"` // user id
	Body      string    `json:"body"`
	Review    string    `json:"review,omitempty"` // approve, changes or comment for reviews
	NodeID    string    `json:"nodeId,omitempty"`    // a review comment on one node of the change
	NodeTitle string    `json:"nodeTitle,omitempty"` // that node's title when the comment was made
	CreatedAt time.Time `json:"createdAt"`
}

type PullRequest struct {
	Number               int           `json:"number"`
	From                 string        `json:"from"` // fork map id
	To                   string        `json:"to"`   // upstream map id
	Author               string        `json:"author"`
	Title                string        `json:"title"`
	Body                 string        `json:"body,omitempty"`
	Status               string        `json:"status"`
	AllowMaintainerEdits bool          `json:"allowMaintainerEdits"`
	// Picked: From isn't a fork of To but picked nodes from it; the PR
	// proposes only those nodes' edits, nothing else of From.
	Picked bool `json:"picked,omitempty"`
	Comments             []PullComment `json:"comments"` // reviews and comments, oldest first
	CreatedAt            time.Time     `json:"createdAt"`
	UpdatedAt            time.Time     `json:"updatedAt"`
	ClosedBy             string        `json:"closedBy,omitempty"` // merged or closed by
	ClosedAt             *time.Time    `json:"closedAt,omitempty"`
}

// NodeContent is what a change shows of a node on one side.
type NodeContent struct {
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Links       []string `json:"links,omitempty"`
	Version     int      `json:"version,omitempty"`
}

type NodeChange struct {
	Kind     string       `json:"kind"` // edited, added, removed
	NodeID   string       `json:"nodeId"`
	Before   *NodeContent `json:"before,omitempty"` // upstream now
	After    *NodeContent `json:"after,omitempty"`  // the fork now
	Base     *NodeContent `json:"base,omitempty"`   // what the fork started from, for conflicts
	Conflict string       `json:"conflict,omitempty"`
}

type EdgeChange struct {
	Kind        string `json:"kind"` // added, removed
	ID          string `json:"id"`
	Source      string `json:"source"`
	Target      string `json:"target"`
	SourceTitle string `json:"sourceTitle,omitempty"`
	TargetTitle string `json:"targetTitle,omitempty"`
	Conflict    string `json:"conflict,omitempty"`
}

type PullChanges struct {
	Nodes     []NodeChange `json:"nodes"`
	Edges     []EdgeChange `json:"edges"`
	Conflicts int          `json:"conflicts"`
}

// PullView is a PR as the API returns it.
type PullView struct {
	PullRequest
	AuthorRef  UserRef            `json:"authorRef"`
	FromMap    *MapPointer        `json:"fromMap"`
	ToMap      *MapPointer        `json:"toMap"`
	Changes    *PullChanges       `json:"changes,omitempty"` // only for open PRs
	People     map[string]UserRef `json:"people"`            // commenters by id
	CanMerge   bool               `json:"canMerge"`
	CanClose   bool               `json:"canClose"`
	CanResolve bool               `json:"canResolve"`
}

// ---------- storage ----------

func pullKey(n int) []byte { return []byte(fmt.Sprintf("%06d", n)) }

func getPullTx(tx *bolt.Tx, mapId string, n int) (PullRequest, error) {
	var pr PullRequest
	root := tx.Bucket([]byte(KeyPulls))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return pr, errMapNotFound
	}
	v := root.Bucket([]byte(mapId)).Get(pullKey(n))
	if v == nil {
		return pr, &mapAccessError{http.StatusNotFound, "no such pull request"}
	}
	return pr, json.Unmarshal(v, &pr)
}

func putPullTx(tx *bolt.Tx, pr PullRequest) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyPulls))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(pr.To))
	if err != nil {
		return err
	}
	data, err := json.Marshal(pr)
	if err != nil {
		return err
	}
	return b.Put(pullKey(pr.Number), data)
}

func listPullsTx(tx *bolt.Tx, mapId string) []PullRequest {
	out := []PullRequest{}
	root := tx.Bucket([]byte(KeyPulls))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	root.Bucket([]byte(mapId)).ForEach(func(_, v []byte) error {
		var pr PullRequest
		if json.Unmarshal(v, &pr) == nil {
			out = append(out, pr)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Number > out[j].Number })
	return out
}

// openPullFromTx is the open PR from fork, if any.
func openPullFromTx(tx *bolt.Tx, upstream, fork string) (PullRequest, bool) {
	for _, pr := range listPullsTx(tx, upstream) {
		if pr.From == fork && pr.Status == PullOpen {
			return pr, true
		}
	}
	return PullRequest{}, false
}

// ---------- opening ----------

type OpenPullRequest struct {
	From                 string `json:"from"` // fork map id
	Title                string `json:"title"`
	Body                 string `json:"body"`
	AllowMaintainerEdits *bool  `json:"allowMaintainerEdits"` // default true
}

// openPullTx opens a PR from req.From to its upstream. The caller must be an
// editor of the fork and able to see upstream.
func openPullTx(tx *bolt.Tx, clock Clock, to MapMeta, req OpenPullRequest, userId string) (PullRequest, error) {
	fork, role, err := checkMapAccessTx(tx, req.From, userId, RoleEditor)
	if err != nil {
		return PullRequest{}, err
	}
	_ = role
	picked := false
	if fork.ForkedFrom != to.ID {
		if !hasPicksFromTx(tx, fork.ID, to.ID) {
			return PullRequest{}, errors.New("a pull request goes to the map the fork was made from, or one you picked nodes from")
		}
		picked = true
	}
	if strings.TrimSpace(req.Title) == "" {
		return PullRequest{}, errors.New("a pull request needs a title")
	}
	if pr, ok := openPullFromTx(tx, to.ID, fork.ID); ok {
		return PullRequest{}, fmt.Errorf("this fork already has an open pull request (#%d)", pr.Number)
	}
	changes, err := changesTx(tx, fork.ID, to.ID, picked)
	if err != nil {
		return PullRequest{}, err
	}
	if len(changes.Nodes) == 0 && len(changes.Edges) == 0 {
		if picked {
			return PullRequest{}, errors.New("you haven't edited any of the nodes you picked from this map")
		}
		return PullRequest{}, errors.New("this fork has no changes to propose yet")
	}
	n := 1
	if all := listPullsTx(tx, to.ID); len(all) > 0 {
		n = all[0].Number + 1
	}
	allow := true
	if req.AllowMaintainerEdits != nil {
		allow = *req.AllowMaintainerEdits
	}
	now := clock.Now()
	pr := PullRequest{
		Number: n, From: fork.ID, To: to.ID, Author: userId,
		Title: strings.TrimSpace(req.Title), Body: strings.TrimSpace(req.Body),
		Status: PullOpen, AllowMaintainerEdits: allow, Picked: picked, Comments: []PullComment{},
		CreatedAt: now, UpdatedAt: now,
	}
	return pr, putPullTx(tx, pr)
}

// ---------- what's in a PR ----------

// hasPicksFromTx says whether mapId holds nodes picked from source.
func hasPicksFromTx(tx *bolt.Tx, mapId, source string) bool {
	for _, e := range forkEntriesTx(tx, mapId) {
		if e.Upstream == source && !e.Removed {
			return true
		}
	}
	return false
}

// changesTx is what a pull request from fork to upstream proposes. A picked
// PR proposes only edits to nodes picked from upstream: no new nodes, no
// removals, no connections, so nothing else of the picking map leaks in.
func changesTx(tx *bolt.Tx, from, to string, picked bool) (PullChanges, error) {
	c, err := pullChangesTx(tx, from, to)
	if err != nil || !picked {
		return c, err
	}
	entries := forkEntriesTx(tx, from)
	out := PullChanges{Nodes: []NodeChange{}, Edges: []EdgeChange{}}
	for _, n := range c.Nodes {
		e, ok := entries[n.NodeID]
		if n.Kind != ChangeEdited || !ok || e.Upstream != to || n.Conflict == ConflictDeletedUpstream {
			continue
		}
		out.Nodes = append(out.Nodes, n)
		if n.Conflict != "" {
			out.Conflicts++
		}
	}
	return out, nil
}

func contentOf(n openapi.NodeData, version int) *NodeContent {
	return &NodeContent{Title: n.Title, Description: n.Description, Links: linksOf(n), Version: version}
}

func versionContent(versions []NodeVersion, n int) *NodeContent {
	if n <= 0 || n > len(versions) {
		return nil
	}
	v := versions[n-1]
	return &NodeContent{Title: v.Title, Description: v.Description, Links: v.Links, Version: v.N}
}

func edgeEnds(v []byte) (string, string, bool) {
	var e openapi.Edge
	if json.Unmarshal(v, &e) != nil {
		return "", "", false
	}
	return e.Source.Format(time.RFC3339Nano), e.Target.Format(time.RFC3339Nano), true
}

// pullChangesTx works out what fork would change in upstream.
func pullChangesTx(tx *bolt.Tx, fork, upstream string) (PullChanges, error) {
	out := PullChanges{Nodes: []NodeChange{}, Edges: []EdgeChange{}}
	forkTopic, forkNodes, ok := readNodesBucketTx(tx, fork)
	if !ok {
		return out, errMapNotFound
	}
	upTopic, upNodes, ok := readNodesBucketTx(tx, upstream)
	if !ok {
		return out, errMapNotFound
	}
	entries := forkEntriesTx(tx, fork)

	// nodes in the fork: edited or new
	err := forkNodes.ForEach(func(k, v []byte) error {
		id := string(k)
		var node openapi.NodeData
		if json.Unmarshal(v, &node) != nil {
			return nil
		}
		versions, err := nodeVersionsTx(tx, id)
		if err != nil {
			return err
		}
		e, forked := entries[id]
		if !forked || e.Upstream != upstream {
			out.Nodes = append(out.Nodes, NodeChange{Kind: ChangeAdded, NodeID: id, After: contentOf(node, headVersionTx(tx, fork, id, versions))})
			return nil
		}
		if e.Follow {
			return nil
		}
		mine := ownHeadTx(tx, fork, id, versions)
		if mine == 0 || mine == e.Base {
			return nil // pinned, but never edited here
		}
		c := NodeChange{Kind: ChangeEdited, NodeID: id, After: contentOf(node, mine), Base: versionContent(versions, e.Base)}
		upV := upNodes.Get(k)
		if upV == nil || e.RemovedUpstream {
			c.Conflict = ConflictDeletedUpstream
		} else {
			var up openapi.NodeData
			json.Unmarshal(upV, &up)
			theirs := headVersionTx(tx, upstream, id, versions)
			if theirs == mine {
				return nil // already the same
			}
			c.Before = contentOf(up, theirs)
			if theirs != e.Base {
				c.Conflict = ConflictUpstreamChanged
			}
		}
		out.Nodes = append(out.Nodes, c)
		return nil
	})
	if err != nil {
		return out, err
	}

	// nodes the fork deleted that upstream still has
	for id, e := range entries {
		if !e.Removed || e.Upstream != upstream {
			continue
		}
		if v := upNodes.Get([]byte(id)); v != nil {
			var up openapi.NodeData
			json.Unmarshal(v, &up)
			versions, _ := nodeVersionsTx(tx, id)
			out.Nodes = append(out.Nodes, NodeChange{Kind: ChangeRemoved, NodeID: id, Before: contentOf(up, headVersionTx(tx, upstream, id, versions))})
		}
	}

	// after the merge, upstream holds its own nodes plus the new ones, minus removed
	willHave := map[string]bool{}
	upNodes.ForEach(func(k, _ []byte) error { willHave[string(k)] = true; return nil })
	for _, c := range out.Nodes {
		switch c.Kind {
		case ChangeEdited:
			if c.Conflict == ConflictDeletedUpstream {
				willHave[c.NodeID] = true // its edges settle with the node's own conflict
			}
		case ChangeAdded:
			willHave[c.NodeID] = true
		case ChangeRemoved:
			delete(willHave, c.NodeID)
		}
	}

	forkEdges := forkTopic.Bucket([]byte(KeyEdges))
	upEdges := upTopic.Bucket([]byte(KeyEdges))
	var snap *bolt.Bucket
	if root := tx.Bucket([]byte(KeyForkEdges)); root != nil {
		snap = root.Bucket([]byte(fork))
	}
	if forkEdges != nil {
		forkEdges.ForEach(func(k, v []byte) error {
			if upEdges != nil && upEdges.Get(k) != nil {
				return nil
			}
			s, t, ok := edgeEnds(v)
			if !ok {
				return nil
			}
			if snap != nil && snap.Get(k) != nil && upNodes.Get([]byte(s)) != nil && upNodes.Get([]byte(t)) != nil {
				return nil // forked with it, and upstream removed it since
			}
			c := EdgeChange{Kind: ChangeAdded, ID: string(k), Source: s, Target: t}
			if !willHave[s] || !willHave[t] {
				c.Conflict = ConflictMissingNode
			}
			out.Edges = append(out.Edges, c)
			return nil
		})
	}
	if snap != nil && upEdges != nil {
		snap.ForEach(func(k, _ []byte) error {
			if forkEdges != nil && forkEdges.Get(k) != nil {
				return nil
			}
			v := upEdges.Get(k)
			if v == nil {
				return nil
			}
			s, t, ok := edgeEnds(v)
			if !ok || !willHave[s] || !willHave[t] {
				return nil // goes anyway with a removed node
			}
			out.Edges = append(out.Edges, EdgeChange{Kind: ChangeRemoved, ID: string(k), Source: s, Target: t})
			return nil
		})
	}

	sort.Slice(out.Nodes, func(i, j int) bool {
		if out.Nodes[i].Kind != out.Nodes[j].Kind {
			return out.Nodes[i].Kind < out.Nodes[j].Kind
		}
		return out.Nodes[i].NodeID < out.Nodes[j].NodeID
	})
	title := func(id string) string {
		for _, b := range []*bolt.Bucket{forkNodes, upNodes} {
			if v := b.Get([]byte(id)); v != nil {
				var n openapi.NodeData
				if json.Unmarshal(v, &n) == nil {
					return n.Title
				}
			}
		}
		return ""
	}
	for i := range out.Edges {
		out.Edges[i].SourceTitle, out.Edges[i].TargetTitle = title(out.Edges[i].Source), title(out.Edges[i].Target)
	}
	sort.Slice(out.Edges, func(i, j int) bool { return out.Edges[i].ID < out.Edges[j].ID })
	for _, c := range out.Nodes {
		if c.Conflict != "" {
			out.Conflicts++
		}
	}
	for _, c := range out.Edges {
		if c.Conflict != "" {
			out.Conflicts++
		}
	}
	return out, nil
}

// ---------- permissions ----------

func pullRolesTx(tx *bolt.Tx, pr PullRequest, userId string) (upRole, forkRole int) {
	if up, err := getMapMetaTx(tx, pr.To); err == nil {
		upRole = roleOnMapTx(tx, up, userId)
	}
	if fk, err := getMapMetaTx(tx, pr.From); err == nil {
		forkRole = roleOnMapTx(tx, fk, userId)
	}
	return
}

func canMergePull(upRole int) bool { return upRole >= RoleMaintainer }

func canClosePull(pr PullRequest, userId string, upRole, forkRole int) bool {
	return userId != "" && (pr.Author == userId || forkRole >= RoleEditor || upRole >= RoleMaintainer)
}

// canResolvePull: the fork's editors (the author is usually one, but must still
// be one), and upstream maintainers when the author allows maintainer edits.
func canResolvePull(pr PullRequest, userId string, upRole, forkRole int) bool {
	if userId == "" {
		return false
	}
	return forkRole >= RoleEditor || (pr.AllowMaintainerEdits && upRole >= RoleMaintainer)
}

func pullViewTx(tx *bolt.Tx, pr PullRequest, userId string) (PullView, error) {
	upRole, forkRole := pullRolesTx(tx, pr, userId)
	v := PullView{
		PullRequest: pr,
		AuthorRef:   userRefTx(tx, pr.Author),
		FromMap:     mapPointerTx(tx, pr.From, userId),
		ToMap:       mapPointerTx(tx, pr.To, userId),
		People:      map[string]UserRef{},
	}
	for _, c := range pr.Comments {
		if _, ok := v.People[c.Author]; !ok {
			v.People[c.Author] = userRefTx(tx, c.Author)
		}
	}
	if pr.ClosedBy != "" {
		v.People[pr.ClosedBy] = userRefTx(tx, pr.ClosedBy)
	}
	if pr.Status == PullOpen {
		changes, err := changesTx(tx, pr.From, pr.To, pr.Picked)
		if err != nil && err != errMapNotFound {
			return v, err
		}
		if err == nil {
			v.Changes = &changes
		}
		v.CanMerge = canMergePull(upRole) && err == nil
		v.CanClose = canClosePull(pr, userId, upRole, forkRole)
		v.CanResolve = canResolvePull(pr, userId, upRole, forkRole)
	}
	return v, nil
}

// ---------- reviews, closing ----------

func commentPullTx(tx *bolt.Tx, clock Clock, pr PullRequest, userId, body, review string) (PullRequest, error) {
	return commentPullOnTx(tx, clock, pr, userId, body, review, "")
}

// commentPullOnTx adds a comment or review; with nodeId, a comment on that
// node (in the fork or the map it would merge into).
func commentPullOnTx(tx *bolt.Tx, clock Clock, pr PullRequest, userId, body, review, nodeId string) (PullRequest, error) {
	body = strings.TrimSpace(body)
	nodeTitle := ""
	if nodeId != "" {
		if review != "" && review != ReviewComment {
			return pr, errors.New("approve or request changes on the whole pull request, not one node")
		}
		if body == "" {
			return pr, errors.New("write something first")
		}
		_, n, ok := readNodeTx(tx, pr.From, nodeId)
		if !ok {
			_, n, ok = readNodeTx(tx, pr.To, nodeId)
		}
		if !ok {
			return pr, errors.New("that node isn't in this pull request's maps")
		}
		nodeTitle = n.Title
	}
	switch review {
	case "", ReviewComment:
		review = ""
		if body == "" {
			return pr, errors.New("write something first")
		}
	case ReviewApprove, ReviewChanges:
	default:
		return pr, errors.New("a review approves, requests changes or comments")
	}
	if pr.Status != PullOpen && review != "" {
		return pr, errors.New("this pull request is no longer open")
	}
	if review != "" && review != ReviewComment && pr.Author == userId {
		return pr, errors.New("you can't review your own pull request")
	}
	now := clock.Now()
	pr.Comments = append(pr.Comments, PullComment{Author: userId, Body: body, Review: review, NodeID: nodeId, NodeTitle: nodeTitle, CreatedAt: now})
	pr.UpdatedAt = now
	return pr, putPullTx(tx, pr)
}

func closePullTx(tx *bolt.Tx, clock Clock, pr PullRequest, userId string) (PullRequest, error) {
	if pr.Status != PullOpen {
		return pr, errors.New("this pull request is no longer open")
	}
	now := clock.Now()
	pr.Status, pr.ClosedBy, pr.ClosedAt, pr.UpdatedAt = PullClosed, userId, &now, now
	return pr, putPullTx(tx, pr)
}

// ---------- resolving conflicts ----------

type ResolveRequest struct {
	NodeID      string `json:"nodeId"`
	Choice      string `json:"choice"` // mine, theirs, edit
	Title       string `json:"title"`  // for edit
	Description string `json:"description"`
}

// resolvePullTx settles one conflict, changing the fork. "mine" keeps the
// fork's content and "edit" saves new content, either way as a version built on
// upstream's current one, like updating a branch. "theirs" takes upstream's
// version and the node follows upstream again. For a node upstream deleted,
// "mine" keeps it as a new node and "theirs" drops it from the fork.
func resolvePullTx(tx *bolt.Tx, clock Clock, pr PullRequest, user openapi.User, req ResolveRequest) error {
	if pr.Status != PullOpen {
		return errors.New("this pull request is no longer open")
	}
	return resolveForkNodeTx(tx, clock, pr.From, pr.To, user, req)
}

// resolveForkNodeTx settles a node where fork and upstream have gone
// separate ways, changing only the fork: for a node upstream edited too,
// "mine" keeps the fork's version (now based on upstream's latest),
// "theirs" takes upstream's and mirrors it again, "edit" writes a new
// version; for a node upstream deleted, "mine" keeps it as the fork's own
// and "theirs" drops it. Pull requests and sync share it.
func resolveForkNodeTx(tx *bolt.Tx, clock Clock, fork, upstream string, user openapi.User, req ResolveRequest) error {
	changes, err := pullChangesTx(tx, fork, upstream)
	if err != nil {
		return err
	}
	var c *NodeChange
	for i := range changes.Nodes {
		if changes.Nodes[i].NodeID == req.NodeID && changes.Nodes[i].Conflict != "" {
			c = &changes.Nodes[i]
		}
	}
	if c == nil {
		return &mapAccessError{http.StatusNotFound, "no conflict on that node"}
	}
	forkNodes, node, ok := readNodeTx(tx, fork, req.NodeID)
	if !ok {
		return errMapNotFound
	}
	e, _ := forkEntryTx(tx, fork, req.NodeID)
	author := openapi.UserIdentifier{Id: user.Id, Username: user.Username}

	if c.Conflict == ConflictDeletedUpstream {
		switch req.Choice {
		case "mine": // keep it: it becomes a node only the fork has, proposed as new
			if err := tx.Bucket([]byte(KeyForkEntries)).Bucket([]byte(fork)).Delete([]byte(req.NodeID)); err != nil {
				return err
			}
			return nil
		case "theirs":
			heldElsewhere, err := dropNodeCopyTx(tx, req.NodeID, fork)
			if err != nil {
				return err
			}
			_ = heldElsewhere
			if err := tx.Bucket([]byte(KeyForkEntries)).Bucket([]byte(fork)).Delete([]byte(req.NodeID)); err != nil {
				return err
			}
			return deleteNodeAndEdgesTx(tx, fork, req.NodeID)
		default:
			return errors.New("choose mine or theirs for a node deleted upstream")
		}
	}

	versions, err := nodeVersionsTx(tx, req.NodeID)
	if err != nil {
		return err
	}
	theirs := headVersionTx(tx, upstream, req.NodeID, versions)
	_, up, ok := readNodeTx(tx, upstream, req.NodeID)
	if !ok {
		return errMapNotFound
	}
	switch req.Choice {
	case "theirs":
		node.Title, node.Description, node.YoutubeLinks = up.Title, up.Description, up.YoutubeLinks
		if err := writeNode(forkNodes, req.NodeID, node); err != nil {
			return err
		}
		if err := dropHeadTx(tx, fork, req.NodeID); err != nil {
			return err
		}
		e.Follow, e.Base = true, theirs
		if err := putForkEntryTx(tx, fork, req.NodeID, e); err != nil {
			return err
		}
		if err := addPickerTx(tx, upstream, fork); err != nil {
			return err
		}
	case "mine", "edit":
		if req.Choice == "edit" {
			if strings.TrimSpace(req.Title) == "" {
				return errors.New("a node needs a title")
			}
			node.Title, node.Description = strings.TrimSpace(req.Title), strings.TrimSpace(req.Description)
			if err := writeNode(forkNodes, req.NodeID, node); err != nil {
				return err
			}
		}
		if _, err := recordVersionOnTx(tx, clock.Now(), fork, req.NodeID, node, author, VersionResolved, "", theirs); err != nil {
			return err
		}
		e.Base = theirs
		if err := putForkEntryTx(tx, fork, req.NodeID, e); err != nil {
			return err
		}
	default:
		return errors.New("choose mine, theirs or edit")
	}
	return propagateTx(tx, fork, req.NodeID, map[string]bool{})
}

// deleteNodeAndEdgesTx removes a node and its edges from a map without
// touching anyone's votes or records (the node lives on elsewhere).
func deleteNodeAndEdgesTx(tx *bolt.Tx, mapId, nodeId string) error {
	topic, nodes, ok := readNodesBucketTx(tx, mapId)
	if !ok {
		return errMapNotFound
	}
	if err := nodes.Delete([]byte(nodeId)); err != nil {
		return err
	}
	edges := topic.Bucket([]byte(KeyEdges))
	if edges == nil {
		return nil
	}
	var drop [][]byte
	edges.ForEach(func(k, v []byte) error {
		if s, t, ok := edgeEnds(v); ok && (s == nodeId || t == nodeId) {
			drop = append(drop, append([]byte{}, k...))
		}
		return nil
	})
	for _, k := range drop {
		if err := edges.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// ---------- merging ----------

// mergePullTx applies every change in the PR to upstream, or nothing if there
// are conflicts. Nodes the fork changed point upstream at the fork's versions
// (nothing is copied but the node record), and the fork follows them again.
func mergePullTx(tx *bolt.Tx, clock Clock, pr PullRequest, userId string) (PullRequest, error) {
	if pr.Status != PullOpen {
		return pr, errors.New("this pull request is no longer open")
	}
	changes, err := changesTx(tx, pr.From, pr.To, pr.Picked)
	if err != nil {
		return pr, err
	}
	if pr.Picked {
		// the merged nodes mirror the source again
		if err := addPickerTx(tx, pr.To, pr.From); err != nil {
			return pr, err
		}
	}
	if changes.Conflicts > 0 {
		return pr, &mapAccessError{http.StatusConflict, "resolve the conflicts before merging"}
	}
	if len(changes.Nodes) == 0 && len(changes.Edges) == 0 {
		return pr, errors.New("nothing to merge: upstream already has these changes")
	}
	upTopic, upNodes, ok := readNodesBucketTx(tx, pr.To)
	if !ok {
		return pr, errMapNotFound
	}
	_, forkNodes, ok := readNodesBucketTx(tx, pr.From)
	if !ok {
		return pr, errMapNotFound
	}

	for _, c := range changes.Nodes {
		switch c.Kind {
		case ChangeEdited, ChangeAdded:
			var node openapi.NodeData
			if err := json.Unmarshal(forkNodes.Get([]byte(c.NodeID)), &node); err != nil {
				return pr, err
			}
			versions, err := nodeVersionsTx(tx, c.NodeID)
			if err != nil {
				return pr, err
			}
			head := headVersionTx(tx, pr.From, c.NodeID, versions)
			if c.Kind == ChangeEdited {
				var up openapi.NodeData
				json.Unmarshal(upNodes.Get([]byte(c.NodeID)), &up)
				up.Title, up.Description, up.YoutubeLinks, up.EditedBy = node.Title, node.Description, node.YoutubeLinks, node.EditedBy
				node = up
			} else {
				node.Topic = pr.To
			}
			// pr.To stops following its own upstream for this node, like a
			// normal edit (nodeContentChangedTx); Base is computed before the
			// new head is written
			if e, ok := forkEntryTx(tx, pr.To, c.NodeID); ok && e.Follow {
				e.Follow = false
				e.Base = headVersionTx(tx, e.Upstream, c.NodeID, versions)
				if err := putForkEntryTx(tx, pr.To, c.NodeID, e); err != nil {
					return pr, err
				}
			}
			if err := writeNode(upNodes, c.NodeID, node); err != nil {
				return pr, err
			}
			if head > 0 {
				if err := setHeadTx(tx, pr.To, c.NodeID, head); err != nil {
					return pr, err
				}
			}
			if err := dropHeadTx(tx, pr.From, c.NodeID); err != nil {
				return pr, err
			}
			if err := putForkEntryTx(tx, pr.From, c.NodeID, ForkEntry{Upstream: pr.To, Follow: true, Base: head}); err != nil {
				return pr, err
			}
			if err := addNodeCopyTx(tx, c.NodeID, pr.To); err != nil {
				return pr, err
			}
			if err := addNodeCopyTx(tx, c.NodeID, pr.From); err != nil {
				return pr, err
			}
		case ChangeRemoved:
			if err := deleteNodeTx(tx, c.NodeID, pr.To); err != nil {
				return pr, err
			}
			if root := tx.Bucket([]byte(KeyForkEntries)); root != nil && root.Bucket([]byte(pr.From)) != nil {
				if err := root.Bucket([]byte(pr.From)).Delete([]byte(c.NodeID)); err != nil {
					return pr, err
				}
			}
		}
	}

	upEdges, err := upTopic.CreateBucketIfNotExists([]byte(KeyEdges))
	if err != nil {
		return pr, err
	}
	forkTopic, _, _ := readNodesBucketTx(tx, pr.From)
	forkEdges := forkTopic.Bucket([]byte(KeyEdges))
	for _, c := range changes.Edges {
		switch c.Kind {
		case ChangeAdded:
			if err := upEdges.Put([]byte(c.ID), forkEdges.Get([]byte(c.ID))); err != nil {
				return pr, err
			}
		case ChangeRemoved:
			if err := upEdges.Delete([]byte(c.ID)); err != nil {
				return pr, err
			}
		}
	}
	// the fork now matches upstream's edges as of this merge. The snapshot is
	// the baseline against the fork's ForkedFrom, so only rebuild it when
	// merging into that map (never for picked PRs).
	if fk, err := getMapMetaTx(tx, pr.From); err == nil && !pr.Picked && fk.ForkedFrom == pr.To {
		snapRoot, err := tx.CreateBucketIfNotExists([]byte(KeyForkEdges))
		if err != nil {
			return pr, err
		}
		if snapRoot.Bucket([]byte(pr.From)) != nil {
			if err := snapRoot.DeleteBucket([]byte(pr.From)); err != nil {
				return pr, err
			}
		}
		snap, err := snapRoot.CreateBucket([]byte(pr.From))
		if err != nil {
			return pr, err
		}
		if forkEdges != nil {
			if err := forkEdges.ForEach(func(k, _ []byte) error {
				if upEdges.Get(k) != nil {
					return snap.Put(k, []byte{})
				}
				return nil
			}); err != nil {
				return pr, err
			}
		}
	}

	// other forks following upstream pick up the merged content
	for _, c := range changes.Nodes {
		if c.Kind == ChangeEdited {
			if err := propagateTx(tx, pr.To, c.NodeID, map[string]bool{}); err != nil {
				return pr, err
			}
		}
	}

	now := clock.Now()
	pr.Status, pr.ClosedBy, pr.ClosedAt, pr.UpdatedAt = PullMerged, userId, &now, now
	if err := putPullTx(tx, pr); err != nil {
		return pr, err
	}
	if meta, err := getMapMetaTx(tx, pr.To); err == nil {
		meta.UpdatedAt = now
		putMapMetaTx(tx, meta)
	}
	return pr, nil
}
