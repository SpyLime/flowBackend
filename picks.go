package main

// Cherry-pick: copy a branch (some nodes, and by default everything below
// them) from any map you can see into a map you edit, without forking.
//
// Copies keep their node ids, so they share history and votes (D1) with the
// map they came from, and the copy remembers where it came from. Unlike a
// fork, a picked node doesn't mirror its source: it's held at the version it
// had when picked, and edits to either side stay on that side.

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

// PickRequest is the body of POST /api/v1/maps/{id}/pick, {id} being the map
// that gets the copies.
type PickRequest struct {
	From        string   `json:"from"`        // map to copy from
	NodeIds     []string `json:"nodeIds"`     // nodes to copy
	Descendants bool     `json:"descendants"` // also everything below them
	AttachTo    string   `json:"attachTo"`    // node in the target to hang the copies under; empty: leave them loose
	// Sync keeps the copies mirroring the source until edited here (the
	// default); false pins them at the version copied.
	Sync *bool `json:"sync,omitempty"`
}

// PickResult says what a cherry-pick did.
type PickResult struct {
	Added   []string `json:"added"`   // node ids copied
	Skipped []string `json:"skipped"` // already in the target
	Edges   int      `json:"edges"`   // connections copied or made
}

// descendantsTx is nodeIds plus every node reachable from them along edges in mapId.
func descendantsTx(tx *bolt.Tx, mapId string, nodeIds []string) map[string]bool {
	out := map[string]bool{}
	children := map[string][]string{}
	if t := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(mapId)); t != nil {
		if edges := t.Bucket([]byte(KeyEdges)); edges != nil {
			edges.ForEach(func(_, v []byte) error {
				var e openapi.Edge
				if json.Unmarshal(v, &e) == nil {
					s := e.Source.Format(time.RFC3339Nano)
					children[s] = append(children[s], e.Target.Format(time.RFC3339Nano))
				}
				return nil
			})
		}
	}
	queue := append([]string{}, nodeIds...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if out[id] {
			continue
		}
		out[id] = true
		queue = append(queue, children[id]...)
	}
	return out
}

// pickersOfTx lists the maps that picked nodes from mapId.
func pickersOfTx(tx *bolt.Tx, mapId string) []string {
	var out []string
	if root := tx.Bucket([]byte(KeyPickers)); root != nil && root.Bucket([]byte(mapId)) != nil {
		root.Bucket([]byte(mapId)).ForEach(func(k, _ []byte) error {
			out = append(out, string(k))
			return nil
		})
	}
	return out
}

func addPickerTx(tx *bolt.Tx, src, dst string) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyPickers))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(src))
	if err != nil {
		return err
	}
	return b.Put([]byte(dst), []byte("1"))
}

// forgetPickersTx drops a deleted map from the pickers index, both ways.
func forgetPickersTx(tx *bolt.Tx, mapId string) error {
	root := tx.Bucket([]byte(KeyPickers))
	if root == nil {
		return nil
	}
	if root.Bucket([]byte(mapId)) != nil {
		if err := root.DeleteBucket([]byte(mapId)); err != nil {
			return err
		}
	}
	return root.ForEach(func(k, v []byte) error {
		if v == nil {
			return root.Bucket(k).Delete([]byte(mapId))
		}
		return nil
	})
}

// followersOfTx lists the maps that may mirror mapId's nodes: its forks and
// the maps that picked nodes from it.
func followersOfTx(tx *bolt.Tx, mapId string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range append(forksOfTx(tx, mapId), pickersOfTx(tx, mapId)...) {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func pickTx(tx *bolt.Tx, src, dst MapMeta, req PickRequest) (PickResult, error) {
	res := PickResult{Added: []string{}, Skipped: []string{}}
	if src.ID == dst.ID {
		return res, errors.New("pick from another map")
	}
	if src.Visibility == VisibilityPrivate && dst.Visibility != VisibilityPrivate {
		return res, errors.New("nodes from a private map can only be copied into a private map")
	}
	if len(req.NodeIds) == 0 {
		return res, errors.New("pick at least one node")
	}
	if len(req.NodeIds) > 500 {
		return res, errors.New("pick at most 500 nodes at once")
	}
	srcTopic, srcNodes, ok := readNodesBucketTx(tx, src.ID)
	if !ok {
		return res, errMapNotFound
	}
	dstTopic, dstNodes, ok := readNodesBucketTx(tx, dst.ID)
	if !ok {
		return res, errMapNotFound
	}
	for _, id := range req.NodeIds {
		if srcNodes.Get([]byte(id)) == nil {
			return res, &mapAccessError{http.StatusNotFound, "that node isn't on the map you're copying from"}
		}
	}
	if req.AttachTo != "" && dstNodes.Get([]byte(req.AttachTo)) == nil {
		return res, &mapAccessError{http.StatusNotFound, "the node to attach to isn't on your map"}
	}

	picked := map[string]bool{}
	if req.Descendants {
		picked = descendantsTx(tx, src.ID, req.NodeIds)
	} else {
		for _, id := range req.NodeIds {
			picked[id] = true
		}
	}

	for id := range picked {
		if dstNodes.Get([]byte(id)) != nil {
			res.Skipped = append(res.Skipped, id)
			continue
		}
		var n openapi.NodeData
		if json.Unmarshal(srcNodes.Get([]byte(id)), &n) != nil {
			continue
		}
		n.Topic = dst.ID
		if err := writeNode(dstNodes, id, n); err != nil {
			return res, err
		}
		versions, err := nodeVersionsTx(tx, id)
		if err != nil {
			return res, err
		}
		// it mirrors the source until edited here, like a fork's nodes
		e := ForkEntry{Upstream: src.ID, Follow: req.Sync == nil || *req.Sync, Base: headVersionTx(tx, src.ID, id, versions)}
		if err := putForkEntryTx(tx, dst.ID, id, e); err != nil {
			return res, err
		}
		if err := addNodeCopyTx(tx, id, src.ID); err != nil {
			return res, err
		}
		if err := addNodeCopyTx(tx, id, dst.ID); err != nil {
			return res, err
		}
		res.Added = append(res.Added, id)
	}
	if len(res.Added) > 0 {
		if err := addPickerTx(tx, src.ID, dst.ID); err != nil {
			return res, err
		}
	}

	// connections between picked nodes come along; nodes with no picked
	// parent hang under AttachTo
	hasParent := map[string]bool{}
	dstEdges, err := dstTopic.CreateBucketIfNotExists([]byte(KeyEdges))
	if err != nil {
		return res, err
	}
	if srcEdges := srcTopic.Bucket([]byte(KeyEdges)); srcEdges != nil {
		err := srcEdges.ForEach(func(k, v []byte) error {
			var e openapi.Edge
			if json.Unmarshal(v, &e) != nil {
				return nil
			}
			s, t := e.Source.Format(time.RFC3339Nano), e.Target.Format(time.RFC3339Nano)
			if !picked[s] || !picked[t] {
				return nil
			}
			hasParent[t] = true
			if dstEdges.Get(k) != nil {
				return nil
			}
			res.Edges++
			return dstEdges.Put(k, v)
		})
		if err != nil {
			return res, err
		}
	}
	if req.AttachTo != "" {
		var at time.Time
		if at.UnmarshalText([]byte(req.AttachTo)) != nil {
			return res, errors.New("bad node to attach to")
		}
		for _, id := range res.Added {
			if hasParent[id] || id == req.AttachTo {
				continue
			}
			var to time.Time
			if to.UnmarshalText([]byte(id)) != nil {
				continue
			}
			edgeId := req.AttachTo + "-" + id
			if dstEdges.Get([]byte(edgeId)) != nil || dstEdges.Get([]byte(id+"-"+req.AttachTo)) != nil {
				continue
			}
			if _, err := postEdgeTx(dstTopic, openapi.Edge{Id: edgeId, Source: at, Target: to}); err != nil {
				return res, err
			}
			res.Edges++
		}
	}
	return res, nil
}

func (h mapHandlers) pick(w http.ResponseWriter, r *http.Request) {
	var req PickRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleEditor, true, func(tx *bolt.Tx, dst MapMeta, _ int, userId string) (int, interface{}, error) {
		src, _, err := checkMapAccessTx(tx, req.From, userId, RoleNone)
		if err != nil {
			return 0, nil, err
		}
		res, err := pickTx(tx, src, dst, req)
		if err != nil {
			return 0, nil, err
		}
		if len(res.Added) > 0 {
			dst.UpdatedAt = h.clock.Now()
			if err := putMapMetaTx(tx, dst); err != nil {
				return 0, nil, err
			}
		}
		return http.StatusOK, res, nil
	})
}
