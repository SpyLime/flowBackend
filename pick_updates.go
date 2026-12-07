package main

// Pick updates: nodes cherry-picked into a map mirror the map they came from
// until edited, like a fork's nodes. Once edited (or picked before picks
// mirrored), they're pinned at a version; when the source changes one since,
// the picking map can take the new version (and mirror again), keep its own,
// or combine them, node by node. Nothing else from the source map comes along.

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

// PickUpdate is one picked node whose source map has changed it.
type PickUpdate struct {
	NodeChange
	From *MapPointer `json:"from"` // the map it was picked from
}

// pickedEntryTx is mapId's record of a node picked from another map: not a
// node of the map it was forked from, not mirrored, not removed.
func pickedEntryTx(tx *bolt.Tx, meta MapMeta, nodeId string) (ForkEntry, bool) {
	e, ok := forkEntryTx(tx, meta.ID, nodeId)
	if !ok || e.Follow || e.Removed || e.Upstream == "" || e.Upstream == meta.ForkedFrom {
		return e, false
	}
	return e, true
}

// pickUpdateTx says whether nodeId's source changed it since it was picked.
func pickUpdateTx(tx *bolt.Tx, meta MapMeta, nodeId, userId string) (PickUpdate, bool, error) {
	e, ok := pickedEntryTx(tx, meta, nodeId)
	if !ok {
		return PickUpdate{}, false, nil
	}
	// only sources the person can still see
	if _, _, err := checkMapAccessTx(tx, e.Upstream, userId, RoleNone); err != nil {
		return PickUpdate{}, false, nil
	}
	_, up, ok := readNodeTx(tx, e.Upstream, nodeId)
	if !ok {
		return PickUpdate{}, false, nil // gone at the source: yours stays as it is
	}
	_, node, ok := readNodeTx(tx, meta.ID, nodeId)
	if !ok {
		return PickUpdate{}, false, nil
	}
	versions, err := nodeVersionsTx(tx, nodeId)
	if err != nil {
		return PickUpdate{}, false, err
	}
	theirs := headVersionTx(tx, e.Upstream, nodeId, versions)
	if theirs == e.Base {
		return PickUpdate{}, false, nil
	}
	mine := ownHeadTx(tx, meta.ID, nodeId, versions)
	edited := mine != 0 && mine != e.Base
	if edited && mine == theirs {
		return PickUpdate{}, false, nil
	}
	c := NodeChange{
		Kind: ChangeEdited, NodeID: nodeId,
		Before: contentOf(up, theirs),
		After:  contentOf(node, headVersionTx(tx, meta.ID, nodeId, versions)),
		Base:   versionContent(versions, e.Base),
	}
	if edited {
		c.Conflict = ConflictUpstreamChanged
	}
	return PickUpdate{NodeChange: c, From: mapPointerTx(tx, e.Upstream, userId)}, true, nil
}

// pickUpdatesTx lists meta's picked nodes whose source has changed them.
func pickUpdatesTx(tx *bolt.Tx, meta MapMeta, userId string) ([]PickUpdate, error) {
	out := []PickUpdate{}
	for nodeId := range forkEntriesTx(tx, meta.ID) {
		u, ok, err := pickUpdateTx(tx, meta, nodeId, userId)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].After, out[j].After
		if a != nil && b != nil && a.Title != b.Title {
			return a.Title < b.Title
		}
		return out[i].NodeID < out[j].NodeID
	})
	return out, nil
}

// resolvePickTx settles one update: "theirs" takes the source's version,
// "mine" keeps this map's, "edit" saves a combination. Either way the node
// stays pinned at the source's current version, so it only shows up again
// when the source changes it again.
func resolvePickTx(tx *bolt.Tx, clock Clock, meta MapMeta, user openapi.User, req ResolveRequest) error {
	u, ok, err := pickUpdateTx(tx, meta, req.NodeID, user.Id)
	if err != nil {
		return err
	}
	if !ok {
		return &mapAccessError{http.StatusNotFound, "no update for that node"}
	}
	e, _ := forkEntryTx(tx, meta.ID, req.NodeID)
	nodes, node, _ := readNodeTx(tx, meta.ID, req.NodeID)
	_, up, _ := readNodeTx(tx, e.Upstream, req.NodeID)
	versions, err := nodeVersionsTx(tx, req.NodeID)
	if err != nil {
		return err
	}
	theirs := headVersionTx(tx, e.Upstream, req.NodeID, versions)
	author := openapi.UserIdentifier{Id: user.Id, Username: user.Username}

	switch req.Choice {
	case "theirs":
		node.Title, node.Description, node.YoutubeLinks = up.Title, up.Description, up.YoutubeLinks
		if err := writeNode(nodes, req.NodeID, node); err != nil {
			return err
		}
		if err := dropHeadTx(tx, meta.ID, req.NodeID); err != nil {
			return err
		}
		e.Follow = true // back to mirroring the source
		if err := addPickerTx(tx, e.Upstream, meta.ID); err != nil {
			return err
		}
	case "mine", "edit":
		if req.Choice == "edit" {
			if strings.TrimSpace(req.Title) == "" {
				return errors.New("a node needs a title")
			}
			node.Title, node.Description = strings.TrimSpace(req.Title), strings.TrimSpace(req.Description)
			if err := writeNode(nodes, req.NodeID, node); err != nil {
				return err
			}
		} else if u.Conflict == "" {
			// never edited here: what it showed was the version picked
			if b := u.Base; b != nil {
				node.Title, node.Description = b.Title, b.Description
			}
		}
		if _, err := recordVersionOnTx(tx, clock.Now(), meta.ID, req.NodeID, node, author, VersionResolved, "", theirs); err != nil {
			return err
		}
	default:
		return errors.New("choose mine, theirs or edit")
	}
	e.Base = theirs
	if err := putForkEntryTx(tx, meta.ID, req.NodeID, e); err != nil {
		return err
	}
	return propagateTx(tx, meta.ID, req.NodeID, map[string]bool{})
}

// ---------- handlers ----------

// pickUpdates lists picked nodes whose source changed them, for editors.
func (h mapHandlers) pickUpdates(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleEditor, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		out, err := pickUpdatesTx(tx, meta, userId)
		return http.StatusOK, out, err
	})
}

// resolvePick settles one picked node's update; returns the updates left.
func (h mapHandlers) resolvePick(w http.ResponseWriter, r *http.Request) {
	var req ResolveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleEditor, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		user, err := getUserRx(tx, userId)
		if err != nil {
			return 0, nil, &mapAccessError{http.StatusUnauthorized, "unknown user"}
		}
		if err := resolvePickTx(tx, h.clock, meta, user, req); err != nil {
			return 0, nil, err
		}
		out, err := pickUpdatesTx(tx, meta, userId)
		return http.StatusOK, out, err
	})
}

// PickSource is a map this one picked nodes from.
type PickSource struct {
	Map      *MapPointer `json:"map"`
	Picked   int         `json:"picked"`             // nodes held from it
	Synced   int         `json:"synced"`             // of which still mirror it
	Edited   int         `json:"edited"`             // nodes edited here a pull request could propose
	OpenPull int         `json:"openPull,omitempty"` // this map's open pull request to it
}

// pickSourcesTx lists the maps meta picked nodes from that userId can see.
func pickSourcesTx(tx *bolt.Tx, meta MapMeta, userId string) ([]PickSource, error) {
	by := map[string]*PickSource{}
	for _, e := range forkEntriesTx(tx, meta.ID) {
		if e.Removed || e.Upstream == "" || e.Upstream == meta.ForkedFrom {
			continue
		}
		s := by[e.Upstream]
		if s == nil {
			if _, _, err := checkMapAccessTx(tx, e.Upstream, userId, RoleNone); err != nil {
				continue
			}
			s = &PickSource{Map: mapPointerTx(tx, e.Upstream, userId)}
			by[e.Upstream] = s
		}
		s.Picked++
		if e.Follow {
			s.Synced++
		}
	}
	out := []PickSource{}
	for src, s := range by {
		c, err := changesTx(tx, meta.ID, src, true)
		if err != nil && err != errMapNotFound {
			return nil, err
		}
		s.Edited = len(c.Nodes)
		if pr, ok := openPullFromTx(tx, src, meta.ID); ok {
			s.OpenPull = pr.Number
		}
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Picked > out[j].Picked })
	return out, nil
}

func (h mapHandlers) pickSources(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleEditor, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		out, err := pickSourcesTx(tx, meta, userId)
		return http.StatusOK, out, err
	})
}
