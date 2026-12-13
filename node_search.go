package main

// Node search: when someone starts a new node, the maps they can see are
// searched for nodes with a matching title, so they can reuse one (picking it
// into their map) instead of making yet another "Armbar". Results show which
// maps hold each node, since an armbar in judo isn't the one in BJJ.

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

// NodeMatch is one node, wherever it lives, that matches a search.
type NodeMatch struct {
	NodeID      string        `json:"nodeId"`
	Title       string        `json:"title"`
	Description string        `json:"description,omitempty"` // the start of it
	From        MapSummary    `json:"from"`                  // the map to reuse it from: where it's its own, not mirrored
	Maps        []*MapPointer `json:"maps"`                  // every map you can see that holds it
	UsedIn      int           `json:"usedIn"`                // len(Maps)
	Here        bool          `json:"here"`                  // the map you're adding to already has it
	CanReuse    bool          `json:"canReuse"`              // false: private source into a public map
	score       int
	ownFrom     bool
}

func snippet(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n])) + "…"
}

// matchScore ranks a title against a lowercased query: 0 is no match.
func matchScore(title, q string) int {
	t := strings.ToLower(title)
	switch {
	case t == q:
		return 4
	case strings.HasPrefix(t, q):
		return 3
	}
	for _, w := range strings.FieldsFunc(t, func(r rune) bool { return r == ' ' || r == '-' || r == '(' || r == '/' }) {
		if strings.HasPrefix(w, q) {
			return 2
		}
	}
	if strings.Contains(t, q) {
		return 1
	}
	return 0
}

// collectMatchesTx scans the nodes of every map userId can see and returns,
// one per node, those score rates above 0, for adding to target, best first.
func collectMatchesTx(tx *bolt.Tx, target MapMeta, userId string, score func(title string) int) []NodeMatch {
	out := []NodeMatch{}
	byNode := map[string]*NodeMatch{}
	maps := tx.Bucket([]byte(KeyMaps))
	if maps == nil {
		return out
	}
	maps.ForEach(func(_, v []byte) error {
		var meta MapMeta
		if json.Unmarshal(v, &meta) != nil {
			return nil
		}
		role := roleOnMapTx(tx, meta, userId)
		if !canViewMap(meta, role) {
			return nil
		}
		_, nodes, ok := readNodesBucketTx(tx, meta.ID)
		if !ok {
			return nil
		}
		nodes.ForEach(func(k, nv []byte) error {
			var n openapi.NodeData
			if json.Unmarshal(nv, &n) != nil || n.Title == meta.Title { // skip the map's own title node
				return nil
			}
			s := score(n.Title)
			if s == 0 {
				return nil
			}
			id := string(k)
			m := byNode[id]
			if m == nil {
				m = &NodeMatch{NodeID: id, score: s}
				byNode[id] = m
			}
			m.Maps = append(m.Maps, mapPointerTx(tx, meta.ID, userId))
			if meta.ID == target.ID {
				m.Here = true
			}
			// reuse it from the map where it's its own (not mirroring another), else any
			e, mirrored := forkEntryTx(tx, meta.ID, id)
			own := !mirrored || !e.Follow
			if m.From.ID == "" || (own && !m.ownFrom) {
				m.From = withRealRole(tx, summaryTx(tx, meta, role), meta, userId)
				m.Title, m.Description, m.ownFrom = n.Title, snippet(n.Description, 140), own
			}
			return nil
		})
		return nil
	})
	for _, m := range byNode {
		m.UsedIn = len(m.Maps)
		src, _ := getMapMetaTx(tx, m.From.ID)
		m.CanReuse = !m.Here && !(src.Visibility == VisibilityPrivate && target.Visibility != VisibilityPrivate)
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.score != b.score {
			return a.score > b.score
		}
		if a.UsedIn != b.UsedIn {
			return a.UsedIn > b.UsedIn
		}
		return a.Title < b.Title
	})
	return out
}

// searchNodesTx finds nodes titled like q in every map userId can see,
// one result per node, for adding to target.
func searchNodesTx(tx *bolt.Tx, target MapMeta, userId, q string, limit int) []NodeMatch {
	q = strings.ToLower(strings.TrimSpace(q))
	if utf8.RuneCountInString(q) < 2 {
		return []NodeMatch{}
	}
	out := collectMatchesTx(tx, target, userId, func(title string) int { return matchScore(title, q) })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// nodeSearch: GET /maps/{id}/node-search?q= — nodes to reuse when adding one
// to this map. Editors only, since it's for adding.
func (h mapHandlers) nodeSearch(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleEditor, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		return http.StatusOK, searchNodesTx(tx, meta, userId, r.URL.Query().Get("q"), 20), nil
	})
}
