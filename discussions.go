package main

// Discussions: threads on a map, optionally about one of its nodes, for
// questions and ideas that aren't a change yet. A request is a discussion
// asking for something the map is missing ("needs a counter to the kimura
// from here"), usually on a node, open until someone closes it as done.
//
//	discussions/<map id>/<number, zero padded> -> Discussion

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	bolt "go.etcd.io/bbolt"
)

const (
	KeyDiscussions = "discussions"

	maxThreadTitle = 300   // runes in a discussion or issue title
	maxThreadBody  = 20000 // runes in an opening post or a reply

	DiscussionOpen   = "open"
	DiscussionClosed = "closed"

	KindRequest = "request" // Discussion.Kind; empty is a plain discussion

	NoteDiscussionOpened  = "discussion-opened"  // to the map's maintainers and owner
	NoteRequestOpened     = "request-opened"     // likewise, for a request
	NoteDiscussionComment = "discussion-comment" // to the author and earlier commenters
)

type DiscussionComment struct {
	ID        int        `json:"id"` // stable within the discussion; replies made before IDs get theirs on read
	Author    string     `json:"author"`
	Body      string     `json:"body"`
	CreatedAt time.Time  `json:"createdAt"`
	EditedAt  *time.Time `json:"editedAt,omitempty"`
}

type Discussion struct {
	Number    int                 `json:"number"`
	MapID     string              `json:"mapId"`
	NodeID    string              `json:"nodeId,omitempty"` // the node it's about, if any
	Kind      string              `json:"kind,omitempty"`   // KindRequest, or empty for a discussion
	Author    string              `json:"author"`
	Title     string              `json:"title"`
	Body      string              `json:"body,omitempty"`
	Status    string              `json:"status"`
	Comments  []DiscussionComment `json:"comments"`
	CreatedAt time.Time           `json:"createdAt"`
	UpdatedAt time.Time           `json:"updatedAt"`
	ClosedBy  string              `json:"closedBy,omitempty"`
	EditedAt  *time.Time          `json:"editedAt,omitempty"`  // title or opening post changed by the author
	LastReply int                 `json:"lastReply,omitempty"` // highest reply ID handed out
	Context   *IssueContext       `json:"context,omitempty"`   // site issues: where it was reported from
	// site issues only
	SameBy      []string `json:"sameBy,omitempty"`      // others who said they hit the same thing
	Priority    string   `json:"priority,omitempty"`    // high or low; empty is normal
	DuplicateOf int      `json:"duplicateOf,omitempty"` // closed as a copy of this issue
	Announced   int      `json:"announced,omitempty"`   // highest report milestone admins were told about
}

// DiscussionView is a discussion as the API returns it.
type DiscussionView struct {
	Discussion
	Comments  []DiscussionCommentView `json:"comments"`
	AuthorRef UserRef                 `json:"authorRef"`
	NodeTitle string                  `json:"nodeTitle,omitempty"`
	People    map[string]UserRef      `json:"people"`
	CanClose  bool                    `json:"canClose"`
	CanEdit   bool                    `json:"canEdit"`   // the author
	CanDelete bool                    `json:"canDelete"` // the author or the map's maintainers
	Reports   int                     `json:"reports,omitempty"` // site issues: the author plus SameBy
	SameByMe  bool                    `json:"sameByMe,omitempty"`
	CanTriage bool                    `json:"canTriage,omitempty"` // site issues: an admin (priority, duplicates)
}

type DiscussionCommentView struct {
	DiscussionComment
	CanEdit   bool `json:"canEdit"`
	CanDelete bool `json:"canDelete"`
}

// withReplyIDs gives replies stored before they had IDs one, in order.
func withReplyIDs(d Discussion) Discussion {
	for _, c := range d.Comments {
		if c.ID > d.LastReply {
			d.LastReply = c.ID
		}
	}
	for i := range d.Comments {
		if d.Comments[i].ID == 0 {
			d.LastReply++
			d.Comments[i].ID = d.LastReply
		}
	}
	return d
}

func discussionKey(n int) []byte { return []byte(fmt.Sprintf("%06d", n)) }

func getDiscussionTx(tx *bolt.Tx, mapId string, n int) (Discussion, error) {
	var d Discussion
	root := tx.Bucket([]byte(KeyDiscussions))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return d, &mapAccessError{http.StatusNotFound, "no such discussion"}
	}
	v := root.Bucket([]byte(mapId)).Get(discussionKey(n))
	if v == nil {
		return d, &mapAccessError{http.StatusNotFound, "no such discussion"}
	}
	if err := json.Unmarshal(v, &d); err != nil {
		return d, err
	}
	return withReplyIDs(d), nil
}

func putDiscussionTx(tx *bolt.Tx, d Discussion) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyDiscussions))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(d.MapID))
	if err != nil {
		return err
	}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return b.Put(discussionKey(d.Number), data)
}

// listDiscussionsTx returns mapId's discussions (only those about nodeId when
// given), most recently active first.
func listDiscussionsTx(tx *bolt.Tx, mapId, nodeId string) []Discussion {
	return listThreadsTx(tx, mapId, nodeId, "any")
}

// listThreadsTx is listDiscussionsTx for one kind: "any", "" (plain
// discussions) or KindRequest.
func listThreadsTx(tx *bolt.Tx, mapId, nodeId, kind string) []Discussion {
	out := []Discussion{}
	root := tx.Bucket([]byte(KeyDiscussions))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	root.Bucket([]byte(mapId)).ForEach(func(_, v []byte) error {
		var d Discussion
		if json.Unmarshal(v, &d) == nil && (nodeId == "" || d.NodeID == nodeId) && (kind == "any" || d.Kind == kind) {
			out = append(out, withReplyIDs(d))
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(out[j].UpdatedAt) })
	return out
}

type NewDiscussion struct {
	Title  string `json:"title"`
	Body   string `json:"body"`
	NodeID string `json:"nodeId"`
	Kind   string `json:"kind"` // "request", or empty / "discussion"
}

// normalKind maps an API kind to the stored one; ok is false for unknown kinds.
func normalKind(k string) (string, bool) {
	switch k {
	case "", "discussion":
		return "", true
	case KindRequest:
		return KindRequest, true
	}
	return "", false
}

// openRequestsByNodeTx counts mapId's open requests per node.
func openRequestsByNodeTx(tx *bolt.Tx, mapId string) (total int, byNode map[string]int) {
	byNode = map[string]int{}
	for _, d := range listThreadsTx(tx, mapId, "", KindRequest) {
		if d.Status != DiscussionOpen {
			continue
		}
		total++
		if d.NodeID != "" {
			byNode[d.NodeID]++
		}
	}
	return total, byNode
}

// checkThreadText refuses a title or body over the size limits.
func checkThreadText(title, body string) error {
	if utf8.RuneCountInString(title) > maxThreadTitle {
		return fmt.Errorf("titles are at most %d characters", maxThreadTitle)
	}
	if utf8.RuneCountInString(body) > maxThreadBody {
		return fmt.Errorf("posts are at most %d characters", maxThreadBody)
	}
	return nil
}

func createDiscussionTx(tx *bolt.Tx, clock Clock, meta MapMeta, req NewDiscussion, userId string) (Discussion, error) {
	if strings.TrimSpace(req.Title) == "" {
		return Discussion{}, errors.New("a discussion needs a title")
	}
	if err := checkThreadText(strings.TrimSpace(req.Title), strings.TrimSpace(req.Body)); err != nil {
		return Discussion{}, err
	}
	kind, ok := normalKind(req.Kind)
	if !ok {
		return Discussion{}, errors.New("kind must be discussion or request")
	}
	if req.NodeID != "" {
		if _, _, ok := readNodeTx(tx, meta.ID, req.NodeID); !ok {
			return Discussion{}, errors.New("that node isn't in this map")
		}
	}
	n, err := nextDiscussionNumberTx(tx, meta.ID)
	if err != nil {
		return Discussion{}, err
	}
	now := clock.Now()
	d := Discussion{
		Number: n, MapID: meta.ID, NodeID: req.NodeID, Kind: kind, Author: userId,
		Title: strings.TrimSpace(req.Title), Body: strings.TrimSpace(req.Body),
		Status: DiscussionOpen, Comments: []DiscussionComment{}, CreatedAt: now, UpdatedAt: now,
	}
	return d, putDiscussionTx(tx, d)
}

// nextDiscussionNumberTx hands out mapId's next discussion number. It comes
// from the bucket's sequence, so deleting the newest thread never frees its
// number for reuse (old links and notifications would land on a new thread).
// Data from before the sequence was used seeds it from the highest key.
func nextDiscussionNumberTx(tx *bolt.Tx, mapId string) (int, error) {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyDiscussions))
	if err != nil {
		return 0, err
	}
	b, err := root.CreateBucketIfNotExists([]byte(mapId))
	if err != nil {
		return 0, err
	}
	if k, _ := b.Cursor().Last(); k != nil {
		last := 0
		fmt.Sscanf(string(k), "%d", &last)
		if last > 0 && b.Sequence() < uint64(last) {
			if err := b.SetSequence(uint64(last)); err != nil {
				return 0, err
			}
		}
	}
	seq, err := b.NextSequence()
	return int(seq), err
}

func commentDiscussionTx(tx *bolt.Tx, clock Clock, d Discussion, userId, body string) (Discussion, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return d, errors.New("write something first")
	}
	if err := checkThreadText("", body); err != nil {
		return d, err
	}
	now := clock.Now()
	d = withReplyIDs(d)
	d.LastReply++
	d.Comments = append(d.Comments, DiscussionComment{ID: d.LastReply, Author: userId, Body: body, CreatedAt: now})
	d.UpdatedAt = now
	return d, putDiscussionTx(tx, d)
}

func canCloseDiscussion(d Discussion, userId string, role int) bool {
	return userId != "" && (d.Author == userId || role >= RoleMaintainer)
}

// setDiscussionStatusTx closes or reopens a discussion.
func setDiscussionStatusTx(tx *bolt.Tx, clock Clock, d Discussion, userId, status string) (Discussion, error) {
	if status != DiscussionOpen && status != DiscussionClosed {
		return d, errors.New("status must be open or closed")
	}
	d.Status, d.UpdatedAt = status, clock.Now()
	d.ClosedBy = ""
	if status == DiscussionClosed {
		d.ClosedBy = userId
	}
	return d, putDiscussionTx(tx, d)
}

func discussionViewTx(tx *bolt.Tx, d Discussion, userId string, role int) DiscussionView {
	v := DiscussionView{
		Discussion: d, AuthorRef: userRefTx(tx, d.Author), People: map[string]UserRef{}, CanClose: canCloseDiscussion(d, userId, role),
		Comments:  []DiscussionCommentView{},
		CanEdit:   userId != "" && d.Author == userId,
		CanDelete: canRemove(d.Author, userId, role),
	}
	for _, c := range d.Comments {
		v.Comments = append(v.Comments, DiscussionCommentView{DiscussionComment: c, CanEdit: userId != "" && c.Author == userId, CanDelete: canRemove(c.Author, userId, role)})
		if _, ok := v.People[c.Author]; !ok {
			v.People[c.Author] = userRefTx(tx, c.Author)
		}
	}
	if d.ClosedBy != "" {
		v.People[d.ClosedBy] = userRefTx(tx, d.ClosedBy)
	}
	if d.NodeID != "" {
		if _, n, ok := readNodeTx(tx, d.MapID, d.NodeID); ok {
			v.NodeTitle = n.Title
		}
	}
	return v
}

// canRemove: people can delete what they wrote; maintainers can delete anything.
func canRemove(author, userId string, role int) bool {
	return userId != "" && (author == userId || role >= RoleMaintainer)
}

type DiscussionEdit struct {
	Title *string `json:"title"`
	Body  *string `json:"body"`
}

// editDiscussionTx changes the title or opening post. Only its author may.
func editDiscussionTx(tx *bolt.Tx, clock Clock, d Discussion, userId string, e DiscussionEdit) (Discussion, error) {
	if userId == "" || d.Author != userId {
		return d, &mapAccessError{http.StatusForbidden, "only the person who started a discussion can edit it"}
	}
	if e.Title != nil {
		t := strings.TrimSpace(*e.Title)
		if t == "" {
			return d, errors.New("a discussion needs a title")
		}
		if err := checkThreadText(t, ""); err != nil {
			return d, err
		}
		d.Title = t
	}
	if e.Body != nil {
		b := strings.TrimSpace(*e.Body)
		if err := checkThreadText("", b); err != nil {
			return d, err
		}
		d.Body = b
	}
	now := clock.Now()
	d.EditedAt = &now
	return d, putDiscussionTx(tx, d)
}

// deleteDiscussionTx removes a whole discussion: its author or the map's maintainers.
func deleteDiscussionTx(tx *bolt.Tx, d Discussion, userId string, role int) error {
	if !canRemove(d.Author, userId, role) {
		return &mapAccessError{http.StatusForbidden, "you can only delete discussions you started"}
	}
	return tx.Bucket([]byte(KeyDiscussions)).Bucket([]byte(d.MapID)).Delete(discussionKey(d.Number))
}

func findReply(d Discussion, id int) int {
	for i, c := range d.Comments {
		if c.ID == id {
			return i
		}
	}
	return -1
}

// editReplyTx changes a reply. Only its author may.
func editReplyTx(tx *bolt.Tx, clock Clock, d Discussion, id int, userId, body string) (Discussion, error) {
	i := findReply(d, id)
	if i < 0 {
		return d, &mapAccessError{http.StatusNotFound, "no such reply"}
	}
	if userId == "" || d.Comments[i].Author != userId {
		return d, &mapAccessError{http.StatusForbidden, "you can only edit your own replies"}
	}
	body = strings.TrimSpace(body)
	if body == "" {
		return d, errors.New("write something first, or delete the reply")
	}
	if err := checkThreadText("", body); err != nil {
		return d, err
	}
	now := clock.Now()
	d.Comments[i].Body, d.Comments[i].EditedAt = body, &now
	return d, putDiscussionTx(tx, d)
}

// deleteReplyTx removes a reply: its author or the map's maintainers.
func deleteReplyTx(tx *bolt.Tx, d Discussion, id int, userId string, role int) (Discussion, error) {
	i := findReply(d, id)
	if i < 0 {
		return d, &mapAccessError{http.StatusNotFound, "no such reply"}
	}
	if !canRemove(d.Comments[i].Author, userId, role) {
		return d, &mapAccessError{http.StatusForbidden, "you can only delete your own replies"}
	}
	d.Comments = append(d.Comments[:i:i], d.Comments[i+1:]...)
	return d, putDiscussionTx(tx, d)
}

// forgetDiscussionsTx removes a deleted map's discussions.
func forgetDiscussionsTx(tx *bolt.Tx, mapId string) error {
	for _, name := range []string{KeyDiscussions, KeyPulls} {
		if root := tx.Bucket([]byte(name)); root != nil && root.Bucket([]byte(mapId)) != nil {
			if err := root.DeleteBucket([]byte(mapId)); err != nil {
				return err
			}
		}
	}
	return nil
}
