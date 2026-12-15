package main

// Building a map from a document an AI wrote. Chatbots without tools write the
// JSON below and the person pastes it into the site; the MCP tools (later)
// send the same document. Nothing is saved until the person (or the tool)
// imports it, and the preview shows exactly what would be made.
//
//	{
//	  "title": "Closed guard",                // for a new map
//	  "description": "...", "tags": ["bjj"],
//	  "nodes": [
//	    {"key": "guard", "title": "Closed guard", "description": "...",
//	     "videos": ["https://youtu.be/..."], "parents": []},
//	    {"key": "armbar", "title": "Armbar", "parents": ["guard"]}
//	  ]
//	}
//
// Nodes without parents go under the map's first node, or under the node the
// import is added to. A node may have several parents; loops are refused.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

const (
	VersionAI = "ai" // node made by an AI-built import

	maxImportNodes       = 200
	maxImportVideos      = 300 // in one import, all nodes together
	maxVideosPerNode     = 10
	maxImportKey         = 60
	maxImportTitle       = 200
	maxImportDescription = 5000
	maxImportText        = 1 << 20
)

var (
	rateAIMap        = rateRule{Name: "ai-map", Max: 10, Window: 24 * time.Hour, What: "maps built from AI imports"}
	rateImport       = rateRule{Name: "import", Max: 30, Window: time.Hour, What: "imports"}
	rateImportCheck  = rateRule{Name: "import-preview", Max: 60, Window: time.Hour, What: "import previews"}
	errNothingToRead = errors.New("couldn't find a map in that text: paste the JSON the AI wrote, starting with {")
)

type ImportDoc struct {
	Title       string       `json:"title"`
	Description string       `json:"description,omitempty"`
	Tags        []string     `json:"tags,omitempty"`
	Nodes       []ImportNode `json:"nodes"`
}

type ImportNode struct {
	Key         string   `json:"key"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Videos      []string `json:"videos,omitempty"`
	Parents     []string `json:"parents,omitempty"`
}

// ImportRequest is the body of the preview and import endpoints: either the
// text as pasted (prose and ``` fences around the JSON are fine) or the document.
type ImportRequest struct {
	Text  string     `json:"text,omitempty"`
	Doc   *ImportDoc `json:"doc,omitempty"`
	Under string     `json:"under,omitempty"` // adding to a map: the node to hang it under; empty: the first node
}

type ImportProblem struct {
	Where   string `json:"where"` // e.g. `node "armbar"`, or "" for the whole document
	Message string `json:"message"`
}

type ImportVideo struct {
	Link   string `json:"link"`             // as written
	Stored string `json:"stored,omitempty"` // as it would be saved
	OK     bool   `json:"ok"`
	Title  string `json:"title,omitempty"` // YouTube's title, when it was found
	Note   string `json:"note,omitempty"`  // why it will be left out, or that it couldn't be checked
}

type ImportPreviewNode struct {
	Key         string        `json:"key"`
	Title       string        `json:"title"`
	Description string        `json:"description,omitempty"`
	Parents     []string      `json:"parents"`
	Videos      []ImportVideo `json:"videos"`
}

type ImportPreview struct {
	Title       string              `json:"title"`
	Description string              `json:"description,omitempty"`
	Tags        []string            `json:"tags"`
	Nodes       []ImportPreviewNode `json:"nodes"` // parents before children
	Links       int                 `json:"links"`
	Videos      int                 `json:"videos"`  // that will be saved
	Dropped     int                 `json:"dropped"` // videos left out
	Errors      []ImportProblem     `json:"errors"`  // any error blocks the import
	Warnings    []ImportProblem     `json:"warnings"`
}

type ImportResult struct {
	Map     MapDetail     `json:"map"`
	Nodes   int           `json:"nodes"`
	Links   int           `json:"links"`
	Videos  int           `json:"videos"`
	Dropped []ImportVideo `json:"dropped"`
}

// readImportDoc finds and decodes the JSON in what was pasted.
func readImportDoc(req ImportRequest) (ImportDoc, error) {
	if req.Doc != nil {
		return *req.Doc, nil
	}
	text := req.Text
	if len(text) > maxImportText {
		return ImportDoc{}, fmt.Errorf("that's too long to import (over %d KB)", maxImportText>>10)
	}
	start, end := strings.Index(text, "{"), strings.LastIndex(text, "}")
	if start < 0 || end < start {
		return ImportDoc{}, errNothingToRead
	}
	var doc ImportDoc
	if err := json.Unmarshal([]byte(text[start:end+1]), &doc); err != nil {
		var se *json.SyntaxError
		if errors.As(err, &se) {
			line := strings.Count(text[start:start+int(se.Offset)], "\n") + strings.Count(text[:start], "\n") + 1
			return doc, fmt.Errorf("the JSON has a mistake near line %d: %v", line, se)
		}
		return doc, fmt.Errorf("the JSON isn't in the expected shape: %v", err)
	}
	return doc, nil
}

// checkImport validates doc and checks its videos, without saving anything.
// newMap: the title is required (it names the new map).
func checkImport(doc ImportDoc, newMap bool) ImportPreview {
	p := ImportPreview{Title: strings.TrimSpace(doc.Title), Description: strings.TrimSpace(doc.Description),
		Tags: normalizeTags(doc.Tags), Nodes: []ImportPreviewNode{}, Errors: []ImportProblem{}, Warnings: []ImportProblem{}}
	fail := func(where, f string, a ...interface{}) {
		p.Errors = append(p.Errors, ImportProblem{where, fmt.Sprintf(f, a...)})
	}
	warn := func(where, f string, a ...interface{}) {
		p.Warnings = append(p.Warnings, ImportProblem{where, fmt.Sprintf(f, a...)})
	}
	if newMap && p.Title == "" {
		fail("", "the map needs a title")
	}
	if len([]rune(p.Title)) > maxImportTitle {
		fail("", "the map's title is longer than %d characters", maxImportTitle)
	}
	if len(doc.Nodes) == 0 {
		fail("", "there are no nodes")
	}
	if len(doc.Nodes) > maxImportNodes {
		fail("", "there are %d nodes; one import can add at most %d", len(doc.Nodes), maxImportNodes)
		return p
	}

	// keys, titles, descriptions
	byKey := map[string]int{}
	for i, n := range doc.Nodes {
		key := strings.TrimSpace(n.Key)
		where := fmt.Sprintf("node %d", i+1)
		if key != "" {
			where = fmt.Sprintf("node %q", key)
		}
		switch {
		case key == "":
			fail(where, "has no key")
		case len(key) > maxImportKey:
			fail(where, "key is longer than %d characters", maxImportKey)
		default:
			if _, dup := byKey[key]; dup {
				fail(where, "key is used by more than one node")
			} else {
				byKey[key] = i
			}
		}
		title := strings.TrimSpace(n.Title)
		if title == "" {
			fail(where, "has no title")
		} else if len([]rune(title)) > maxImportTitle {
			fail(where, "title is longer than %d characters", maxImportTitle)
		}
		if len([]rune(n.Description)) > maxImportDescription {
			fail(where, "description is longer than %d characters", maxImportDescription)
		}
		if len(n.Videos) > maxVideosPerNode {
			fail(where, "has %d videos; at most %d per node", len(n.Videos), maxVideosPerNode)
		}
	}

	// parents
	parents := make([][]string, len(doc.Nodes))
	for i, n := range doc.Nodes {
		key := strings.TrimSpace(n.Key)
		seen := map[string]bool{}
		for _, raw := range n.Parents {
			pk := strings.TrimSpace(raw)
			switch {
			case pk == "" || seen[pk]:
				continue
			case pk == key:
				fail(fmt.Sprintf("node %q", key), "lists itself as a parent")
			default:
				if _, ok := byKey[pk]; !ok {
					fail(fmt.Sprintf("node %q", key), "has parent %q, which isn't a node in this document", pk)
					continue
				}
				seen[pk] = true
				parents[i] = append(parents[i], pk)
			}
		}
	}
	if len(p.Errors) > 0 {
		return p
	}

	// order parents before children; anything left over is in a loop
	order := make([]int, 0, len(doc.Nodes))
	placed := map[string]bool{}
	for len(order) < len(doc.Nodes) {
		progress := false
		for i, n := range doc.Nodes {
			key := strings.TrimSpace(n.Key)
			if placed[key] {
				continue
			}
			ready := true
			for _, pk := range parents[i] {
				if !placed[pk] {
					ready = false
					break
				}
			}
			if ready {
				placed[key] = true
				order = append(order, i)
				progress = true
			}
		}
		if !progress {
			var stuck []string
			for _, n := range doc.Nodes {
				if k := strings.TrimSpace(n.Key); !placed[k] {
					stuck = append(stuck, fmt.Sprintf("%q", k))
				}
			}
			fail("", "these nodes are each other's parents in a loop: %s", strings.Join(stuck, ", "))
			return p
		}
	}

	// videos
	type job struct{ node, video int }
	var jobs []job
	total := 0
	for _, i := range order {
		n := doc.Nodes[i]
		pn := ImportPreviewNode{Key: strings.TrimSpace(n.Key), Title: strings.TrimSpace(n.Title),
			Description: strings.TrimSpace(n.Description), Parents: parents[i], Videos: []ImportVideo{}}
		if pn.Parents == nil {
			pn.Parents = []string{}
		}
		stored := map[string]bool{}
		for _, link := range n.Videos {
			link = strings.TrimSpace(link)
			if link == "" {
				continue
			}
			v := ImportVideo{Link: link}
			if s, ok := storedYouTubeLink(link); !ok {
				v.Note = "not a YouTube video link"
			} else if stored[s] {
				continue
			} else {
				stored[s] = true
				v.Stored = s
				total++
				if total > maxImportVideos {
					v.Note = fmt.Sprintf("over the limit of %d videos in one import", maxImportVideos)
					v.Stored = ""
				} else {
					jobs = append(jobs, job{len(p.Nodes), len(pn.Videos)})
				}
			}
			pn.Videos = append(pn.Videos, v)
		}
		p.Nodes = append(p.Nodes, pn)
		p.Links += len(pn.Parents)
		if len(pn.Parents) == 0 {
			p.Links++ // under the starting node
		}
	}
	links := make([]string, len(jobs))
	for i, j := range jobs {
		links[i] = p.Nodes[j.node].Videos[j.video].Stored
	}
	results := checkVideos(links)
	for i, j := range jobs {
		v := &p.Nodes[j.node].Videos[j.video]
		r := results[i]
		v.Title = r.Title
		switch {
		case r.Err != nil:
			v.OK = true
			v.Note = "couldn't reach YouTube to check this one; it will be added as written"
		case !r.Found:
			v.Note = "YouTube has no video at this link"
		default:
			v.OK = true
		}
	}
	for _, n := range p.Nodes {
		for _, v := range n.Videos {
			if v.OK {
				p.Videos++
			} else {
				p.Dropped++
				warn(fmt.Sprintf("node %q", n.Key), "video %s will be left out: %s", v.Link, v.Note)
			}
		}
	}
	return p
}

// nodeIdAfter is a node id (a time) after both now and prev that no node uses yet.
func nodeIdAfter(tx *bolt.Tx, nodes *bolt.Bucket, now, prev time.Time) time.Time {
	id := now
	if !id.After(prev) {
		id = prev.Add(time.Microsecond)
	}
	versions := tx.Bucket([]byte(KeyNodeVersions))
	for {
		key, _ := id.MarshalText()
		if nodes.Get(key) == nil && (versions == nil || versions.Bucket(key) == nil) {
			return id
		}
		id = id.Add(time.Microsecond)
	}
}

// writeImportTx adds the checked nodes to mapId, under the node anchor.
func writeImportTx(tx *bolt.Tx, clock Clock, mapId, anchor string, p ImportPreview, user openapi.User) (ImportResult, error) {
	res := ImportResult{Dropped: []ImportVideo{}}
	topic := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(mapId))
	if topic == nil {
		return res, errors.New("can't find the map's nodes")
	}
	nodes := topic.Bucket([]byte(KeyNodes))
	anchorId, err := time.Parse(time.RFC3339Nano, anchor)
	if err != nil || nodes.Get([]byte(anchor)) == nil {
		return res, &mapAccessError{http.StatusBadRequest, "that node isn't on this map"}
	}
	author := openapi.UserIdentifier{Id: user.Id, Username: user.Username}
	now := clock.Now()
	prev := now
	ids := map[string]time.Time{}
	for _, pn := range p.Nodes {
		id := nodeIdAfter(tx, nodes, now, prev)
		prev = id
		ids[pn.Key] = id
		node := openapi.NodeData{Id: id, Title: pn.Title, Topic: mapId, Description: pn.Description, CreatedBy: author}
		for _, v := range pn.Videos {
			if !v.OK {
				res.Dropped = append(res.Dropped, v)
				continue
			}
			node.YoutubeLinks = append(node.YoutubeLinks, openapi.LinkData{Link: v.Stored, AddedBy: author, DateAdded: now})
		}
		key, _ := id.MarshalText()
		data, err := json.Marshal(node)
		if err != nil {
			return res, err
		}
		if err = nodes.Put(key, data); err != nil {
			return res, err
		}
		if _, err = recordVersionTx(tx, id, mapId, string(key), node, author, VersionAI, ""); err != nil {
			return res, err
		}
		if err = userNodeCreatedTx(tx, user.Id, node); err != nil {
			return res, err
		}
		for _, l := range node.YoutubeLinks {
			if err = userVideoEditTx(tx, clock, user.Id, openapi.NodeData{YoutubeLinks: []openapi.LinkData{{Link: l.Link, Votes: 1}}}); err != nil {
				return res, err
			}
			res.Videos++
		}
		from := []time.Time{anchorId}
		if len(pn.Parents) > 0 {
			from = from[:0]
			for _, pk := range pn.Parents {
				from = append(from, ids[pk])
			}
		}
		for _, src := range from {
			edge := openapi.Edge{Id: src.Format(time.RFC3339Nano) + "-" + id.Format(time.RFC3339Nano), Source: src, Target: id}
			if _, err = postEdgeTx(topic, edge); err != nil {
				return res, err
			}
			res.Links++
		}
		res.Nodes++
	}
	return res, nil
}

// ---------- handlers ----------

func (h mapHandlers) decodeImport(w http.ResponseWriter, r *http.Request) (ImportRequest, ImportDoc, bool) {
	var req ImportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxImportText+4096)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("couldn't read the request: %v", err))
		return req, ImportDoc{}, false
	}
	doc, err := readImportDoc(req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return req, doc, false
	}
	return req, doc, true
}

// POST /api/v1/import/preview?into=<mapId>: what an import would make; saves nothing.
func (h mapHandlers) importPreview(w http.ResponseWriter, r *http.Request) {
	if requestUserId(r) == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in to import a map"))
		return
	}
	if !h.allow(w, r, rateImportCheck) {
		return
	}
	_, doc, ok := h.decodeImport(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, checkImport(doc, r.URL.Query().Get("into") == ""))
}

// POST /api/v1/import: a new private map built from the document.
func (h mapHandlers) importNewMap(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in to import a map"))
		return
	}
	_, doc, ok := h.decodeImport(w, r)
	if !ok {
		return
	}
	p := checkImport(doc, true)
	if len(p.Errors) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "the import has problems to fix first", "preview": p})
		return
	}
	if !h.allow(w, r, rateAIMap) {
		return
	}
	var res ImportResult
	err := h.db.Update(func(tx *bolt.Tx) error {
		user, err := getUserRx(tx, userId)
		if err != nil {
			return &mapAccessError{http.StatusUnauthorized, "unknown user"}
		}
		meta, err := createMapTx(tx, h.clock, "", NewMapRequest{Title: p.Title, Description: p.Description,
			Tags: p.Tags, Visibility: VisibilityPrivate}, user)
		if err != nil {
			return err
		}
		first := firstNodeKeyTx(tx, meta.ID)
		if res, err = writeImportTx(tx, h.clock, meta.ID, first, p, user); err != nil {
			return err
		}
		res.Map = detailTx(tx, meta, roleOnMapTx(tx, meta, userId), userId)
		return nil
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

// POST /api/v1/maps/{id}/import: add the document's nodes to a map you can edit.
func (h mapHandlers) importIntoMap(w http.ResponseWriter, r *http.Request) {
	if requestUserId(r) == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in to import"))
		return
	}
	req, doc, ok := h.decodeImport(w, r)
	if !ok {
		return
	}
	p := checkImport(doc, false)
	if len(p.Errors) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "the import has problems to fix first", "preview": p})
		return
	}
	if !h.allow(w, r, rateImport) {
		return
	}
	mapId := ""
	h.withMap(w, r, RoleEditor, true, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		user, err := getUserRx(tx, userId)
		if err != nil {
			return 0, nil, &mapAccessError{http.StatusUnauthorized, "unknown user"}
		}
		anchor := req.Under
		if anchor == "" {
			anchor = firstNodeKeyTx(tx, meta.ID)
		}
		res, err := writeImportTx(tx, h.clock, meta.ID, anchor, p, user)
		if err != nil {
			return 0, nil, err
		}
		res.Map = detailTx(tx, meta, role, userId)
		mapId = meta.ID
		return http.StatusCreated, res, nil
	})
	if mapId != "" {
		touchMap(h.db, h.clock, mapId, requestUserId(r))
	}
}

// firstNodeKeyTx is the key of a map's earliest node, where a new map starts.
func firstNodeKeyTx(tx *bolt.Tx, mapId string) string {
	topics := tx.Bucket([]byte(KeyTopics))
	if topics == nil || topics.Bucket([]byte(mapId)) == nil || topics.Bucket([]byte(mapId)).Bucket([]byte(KeyNodes)) == nil {
		return ""
	}
	k, _ := topics.Bucket([]byte(mapId)).Bucket([]byte(KeyNodes)).Cursor().First()
	return string(k)
}
