package main

// Releases: a named, frozen snapshot of a map, like a tagged release of a
// repo ("White belt curriculum – Fall 2026"). The live map keeps changing;
// the release keeps the content every node had, and the connections between
// them, when it was made. Maintainers make them; anyone who can see the map
// can open one read-only and fork from it.
//
//	releases/<map id>/<tag> -> Release

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

const (
	KeyReleases     = "releases"
	maxReleaseNotes = 5000
)

// Release is a snapshot of a map.
type Release struct {
	Tag       string                     `json:"tag"`
	Name      string                     `json:"name"`
	Notes     string                     `json:"notes,omitempty"`
	Author    string                     `json:"author"`
	CreatedAt time.Time                  `json:"createdAt"`
	Nodes     map[string]json.RawMessage `json:"nodes"` // node id -> its record (openapi.NodeData) then
	Heads     map[string]int             `json:"heads"` // node id -> version shown then
	Edges     map[string]json.RawMessage `json:"edges"` // edge id -> its record (openapi.Edge)
}

// ReleaseSummary is a release in lists.
type ReleaseSummary struct {
	Tag       string    `json:"tag"`
	Name      string    `json:"name"`
	Notes     string    `json:"notes,omitempty"`
	Author    UserRef   `json:"author"`
	CreatedAt time.Time `json:"createdAt"`
	NodeCount int       `json:"nodeCount"`
}

// ReleaseNode is one node as a release shows it.
type ReleaseNode struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Links       []string `json:"links,omitempty"`
	Version     int      `json:"version,omitempty"`
}

// ReleaseEdge is one connection in a release.
type ReleaseEdge struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Target string `json:"target"`
}

// ReleaseView is a release with its content.
type ReleaseView struct {
	ReleaseSummary
	Nodes []ReleaseNode `json:"nodes"`
	Edges []ReleaseEdge `json:"edges"`
}

// NewRelease is the body of POST /api/v1/maps/{id}/releases.
type NewRelease struct {
	Tag   string `json:"tag"` // made from name when empty
	Name  string `json:"name"`
	Notes string `json:"notes"`
}

func releaseSummaryTx(tx *bolt.Tx, r Release) ReleaseSummary {
	return ReleaseSummary{Tag: r.Tag, Name: r.Name, Notes: r.Notes, Author: userRefTx(tx, r.Author), CreatedAt: r.CreatedAt, NodeCount: len(r.Nodes)}
}

func getReleaseTx(tx *bolt.Tx, mapId, tag string) (Release, error) {
	var r Release
	root := tx.Bucket([]byte(KeyReleases))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return r, &mapAccessError{http.StatusNotFound, "release not found"}
	}
	v := root.Bucket([]byte(mapId)).Get([]byte(tag))
	if v == nil {
		return r, &mapAccessError{http.StatusNotFound, "release not found"}
	}
	return r, json.Unmarshal(v, &r)
}

func releaseCountTx(tx *bolt.Tx, mapId string) int {
	if root := tx.Bucket([]byte(KeyReleases)); root != nil && root.Bucket([]byte(mapId)) != nil {
		return root.Bucket([]byte(mapId)).Stats().KeyN
	}
	return 0
}

// listReleasesTx returns a map's releases, newest first.
func listReleasesTx(tx *bolt.Tx, mapId string) []ReleaseSummary {
	out := []ReleaseSummary{}
	root := tx.Bucket([]byte(KeyReleases))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	root.Bucket([]byte(mapId)).ForEach(func(_, v []byte) error {
		var r Release
		if json.Unmarshal(v, &r) == nil {
			out = append(out, releaseSummaryTx(tx, r))
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// createReleaseTx freezes the map as it is now under a new tag.
func createReleaseTx(tx *bolt.Tx, clock Clock, meta MapMeta, req NewRelease, userId string) (Release, error) {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return Release{}, errors.New("give the release a name")
	}
	if len(req.Name) > 100 {
		return Release{}, errors.New("release names are at most 100 characters")
	}
	if len(req.Notes) > maxReleaseNotes {
		return Release{}, errors.New("release notes are at most 5000 characters")
	}
	tag := slugify(req.Tag, 40)
	if tag == "" {
		tag = slugify(req.Name, 40)
	}
	if tag == "" {
		return Release{}, errors.New("the release needs a tag made of letters or numbers")
	}
	root, err := tx.CreateBucketIfNotExists([]byte(KeyReleases))
	if err != nil {
		return Release{}, err
	}
	b, err := root.CreateBucketIfNotExists([]byte(meta.ID))
	if err != nil {
		return Release{}, err
	}
	if b.Get([]byte(tag)) != nil {
		return Release{}, &mapAccessError{http.StatusConflict, "this map already has a release tagged " + tag}
	}
	topic, nodes, ok := readNodesBucketTx(tx, meta.ID)
	if !ok {
		return Release{}, errMapNotFound
	}
	r := Release{
		Tag: tag, Name: req.Name, Notes: strings.TrimSpace(req.Notes), Author: userId, CreatedAt: clock.Now(),
		Nodes: map[string]json.RawMessage{}, Heads: map[string]int{}, Edges: map[string]json.RawMessage{},
	}
	err = nodes.ForEach(func(k, v []byte) error {
		id := string(k)
		r.Nodes[id] = append(json.RawMessage{}, v...)
		versions, err := nodeVersionsTx(tx, id)
		if err != nil {
			return err
		}
		if h := headVersionTx(tx, meta.ID, id, versions); h > 0 {
			r.Heads[id] = h
		}
		return nil
	})
	if err != nil {
		return r, err
	}
	if edges := topic.Bucket([]byte(KeyEdges)); edges != nil {
		edges.ForEach(func(k, v []byte) error {
			r.Edges[string(k)] = append(json.RawMessage{}, v...)
			return nil
		})
	}
	data, err := json.Marshal(r)
	if err != nil {
		return r, err
	}
	return r, b.Put([]byte(tag), data)
}

// privateReleasesTx lists the tags of mapId's releases that froze nodes from
// private maps userId doesn't maintain. Making mapId public would publish them
// through those releases, even after the nodes were deleted from the live map,
// so fork entries the map has deleted count too.
func privateReleasesTx(tx *bolt.Tx, mapId, userId string) []string {
	root := tx.Bucket([]byte(KeyReleases))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return nil
	}
	entries := forkEntriesTx(tx, mapId)
	if len(entries) == 0 {
		return nil
	}
	private := map[string]bool{} // upstream map id -> private and not maintained by userId
	isPrivate := func(up string) bool {
		p, ok := private[up]
		if !ok {
			src, err := getMapMetaTx(tx, up)
			p = err == nil && src.Visibility == VisibilityPrivate && roleOnMapTx(tx, src, userId) < RoleMaintainer
			private[up] = p
		}
		return p
	}
	var out []string
	root.Bucket([]byte(mapId)).ForEach(func(k, v []byte) error {
		var r Release
		if json.Unmarshal(v, &r) != nil {
			return nil
		}
		for id := range r.Nodes {
			if e, ok := entries[id]; ok && isPrivate(e.Upstream) {
				out = append(out, string(k))
				break
			}
		}
		return nil
	})
	return out
}

func deleteReleaseTx(tx *bolt.Tx, mapId, tag string) error {
	if _, err := getReleaseTx(tx, mapId, tag); err != nil {
		return err
	}
	return tx.Bucket([]byte(KeyReleases)).Bucket([]byte(mapId)).Delete([]byte(tag))
}

// forgetReleasesTx drops a deleted map's releases.
func forgetReleasesTx(tx *bolt.Tx, mapId string) error {
	if root := tx.Bucket([]byte(KeyReleases)); root != nil && root.Bucket([]byte(mapId)) != nil {
		return root.DeleteBucket([]byte(mapId))
	}
	return nil
}

func releaseViewTx(tx *bolt.Tx, r Release) ReleaseView {
	v := ReleaseView{ReleaseSummary: releaseSummaryTx(tx, r), Nodes: []ReleaseNode{}, Edges: []ReleaseEdge{}}
	for id, raw := range r.Nodes {
		var n openapi.NodeData
		if json.Unmarshal(raw, &n) != nil {
			continue
		}
		v.Nodes = append(v.Nodes, ReleaseNode{ID: id, Title: n.Title, Description: n.Description, Links: linksOf(n), Version: r.Heads[id]})
	}
	sort.Slice(v.Nodes, func(i, j int) bool { return v.Nodes[i].ID < v.Nodes[j].ID })
	for id, raw := range r.Edges {
		var e openapi.Edge
		if json.Unmarshal(raw, &e) != nil {
			continue
		}
		v.Edges = append(v.Edges, ReleaseEdge{ID: id, Source: e.Source.Format(time.RFC3339Nano), Target: e.Target.Format(time.RFC3339Nano)})
	}
	sort.Slice(v.Edges, func(i, j int) bool { return v.Edges[i].ID < v.Edges[j].ID })
	return v
}

// ---------- handlers ----------

func (h mapHandlers) releases(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		return http.StatusOK, listReleasesTx(tx, meta.ID), nil
	})
}

func (h mapHandlers) createRelease(w http.ResponseWriter, r *http.Request) {
	var req NewRelease
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleMaintainer, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		rel, err := createReleaseTx(tx, h.clock, meta, req, userId)
		if err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, watchersTx(tx, meta), Notification{Kind: NoteReleaseCreated, Actor: userId, MapID: meta.ID, Text: rel.Name}); err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, releaseSummaryTx(tx, rel), nil
	})
}

func (h mapHandlers) release(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		rel, err := getReleaseTx(tx, meta.ID, mux.Vars(r)["tag"])
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, releaseViewTx(tx, rel), nil
	})
}

func (h mapHandlers) deleteRelease(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleMaintainer, true, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		return http.StatusNoContent, nil, deleteReleaseTx(tx, meta.ID, mux.Vars(r)["tag"])
	})
}
