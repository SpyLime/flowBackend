package main

// Discussions: threads on a map, optionally about one of its nodes, for
// questions and ideas that aren't a change yet.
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

	bolt "go.etcd.io/bbolt"
)

const (
	KeyDiscussions = "discussions"

	DiscussionOpen   = "open"
	DiscussionClosed = "closed"

	NoteDiscussionOpened  = "discussion-opened"  // to the map's maintainers and owner
	NoteDiscussionComment = "discussion-comment" // to the author and earlier commenters
)

type DiscussionComment struct {
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"createdAt"`
}

type Discussion struct {
	Number    int                 `json:"number"`
	MapID     string              `json:"mapId"`
	NodeID    string              `json:"nodeId,omitempty"` // the node it's about, if any
	Author    string              `json:"author"`
	Title     string              `json:"title"`
	Body      string              `json:"body,omitempty"`
	Status    string              `json:"status"`
	Comments  []DiscussionComment `json:"comments"`
	CreatedAt time.Time           `json:"createdAt"`
	UpdatedAt time.Time           `json:"updatedAt"`
	ClosedBy  string              `json:"closedBy,omitempty"`
}

// DiscussionView is a discussion as the API returns it.
type DiscussionView struct {
	Discussion
	AuthorRef UserRef            `json:"authorRef"`
	NodeTitle string             `json:"nodeTitle,omitempty"`
	People    map[string]UserRef `json:"people"`
	CanClose  bool               `json:"canClose"`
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
	return d, json.Unmarshal(v, &d)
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
	out := []Discussion{}
	root := tx.Bucket([]byte(KeyDiscussions))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	root.Bucket([]byte(mapId)).ForEach(func(_, v []byte) error {
		var d Discussion
		if json.Unmarshal(v, &d) == nil && (nodeId == "" || d.NodeID == nodeId) {
			out = append(out, d)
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
}

func createDiscussionTx(tx *bolt.Tx, clock Clock, meta MapMeta, req NewDiscussion, userId string) (Discussion, error) {
	if strings.TrimSpace(req.Title) == "" {
		return Discussion{}, errors.New("a discussion needs a title")
	}
	if req.NodeID != "" {
		if _, _, ok := readNodeTx(tx, meta.ID, req.NodeID); !ok {
			return Discussion{}, errors.New("that node isn't in this map")
		}
	}
	n := 0
	if root := tx.Bucket([]byte(KeyDiscussions)); root != nil && root.Bucket([]byte(meta.ID)) != nil {
		if k, _ := root.Bucket([]byte(meta.ID)).Cursor().Last(); k != nil {
			fmt.Sscanf(string(k), "%d", &n)
		}
	}
	now := clock.Now()
	d := Discussion{
		Number: n + 1, MapID: meta.ID, NodeID: req.NodeID, Author: userId,
		Title: strings.TrimSpace(req.Title), Body: strings.TrimSpace(req.Body),
		Status: DiscussionOpen, Comments: []DiscussionComment{}, CreatedAt: now, UpdatedAt: now,
	}
	return d, putDiscussionTx(tx, d)
}

func commentDiscussionTx(tx *bolt.Tx, clock Clock, d Discussion, userId, body string) (Discussion, error) {
	body = strings.TrimSpace(body)
	if body == "" {
		return d, errors.New("write something first")
	}
	now := clock.Now()
	d.Comments = append(d.Comments, DiscussionComment{Author: userId, Body: body, CreatedAt: now})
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
	v := DiscussionView{Discussion: d, AuthorRef: userRefTx(tx, d.Author), People: map[string]UserRef{}, CanClose: canCloseDiscussion(d, userId, role)}
	for _, c := range d.Comments {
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
