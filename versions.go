package main

// Phase 2 of maps as repos: every change to a node's content is kept as a
// numbered version, so a node has a history and a map knows who contributed
// what. The current node record in topics/<map>/nodes stays the live copy;
// versions are an append-only log beside it:
//
//	nodeversions/<nodeId>/<n, zero padded> -> NodeVersion
//
// Votes are not versioned: they belong to the node, not to an edit.

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

const KeyNodeVersions = "nodeversions"

// What a version did.
const (
	VersionImported     = "imported"      // existed before versions; v1 of every old node
	VersionCreated      = "created"       // node made
	VersionEdited       = "edited"        // title or description changed
	VersionVideoAdded   = "video-added"   // a video link was added
	VersionVideoRemoved = "video-removed" // a video link was removed
	VersionResolved     = "resolved"      // a pull request conflict settled on top of upstream's version
)

// NodeVersion is one saved state of a node: its content after the change,
// who made the change and what kind of change it was.
type NodeVersion struct {
	N           int                      `json:"n"`
	Parent      int                      `json:"parent,omitempty"`
	MapID       string                   `json:"mapId"`
	Kind        string                   `json:"kind"`
	Author      openapi.UserIdentifier   `json:"author"`
	CreatedAt   time.Time                `json:"createdAt"`
	Title       string                   `json:"title"`
	Description string                   `json:"description,omitempty"`
	Links       []string                 `json:"links,omitempty"`
	Video       string                   `json:"video,omitempty"`         // the link added or removed
	Legacy      []openapi.UserIdentifier `json:"legacyEditors,omitempty"` // imported: people who edited before versions
}

func versionKey(n int) []byte { return []byte(fmt.Sprintf("%08d", n)) }

func linksOf(node openapi.NodeData) []string {
	out := make([]string, 0, len(node.YoutubeLinks))
	for _, l := range node.YoutubeLinks {
		out = append(out, l.Link)
	}
	return out
}

// recordVersionTx appends a version holding node's current content.
// nodeId is the node's key in topics/<map>/nodes.
func recordVersionTx(tx *bolt.Tx, at time.Time, mapId, nodeId string, node openapi.NodeData, author openapi.UserIdentifier, kind, video string) (NodeVersion, error) {
	return recordVersionOnTx(tx, at, mapId, nodeId, node, author, kind, video, -1)
}

// recordVersionOnTx records a version built on parent, or, when parent < 0, on
// the version the map shows now. The new version becomes the map's head.
func recordVersionOnTx(tx *bolt.Tx, at time.Time, mapId, nodeId string, node openapi.NodeData, author openapi.UserIdentifier, kind, video string, parent int) (NodeVersion, error) {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyNodeVersions))
	if err != nil {
		return NodeVersion{}, err
	}
	b, err := root.CreateBucketIfNotExists([]byte(nodeId))
	if err != nil {
		return NodeVersion{}, err
	}
	last := 0
	if k, _ := b.Cursor().Last(); k != nil {
		fmt.Sscanf(string(k), "%d", &last)
	}
	if parent < 0 && last == 0 {
		parent = 0
	}
	if parent < 0 {
		existing, err := nodeVersionsTx(tx, nodeId)
		if err != nil {
			return NodeVersion{}, err
		}
		parent = headVersionTx(tx, mapId, nodeId, existing)
	}
	v := NodeVersion{
		N:           last + 1,
		Parent:      parent,
		MapID:       mapId,
		Kind:        kind,
		Author:      author,
		CreatedAt:   at,
		Title:       node.Title,
		Description: node.Description,
		Links:       linksOf(node),
		Video:       video,
	}
	data, err := json.Marshal(v)
	if err != nil {
		return v, err
	}
	if err = b.Put(versionKey(v.N), data); err != nil {
		return v, err
	}
	return v, setHeadTx(tx, mapId, nodeId, v.N)
}

// nodeVersionsTx returns a node's versions, oldest first.
func nodeVersionsTx(tx *bolt.Tx, nodeId string) ([]NodeVersion, error) {
	var out []NodeVersion
	root := tx.Bucket([]byte(KeyNodeVersions))
	if root == nil {
		return out, nil
	}
	b := root.Bucket([]byte(nodeId))
	if b == nil {
		return out, nil
	}
	err := b.ForEach(func(_, v []byte) error {
		var nv NodeVersion
		if err := json.Unmarshal(v, &nv); err != nil {
			return err
		}
		out = append(out, nv)
		return nil
	})
	return out, err
}

// migrateVersionsTx gives every node that has no history a v1 "imported"
// version: its current content, authored by its creator, remembering the
// people who edited it before versions existed. Safe to run repeatedly.
func migrateVersionsTx(tx *bolt.Tx) error {
	topics := tx.Bucket([]byte(KeyTopics))
	if topics == nil {
		return nil
	}
	root, err := tx.CreateBucketIfNotExists([]byte(KeyNodeVersions))
	if err != nil {
		return err
	}
	return topics.ForEachBucket(func(mapId []byte) error {
		nodes := topics.Bucket(mapId).Bucket([]byte(KeyNodes))
		if nodes == nil {
			return nil
		}
		type pending struct {
			key  string
			node openapi.NodeData
		}
		var todo []pending
		if err := nodes.ForEach(func(k, v []byte) error {
			if root.Bucket(k) != nil {
				return nil
			}
			var node openapi.NodeData
			if err := json.Unmarshal(v, &node); err != nil {
				return nil // skip a record we can't read rather than fail startup
			}
			if node.Id.IsZero() {
				return nil
			}
			todo = append(todo, pending{string(k), node})
			return nil
		}); err != nil {
			return err
		}
		for _, p := range todo {
			node := p.node
			v, err := recordVersionTx(tx, node.Id, string(mapId), p.key, node, node.CreatedBy, VersionImported, "")
			if err != nil {
				return err
			}
			if len(node.EditedBy) > 0 {
				v.Legacy = node.EditedBy
				data, err := json.Marshal(v)
				if err != nil {
					return err
				}
				if err := root.Bucket([]byte(p.key)).Put(versionKey(v.N), data); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// ---------- contributors ----------

// Contributor is someone who made at least one version of a node now in the map.
type Contributor struct {
	User     UserRef  `json:"user"`
	Versions int      `json:"versions"` // changes they made
	Created  int      `json:"created"`  // nodes they created
	Nodes    []string `json:"nodes"`    // ids of nodes they created or changed
}

// contributorsTx lists everyone who shaped the map's current nodes, most
// changes first. Imported nodes credit their creator, their earlier editors
// and the people who added their videos.
func contributorsTx(tx *bolt.Tx, mapId string) ([]Contributor, error) {
	topic := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(mapId))
	if topic == nil || topic.Bucket([]byte(KeyNodes)) == nil {
		return []Contributor{}, nil
	}
	byUser := map[string]*Contributor{}
	touched := map[string]map[string]bool{}
	credit := func(u openapi.UserIdentifier, nodeId string, created bool) {
		if u.Id == "" {
			return
		}
		c := byUser[u.Id]
		if c == nil {
			c = &Contributor{User: userRefTx(tx, u.Id)}
			if c.User.Name == "" {
				c.User.Name = u.Username
			}
			byUser[u.Id] = c
			touched[u.Id] = map[string]bool{}
		}
		c.Versions++
		if created {
			c.Created++
		}
		if !touched[u.Id][nodeId] {
			touched[u.Id][nodeId] = true
			c.Nodes = append(c.Nodes, nodeId)
		}
	}
	err := topic.Bucket([]byte(KeyNodes)).ForEach(func(k, v []byte) error {
		nodeId := string(k)
		all, err := nodeVersionsTx(tx, nodeId)
		if err != nil {
			return err
		}
		line := lineageTx(tx, mapId, nodeId, all)
		versions := make([]NodeVersion, len(line)) // oldest first
		for i, v := range line {
			versions[len(line)-1-i] = v
		}
		if len(versions) == 0 { // not migrated yet: fall back to the node record
			var node openapi.NodeData
			if json.Unmarshal(v, &node) == nil {
				credit(node.CreatedBy, nodeId, true)
			}
			return nil
		}
		for _, ver := range versions {
			credit(ver.Author, nodeId, ver.Kind == VersionCreated || ver.Kind == VersionImported)
			for _, e := range ver.Legacy {
				credit(e, nodeId, false)
			}
		}
		if versions[0].Kind == VersionImported {
			var node openapi.NodeData
			if json.Unmarshal(v, &node) == nil {
				for _, l := range node.YoutubeLinks {
					if l.DateAdded.IsZero() || !l.DateAdded.After(versions[0].CreatedAt) {
						credit(l.AddedBy, nodeId, false)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]Contributor, 0, len(byUser))
	for _, c := range byUser {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Versions != out[j].Versions {
			return out[i].Versions > out[j].Versions
		}
		return out[i].User.Handle < out[j].User.Handle
	})
	return out, nil
}

// NodeHistoryEntry is a version as the history view shows it.
type NodeHistoryEntry struct {
	NodeVersion
	AuthorRef UserRef `json:"authorRef"`
}

// nodeHistoryTx returns a node's versions newest first, with authors resolved.
func nodeHistoryTx(tx *bolt.Tx, mapId, nodeId string) ([]NodeHistoryEntry, error) {
	topic := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(mapId))
	held := topic != nil && topic.Bucket([]byte(KeyNodes)) != nil && topic.Bucket([]byte(KeyNodes)).Get([]byte(nodeId)) != nil
	if topic == nil || (!held && !mergedAwayTx(tx, mapId, nodeId)) { // a node merged away keeps its history
		return nil, errMapNotFound
	}
	all, err := nodeVersionsTx(tx, nodeId)
	if err != nil {
		return nil, err
	}
	versions := lineageTx(tx, mapId, nodeId, all) // newest first
	out := make([]NodeHistoryEntry, 0, len(versions))
	for i := range versions {
		ref := userRefTx(tx, versions[i].Author.Id)
		if ref.Name == "" {
			ref.Name = versions[i].Author.Username
		}
		// people show by handle, so the history names editors from before versions by theirs too
		for j := range versions[i].Legacy {
			if id := versions[i].Legacy[j].Id; id != "" {
				versions[i].Legacy[j].Handle = handleOfTx(tx, id)
			}
		}
		out = append(out, NodeHistoryEntry{NodeVersion: versions[i], AuthorRef: ref})
	}
	return out, nil
}
