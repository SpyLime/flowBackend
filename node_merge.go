package main

// Merging duplicate nodes. Two people who each made an "Armbar" end up with
// nodes that share nothing. A merge replaces one (the loser, on its map) with
// the other (the survivor): the survivor is picked into the loser's map and
// kept in sync, the loser's connections, progress marks and discussions move
// to it, and maps mirroring the loser get the survivor too. Both nodes'
// histories record the merge, so they read as related from then on.
//
// Anyone who can see both maps can propose a merge; it is a request on the
// loser's map, which its maintainers accept or decline. Maintainers of that
// map can merge straight away.
//
//	nodemergereqs/<loser map id>/<n> -> NodeMerge     requests
//	nodemerges/<node id>/<at>|<map>  -> MergeRecord   what happened, under both nodes

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

const (
	KeyMergeRequests = "nodemergereqs"
	KeyMergeRecords  = "nodemerges"

	MergeOpen   = "open"
	MergeMerged = "merged"
	MergeClosed = "closed"

	NoteMergeProposed = "merge-proposed" // to the loser map's maintainers
	NoteMergeAccepted = "merge-accepted" // to the author
	NoteMergeClosed   = "merge-closed"   // to the author
)

// NodeMerge is a request to replace NodeID on MapID with SurvivorID from From.
type NodeMerge struct {
	Number        int       `json:"number"`
	MapID         string    `json:"mapId"`  // the map whose node is replaced
	NodeID        string    `json:"nodeId"` // the node replaced
	NodeTitle     string    `json:"nodeTitle"`
	From          string    `json:"from"` // the survivor's map
	SurvivorID    string    `json:"survivorId"`
	SurvivorTitle string    `json:"survivorTitle"`
	Append        bool      `json:"append"` // add the loser's description and videos to the survivor here
	Author        string    `json:"author"`
	Body          string    `json:"body,omitempty"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
	ClosedBy      string    `json:"closedBy,omitempty"`
}

// NodeSide is one node of a merge as it is now, for comparing.
type NodeSide struct {
	Title        string             `json:"title"`
	Description  string             `json:"description,omitempty"`
	Videos       []openapi.LinkData `json:"videos"`
	BattleTested int32              `json:"battleTested"`
	Fresh        int32              `json:"fresh"`
	Speed        int32              `json:"speed"`
	Connections  int                `json:"connections"` // edges on its map
	Gone         bool               `json:"gone,omitempty"`
}

type NodeMergeView struct {
	NodeMerge
	AuthorRef UserRef     `json:"authorRef"`
	Map       *MapPointer `json:"map"`
	FromMap   *MapPointer `json:"fromMap"`
	Loser     NodeSide    `json:"loser"`
	Survivor  NodeSide    `json:"survivor"`
	CanAccept bool        `json:"canAccept"`
	CanClose  bool        `json:"canClose"`
}

// MergeRecord is a merge that happened, kept under both nodes' ids.
type MergeRecord struct {
	At            time.Time `json:"at"`
	By            string    `json:"by"`
	MapID         string    `json:"mapId"` // where the loser was replaced
	LoserID       string    `json:"loserId"`
	LoserTitle    string    `json:"loserTitle"`
	From          string    `json:"from"`
	SurvivorID    string    `json:"survivorId"`
	SurvivorTitle string    `json:"survivorTitle"`
	Mirrored      bool      `json:"mirrored,omitempty"` // followed its upstream's merge
}

type MergeRecordView struct {
	MergeRecord
	ByRef   UserRef     `json:"byRef"`
	Map     *MapPointer `json:"map"`
	FromMap *MapPointer `json:"fromMap"`
}

// ---------- storage ----------

func mergeKey(n int) []byte { return []byte(fmt.Sprintf("%06d", n)) }

func getMergeTx(tx *bolt.Tx, mapId string, n int) (NodeMerge, error) {
	var m NodeMerge
	root := tx.Bucket([]byte(KeyMergeRequests))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return m, &mapAccessError{http.StatusNotFound, "no such merge request"}
	}
	v := root.Bucket([]byte(mapId)).Get(mergeKey(n))
	if v == nil {
		return m, &mapAccessError{http.StatusNotFound, "no such merge request"}
	}
	return m, json.Unmarshal(v, &m)
}

func putMergeTx(tx *bolt.Tx, m NodeMerge) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyMergeRequests))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(m.MapID))
	if err != nil {
		return err
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return b.Put(mergeKey(m.Number), data)
}

// listMergesTx is mapId's merge requests, newest first.
func listMergesTx(tx *bolt.Tx, mapId string) []NodeMerge {
	out := []NodeMerge{}
	root := tx.Bucket([]byte(KeyMergeRequests))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	c := root.Bucket([]byte(mapId)).Cursor()
	for k, v := c.Last(); k != nil; k, v = c.Prev() {
		var m NodeMerge
		if json.Unmarshal(v, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func forgetMergesTx(tx *bolt.Tx, mapId string) error {
	if root := tx.Bucket([]byte(KeyMergeRequests)); root != nil && root.Bucket([]byte(mapId)) != nil {
		return root.DeleteBucket([]byte(mapId))
	}
	return nil
}

func putMergeRecordTx(tx *bolt.Tx, rec MergeRecord) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyMergeRecords))
	if err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	k := []byte(rec.At.UTC().Format(time.RFC3339Nano) + "|" + rec.MapID)
	for _, id := range []string{rec.LoserID, rec.SurvivorID} {
		b, err := root.CreateBucketIfNotExists([]byte(id))
		if err != nil {
			return err
		}
		if err := b.Put(k, data); err != nil {
			return err
		}
	}
	return nil
}

// mergeRecordsTx is every merge nodeId took part in, oldest first.
func mergeRecordsTx(tx *bolt.Tx, nodeId string) []MergeRecord {
	out := []MergeRecord{}
	root := tx.Bucket([]byte(KeyMergeRecords))
	if root == nil || root.Bucket([]byte(nodeId)) == nil {
		return out
	}
	root.Bucket([]byte(nodeId)).ForEach(func(_, v []byte) error {
		var r MergeRecord
		if json.Unmarshal(v, &r) == nil {
			out = append(out, r)
		}
		return nil
	})
	return out
}

// mergedAwayTx says whether nodeId was replaced by a merge on mapId.
func mergedAwayTx(tx *bolt.Tx, mapId, nodeId string) bool {
	for _, r := range mergeRecordsTx(tx, nodeId) {
		if r.MapID == mapId && r.LoserID == nodeId {
			return true
		}
	}
	return false
}

// ---------- applying ----------

func parseNodeTime(id string) (time.Time, error) {
	var t time.Time
	return t, t.UnmarshalText([]byte(id))
}

// repointEdgesTx moves mapId's connections from one node to another, dropping
// any that would join a node to itself or duplicate one already there.
func repointEdgesTx(tx *bolt.Tx, mapId, from, to string) error {
	topic, _, ok := readNodesBucketTx(tx, mapId)
	if !ok {
		return errMapNotFound
	}
	edges, err := topic.CreateBucketIfNotExists([]byte(KeyEdges))
	if err != nil {
		return err
	}
	type move struct {
		key  []byte
		s, t string
	}
	var moves []move
	edges.ForEach(func(k, v []byte) error {
		if s, t, ok := edgeEnds(v); ok && (s == from || t == from) {
			moves = append(moves, move{append([]byte{}, k...), s, t})
		}
		return nil
	})
	for _, m := range moves {
		if err := edges.Delete(m.key); err != nil {
			return err
		}
		s, t := m.s, m.t
		if s == from {
			s = to
		}
		if t == from {
			t = to
		}
		if s == t || edges.Get([]byte(s+"-"+t)) != nil || edges.Get([]byte(t+"-"+s)) != nil {
			continue
		}
		st, err := parseNodeTime(s)
		if err != nil {
			continue
		}
		tt, err := parseNodeTime(t)
		if err != nil {
			continue
		}
		data, err := json.Marshal(openapi.Edge{Id: s + "-" + t, Source: st, Target: tt})
		if err != nil {
			return err
		}
		if err := edges.Put([]byte(s+"-"+t), data); err != nil {
			return err
		}
	}
	return nil
}

func countEdgesTx(tx *bolt.Tx, mapId, nodeId string) int {
	topic, _, ok := readNodesBucketTx(tx, mapId)
	if !ok || topic.Bucket([]byte(KeyEdges)) == nil {
		return 0
	}
	n := 0
	topic.Bucket([]byte(KeyEdges)).ForEach(func(_, v []byte) error {
		if s, t, ok := edgeEnds(v); ok && (s == nodeId || t == nodeId) {
			n++
		}
		return nil
	})
	return n
}

// moveProgressTx moves people's marks on mapId from one node to another,
// keeping a mark they already had on the other.
func moveProgressTx(tx *bolt.Tx, mapId, from, to string) error {
	root := tx.Bucket([]byte(KeyProgress))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return nil
	}
	b := root.Bucket([]byte(mapId))
	updates := map[string][]byte{}
	b.ForEach(func(k, v []byte) error {
		marks := map[string]ProgressMark{}
		if json.Unmarshal(v, &marks) != nil {
			return nil
		}
		m, ok := marks[from]
		if !ok {
			return nil
		}
		delete(marks, from)
		if _, has := marks[to]; !has {
			marks[to] = m
		}
		if data, err := json.Marshal(marks); err == nil {
			updates[string(k)] = data
		}
		return nil
	})
	for k, v := range updates {
		if err := b.Put([]byte(k), v); err != nil {
			return err
		}
	}
	return nil
}

// moveDiscussionsTx points mapId's discussions and requests about one node at another.
func moveDiscussionsTx(tx *bolt.Tx, mapId, from, to string) error {
	for _, d := range listDiscussionsTx(tx, mapId, from) {
		d.NodeID = to
		if err := putDiscussionTx(tx, d); err != nil {
			return err
		}
	}
	return nil
}

// appendContentTx adds loser's description and videos (those survivor lacks)
// to survivor's copy on mapId. That makes the copy mapId's own, so it stops
// mirroring its source; it can be proposed back with a pull request.
func appendContentTx(tx *bolt.Tx, clock Clock, mapId, survivor string, loser openapi.NodeData, user openapi.User) error {
	nodes, n, ok := readNodeTx(tx, mapId, survivor)
	if !ok {
		return errMapNotFound
	}
	changed := false
	if d := strings.TrimSpace(loser.Description); d != "" && !strings.Contains(n.Description, d) {
		if strings.TrimSpace(n.Description) == "" {
			n.Description = d
		} else {
			n.Description = strings.TrimRight(n.Description, "\n ") + "\n\n" + d
		}
		changed = true
	}
	for _, l := range loser.YoutubeLinks {
		dup := false
		for _, have := range n.YoutubeLinks {
			if areSameYouTubeVideo(have.Link, l.Link) {
				dup = true
				break
			}
		}
		if !dup {
			l.Votes = 0 // the votes were cast on the other node
			n.YoutubeLinks = append(n.YoutubeLinks, l)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	who := openapi.UserIdentifier{Id: user.Id, Username: user.Username}
	editor := n.CreatedBy.Id == user.Id
	for _, e := range n.EditedBy {
		editor = editor || e.Id == user.Id
	}
	if !editor {
		n.EditedBy = append(n.EditedBy, who)
	}
	if err := writeNode(nodes, survivor, n); err != nil {
		return err
	}
	if _, err := recordVersionTx(tx, clock.Now(), mapId, survivor, n, who, VersionEdited, ""); err != nil {
		return err
	}
	return nodeContentChangedTx(tx, mapId, survivor)
}

// checkMergeTx says whether loser on dst can be replaced by survivor from src.
func checkMergeTx(tx *bolt.Tx, dst MapMeta, loser string, src MapMeta, survivor string) (openapi.NodeData, openapi.NodeData, error) {
	var l, s openapi.NodeData
	if loser == survivor {
		return l, s, errors.New("that's the same node")
	}
	_, l, ok := readNodeTx(tx, dst.ID, loser)
	if !ok {
		return l, s, &mapAccessError{http.StatusNotFound, "the node to replace isn't on that map"}
	}
	if l.Title == dst.Title {
		return l, s, errors.New("a map's title node can't be merged away")
	}
	_, s, ok = readNodeTx(tx, src.ID, survivor)
	if !ok {
		return l, s, &mapAccessError{http.StatusNotFound, "the node to keep isn't on its map"}
	}
	if _, _, here := readNodeTx(tx, dst.ID, survivor); !here &&
		src.Visibility == VisibilityPrivate && dst.Visibility != VisibilityPrivate {
		return l, s, errors.New("a node from a private map can only replace one on a private map")
	}
	return l, s, nil
}

// applyMergeTx replaces loser on dst with survivor from src. Maps mirroring
// dst's loser get the same merge; maps that edited their copy keep it, marked
// removed upstream, as when a node is deleted.
func applyMergeTx(tx *bolt.Tx, clock Clock, dst MapMeta, loser string, src MapMeta, survivor string, appendContent bool, user openapi.User, seen map[string]bool) error {
	if seen[dst.ID] {
		return nil
	}
	mirrored := len(seen) > 0
	seen[dst.ID] = true
	l, s, err := checkMergeTx(tx, dst, loser, src, survivor)
	if err != nil {
		return err
	}
	if _, _, here := readNodeTx(tx, dst.ID, survivor); !here {
		if _, err := pickTx(tx, src, dst, PickRequest{From: src.ID, NodeIds: []string{survivor}}); err != nil {
			return err
		}
	}
	if err := repointEdgesTx(tx, dst.ID, loser, survivor); err != nil {
		return err
	}
	if appendContent {
		if err := appendContentTx(tx, clock, dst.ID, survivor, l, user); err != nil {
			return err
		}
	}
	if err := moveProgressTx(tx, dst.ID, loser, survivor); err != nil {
		return err
	}
	if err := moveDiscussionsTx(tx, dst.ID, loser, survivor); err != nil {
		return err
	}
	// maps still mirroring dst's copy of the loser get the survivor from dst
	for _, f := range followersOfTx(tx, dst.ID) {
		e, ok := forkEntryTx(tx, f, loser)
		if !ok || !e.Follow || e.Removed || e.Upstream != dst.ID {
			continue
		}
		fm, err := getMapMetaTx(tx, f)
		if err != nil {
			continue
		}
		if err := applyMergeTx(tx, clock, fm, loser, dst, survivor, false, user, seen); err != nil {
			return err
		}
	}
	now := clock.Now()
	if err := putMergeRecordTx(tx, MergeRecord{
		At: now, By: user.Id, MapID: dst.ID, LoserID: loser, LoserTitle: l.Title,
		From: src.ID, SurvivorID: survivor, SurvivorTitle: s.Title, Mirrored: mirrored,
	}); err != nil {
		return err
	}
	if err := deleteNodeTx(tx, loser, dst.ID); err != nil {
		return err
	}
	dst.UpdatedAt = now
	return putMapMetaTx(tx, dst)
}

// ---------- duplicates ----------

// normalTitle is a title for comparing: lower case, letters and digits only.
func normalTitle(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

// NodeRef names a node on the map being looked at.
type NodeRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// Duplicate is a node on the map and the nodes elsewhere (or on the same map)
// with the same title but a separate history.
type Duplicate struct {
	Node    NodeRef     `json:"node"`
	Matches []NodeMatch `json:"matches"`
	// matches marked "not the same", by match node id; still listed in Matches
	Hidden map[string]NotSameView `json:"hidden,omitempty"`
}

func duplicatesTx(tx *bolt.Tx, meta MapMeta, userId string) []Duplicate {
	out := []Duplicate{}
	_, nodes, ok := readNodesBucketTx(tx, meta.ID)
	if !ok {
		return out
	}
	mine := map[string][]NodeRef{} // normal title -> nodes here
	nodes.ForEach(func(k, v []byte) error {
		var n openapi.NodeData
		if json.Unmarshal(v, &n) == nil && n.Title != meta.Title {
			if t := normalTitle(n.Title); t != "" {
				mine[t] = append(mine[t], NodeRef{ID: string(k), Title: n.Title})
			}
		}
		return nil
	})
	if len(mine) == 0 {
		return out
	}
	matches := collectMatchesTx(tx, meta, userId, func(title string) int {
		if len(mine[normalTitle(title)]) > 0 {
			return 1
		}
		return 0
	})
	byNode := map[string]*Duplicate{}
	var order []string
	for _, m := range matches {
		for _, n := range mine[normalTitle(m.Title)] {
			if n.ID == m.NodeID {
				continue
			}
			if m.Here {
				m.From = withRealRole(tx, summaryTx(tx, meta, roleOnMapTx(tx, meta, userId)), meta, userId)
			}
			d := byNode[n.ID]
			if d == nil {
				d = &Duplicate{Node: n}
				byNode[n.ID] = d
				order = append(order, n.ID)
			}
			d.Matches = append(d.Matches, m)
			if ns := notSameTx(tx, meta.ID, n.ID, m.NodeID); ns != nil {
				if d.Hidden == nil {
					d.Hidden = map[string]NotSameView{}
				}
				d.Hidden[m.NodeID] = NotSameView{By: userRefTx(tx, ns.By), At: ns.At}
			}
		}
	}
	for _, id := range order {
		out = append(out, *byNode[id])
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Node.Title < out[j].Node.Title })
	return out
}

// ---------- views ----------

func nodeSideTx(tx *bolt.Tx, mapId, nodeId string) NodeSide {
	_, n, ok := readNodeTx(tx, mapId, nodeId)
	if !ok {
		return NodeSide{Gone: true, Videos: []openapi.LinkData{}}
	}
	videos := n.YoutubeLinks
	if videos == nil {
		videos = []openapi.LinkData{}
	}
	return NodeSide{
		Title: n.Title, Description: n.Description, Videos: videos,
		BattleTested: n.BattleTested, Fresh: n.Fresh, Speed: n.Speed,
		Connections: countEdgesTx(tx, mapId, nodeId),
	}
}

func mergeViewTx(tx *bolt.Tx, m NodeMerge, userId string) NodeMergeView {
	v := NodeMergeView{
		NodeMerge: m,
		AuthorRef: userRefTx(tx, m.Author),
		Map:       mapPointerTx(tx, m.MapID, userId),
		FromMap:   mapPointerTx(tx, m.From, userId),
		Loser:     nodeSideTx(tx, m.MapID, m.NodeID),
		Survivor:  NodeSide{Gone: true, Videos: []openapi.LinkData{}},
	}
	// the survivor's live content only for those who can see its map
	if src, err := getMapMetaTx(tx, m.From); err == nil && canViewMap(src, roleOnMapTx(tx, src, userId)) {
		v.Survivor = nodeSideTx(tx, m.From, m.SurvivorID)
	}
	if m.Status == MergeOpen {
		meta, err := getMapMetaTx(tx, m.MapID)
		role := RoleNone
		if err == nil {
			role = roleOnMapTx(tx, meta, userId)
		}
		v.CanAccept = role >= RoleMaintainer
		v.CanClose = v.CanAccept || (userId != "" && userId == m.Author)
	}
	return v
}

func recordViewsTx(tx *bolt.Tx, recs []MergeRecord, userId string) []MergeRecordView {
	out := make([]MergeRecordView, 0, len(recs))
	for _, r := range recs {
		out = append(out, MergeRecordView{
			MergeRecord: r,
			ByRef:       userRefTx(tx, r.By),
			Map:         mapPointerTx(tx, r.MapID, userId),
			FromMap:     mapPointerTx(tx, r.From, userId),
		})
	}
	return out
}

// ---------- handlers ----------

// ProposeMerge is the body of POST /maps/{id}/merges, {id} being the map
// whose node is replaced.
type ProposeMerge struct {
	NodeID     string `json:"nodeId"`
	From       string `json:"from"`
	SurvivorID string `json:"survivorId"`
	Append     bool   `json:"append"`
	Body       string `json:"body"`
}

type ProposeMergeResult struct {
	Merge   NodeMergeView `json:"merge"`
	Applied bool          `json:"applied"` // you maintain the map, so it's done
}

func (h mapHandlers) merges(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		out := []NodeMergeView{}
		for _, m := range listMergesTx(tx, meta.ID) {
			if status == "" || status == "all" || m.Status == status {
				out = append(out, mergeViewTx(tx, m, userId))
			}
		}
		return http.StatusOK, out, nil
	})
}

func (h mapHandlers) proposeMerge(w http.ResponseWriter, r *http.Request) {
	var req ProposeMerge
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleNone, true, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		src, _, err := checkMapAccessTx(tx, req.From, userId, RoleNone)
		if err != nil {
			return 0, nil, err
		}
		l, s, err := checkMergeTx(tx, meta, req.NodeID, src, req.SurvivorID)
		if err != nil {
			return 0, nil, err
		}
		all := listMergesTx(tx, meta.ID)
		for _, m := range all {
			if m.Status == MergeOpen && m.NodeID == req.NodeID {
				return 0, nil, &mapAccessError{http.StatusConflict, fmt.Sprintf("there's already an open merge request for this node (#%d)", m.Number)}
			}
		}
		n := 1
		if len(all) > 0 {
			n = all[0].Number + 1
		}
		now := h.clock.Now()
		m := NodeMerge{
			Number: n, MapID: meta.ID, NodeID: req.NodeID, NodeTitle: l.Title,
			From: src.ID, SurvivorID: req.SurvivorID, SurvivorTitle: s.Title,
			Append: req.Append, Author: userId, Body: strings.TrimSpace(req.Body),
			Status: MergeOpen, CreatedAt: now, UpdatedAt: now,
		}
		applied := false
		if role >= RoleMaintainer {
			user, err := getUserRx(tx, userId)
			if err != nil {
				return 0, nil, err
			}
			if err := applyMergeTx(tx, h.clock, meta, m.NodeID, src, m.SurvivorID, m.Append, user, map[string]bool{}); err != nil {
				return 0, nil, err
			}
			m.Status, m.ClosedBy, applied = MergeMerged, userId, true
		}
		if err := putMergeTx(tx, m); err != nil {
			return 0, nil, err
		}
		if !applied {
			if err := notifyTx(tx, h.clock, mapMaintainersTx(tx, meta), Notification{
				Kind: NoteMergeProposed, Actor: userId, MapID: meta.ID, Merge: m.Number,
				Text: fmt.Sprintf("Merge %q into %q", l.Title, s.Title),
			}); err != nil {
				return 0, nil, err
			}
		}
		return http.StatusCreated, ProposeMergeResult{Merge: mergeViewTx(tx, m, userId), Applied: applied}, nil
	})
}

func (h mapHandlers) withMerge(w http.ResponseWriter, r *http.Request, write bool,
	fn func(tx *bolt.Tx, meta MapMeta, role int, m NodeMerge, userId string) (int, interface{}, error)) {
	h.withMap(w, r, RoleNone, write, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		n, _ := strconv.Atoi(mux.Vars(r)["n"])
		m, err := getMergeTx(tx, meta.ID, n)
		if err != nil {
			return 0, nil, err
		}
		return fn(tx, meta, role, m, userId)
	})
}

func (h mapHandlers) merge(w http.ResponseWriter, r *http.Request) {
	h.withMerge(w, r, false, func(tx *bolt.Tx, _ MapMeta, _ int, m NodeMerge, userId string) (int, interface{}, error) {
		return http.StatusOK, mergeViewTx(tx, m, userId), nil
	})
}

// acceptMerge: {"append": bool} overrides the request's choice.
func (h mapHandlers) acceptMerge(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Append *bool `json:"append"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	h.withMerge(w, r, true, func(tx *bolt.Tx, meta MapMeta, role int, m NodeMerge, userId string) (int, interface{}, error) {
		if role < RoleMaintainer {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only the map's maintainers can accept a merge"}
		}
		if m.Status != MergeOpen {
			return 0, nil, errors.New("this merge request is no longer open")
		}
		src, err := getMapMetaTx(tx, m.From)
		if err != nil {
			return 0, nil, &mapAccessError{http.StatusConflict, "the node to keep is gone"}
		}
		if !canViewMap(src, roleOnMapTx(tx, src, userId)) {
			return 0, nil, &mapAccessError{http.StatusForbidden, "you can't see the map the node to keep is on"}
		}
		if body.Append != nil {
			m.Append = *body.Append
		}
		user, err := getUserRx(tx, userId)
		if err != nil {
			return 0, nil, err
		}
		if err := applyMergeTx(tx, h.clock, meta, m.NodeID, src, m.SurvivorID, m.Append, user, map[string]bool{}); err != nil {
			var ae *mapAccessError
			if errors.As(err, &ae) && ae.Status == http.StatusNotFound {
				return 0, nil, &mapAccessError{http.StatusConflict, "this merge can't happen any more: " + ae.Msg}
			}
			return 0, nil, err
		}
		m.Status, m.ClosedBy, m.UpdatedAt = MergeMerged, userId, h.clock.Now()
		if err := putMergeTx(tx, m); err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, []string{m.Author}, Notification{
			Kind: NoteMergeAccepted, Actor: userId, MapID: meta.ID, Merge: m.Number,
			Text: fmt.Sprintf("Merged %q into %q", m.NodeTitle, m.SurvivorTitle),
		}); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, mergeViewTx(tx, m, userId), nil
	})
}

func (h mapHandlers) closeMerge(w http.ResponseWriter, r *http.Request) {
	h.withMerge(w, r, true, func(tx *bolt.Tx, meta MapMeta, role int, m NodeMerge, userId string) (int, interface{}, error) {
		if m.Status != MergeOpen {
			return 0, nil, errors.New("this merge request is no longer open")
		}
		if role < RoleMaintainer && userId != m.Author {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only the author or the map's maintainers can close a merge request"}
		}
		m.Status, m.ClosedBy, m.UpdatedAt = MergeClosed, userId, h.clock.Now()
		if err := putMergeTx(tx, m); err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, []string{m.Author}, Notification{
			Kind: NoteMergeClosed, Actor: userId, MapID: meta.ID, Merge: m.Number,
			Text: fmt.Sprintf("Merge %q into %q", m.NodeTitle, m.SurvivorTitle),
		}); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, mergeViewTx(tx, m, userId), nil
	})
}

func (h mapHandlers) duplicates(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		return http.StatusOK, duplicatesTx(tx, meta, userId), nil
	})
}

// nodeMerges lists the merges a node took part in on this map, either side,
// or where this map's node was the one kept.
func (h mapHandlers) nodeMerges(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		nodeId := mux.Vars(r)["nodeId"]
		var recs []MergeRecord
		for _, rec := range mergeRecordsTx(tx, nodeId) {
			if rec.MapID == meta.ID || (rec.From == meta.ID && !rec.Mirrored) {
				recs = append(recs, rec)
			}
		}
		return http.StatusOK, recordViewsTx(tx, recs, userId), nil
	})
}
