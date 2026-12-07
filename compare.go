package main

// Compare any two maps you can see: which nodes and connections only one of
// them has, and which nodes both have but say different things. Nodes are
// matched by id, so forks, cherry-picks and their sources line up; two maps
// that never shared nodes have nothing in common.

import (
	"encoding/json"
	"net/http"
	"sort"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

// How a node or connection differs between the two maps.
const (
	DiffOnlyBase = "only-base" // the map being compared from
	DiffOnlyHead = "only-head" // the other map
	DiffChanged  = "changed"   // both, with different content
	DiffSame     = "same"
)

type NodeDiff struct {
	NodeID string       `json:"nodeId"`
	Kind   string       `json:"kind"`
	Base   *NodeContent `json:"base,omitempty"`
	Head   *NodeContent `json:"head,omitempty"`
}

type EdgeDiff struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Target string `json:"target"`
}

// MapComparison is the result of GET /api/v1/maps/{id}/compare?with={other}.
type MapComparison struct {
	Base   *MapPointer `json:"base"`
	Head   *MapPointer `json:"head"`
	Nodes  []NodeDiff  `json:"nodes"`
	Edges  []EdgeDiff  `json:"edges"`
	Counts struct {
		OnlyBase int `json:"onlyBase"`
		OnlyHead int `json:"onlyHead"`
		Changed  int `json:"changed"`
		Same     int `json:"same"`
	} `json:"counts"`
}

func sameContent(a, b *NodeContent) bool {
	if a.Title != b.Title || a.Description != b.Description || len(a.Links) != len(b.Links) {
		return false
	}
	for i := range a.Links {
		if a.Links[i] != b.Links[i] {
			return false
		}
	}
	return true
}

func mapContentTx(tx *bolt.Tx, mapId string) (map[string]*NodeContent, map[string][2]string, error) {
	topic, nodes, ok := readNodesBucketTx(tx, mapId)
	if !ok {
		return nil, nil, errMapNotFound
	}
	content := map[string]*NodeContent{}
	err := nodes.ForEach(func(k, v []byte) error {
		var n openapi.NodeData
		if json.Unmarshal(v, &n) != nil {
			return nil
		}
		versions, err := nodeVersionsTx(tx, string(k))
		if err != nil {
			return err
		}
		content[string(k)] = contentOf(n, headVersionTx(tx, mapId, string(k), versions))
		return nil
	})
	edges := map[string][2]string{}
	if b := topic.Bucket([]byte(KeyEdges)); b != nil {
		b.ForEach(func(k, v []byte) error {
			var e openapi.Edge
			if json.Unmarshal(v, &e) == nil {
				edges[string(k)] = [2]string{e.Source.Format(time.RFC3339Nano), e.Target.Format(time.RFC3339Nano)}
			}
			return nil
		})
	}
	return content, edges, err
}

func compareMapsTx(tx *bolt.Tx, base, head MapMeta, userId string) (MapComparison, error) {
	out := MapComparison{Base: mapPointerTx(tx, base.ID, userId), Head: mapPointerTx(tx, head.ID, userId), Nodes: []NodeDiff{}, Edges: []EdgeDiff{}}
	bn, be, err := mapContentTx(tx, base.ID)
	if err != nil {
		return out, err
	}
	hn, he, err := mapContentTx(tx, head.ID)
	if err != nil {
		return out, err
	}
	for id, b := range bn {
		h, both := hn[id]
		switch {
		case !both:
			out.Nodes = append(out.Nodes, NodeDiff{NodeID: id, Kind: DiffOnlyBase, Base: b})
			out.Counts.OnlyBase++
		case sameContent(b, h):
			out.Nodes = append(out.Nodes, NodeDiff{NodeID: id, Kind: DiffSame, Base: b, Head: h})
			out.Counts.Same++
		default:
			out.Nodes = append(out.Nodes, NodeDiff{NodeID: id, Kind: DiffChanged, Base: b, Head: h})
			out.Counts.Changed++
		}
	}
	for id, h := range hn {
		if _, both := bn[id]; !both {
			out.Nodes = append(out.Nodes, NodeDiff{NodeID: id, Kind: DiffOnlyHead, Head: h})
			out.Counts.OnlyHead++
		}
	}
	for id, ends := range be {
		kind := DiffSame
		if _, both := he[id]; !both {
			kind = DiffOnlyBase
		}
		out.Edges = append(out.Edges, EdgeDiff{ID: id, Kind: kind, Source: ends[0], Target: ends[1]})
	}
	for id, ends := range he {
		if _, both := be[id]; !both {
			out.Edges = append(out.Edges, EdgeDiff{ID: id, Kind: DiffOnlyHead, Source: ends[0], Target: ends[1]})
		}
	}
	sort.Slice(out.Nodes, func(i, j int) bool { return out.Nodes[i].NodeID < out.Nodes[j].NodeID })
	sort.Slice(out.Edges, func(i, j int) bool { return out.Edges[i].ID < out.Edges[j].ID })
	return out, nil
}

// compareWith answers compare?with={other}: this map against any other the caller can see.
func (h mapHandlers) compareWith(w http.ResponseWriter, r *http.Request, other string) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, base MapMeta, _ int, userId string) (int, interface{}, error) {
		head, _, err := checkMapAccessTx(tx, other, userId, RoleNone)
		if err != nil {
			return 0, nil, err
		}
		res, err := compareMapsTx(tx, base, head, userId)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, res, nil
	})
}
