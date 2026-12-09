package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

var hexColor = regexp.MustCompile(`^#[0-9a-f]{6}$`)

// setNodeColor sets a node's background on this map: {"color": "#rrggbb"},
// or "" for the default. Editors only. It's how the map looks, so it isn't a
// version and doesn't travel to forks or copies.
func (h mapHandlers) setNodeColor(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Color string `json:"color"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	color := strings.ToLower(strings.TrimSpace(body.Color))
	if color != "" && !hexColor.MatchString(color) {
		writeError(w, http.StatusBadRequest, errors.New(`color must look like "#1a2b3c"`))
		return
	}
	h.withMap(w, r, RoleEditor, true, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		nodeId := mux.Vars(r)["nodeId"]
		nodes, data, err := nodeDataFinderTx(tx, meta.ID, nodeId)
		if err != nil || data == nil {
			return 0, nil, errMapNotFound
		}
		var node openapi.NodeData
		if err := json.Unmarshal(data, &node); err != nil {
			return 0, nil, err
		}
		node.Color = color
		out, err := json.Marshal(node)
		if err != nil {
			return 0, nil, err
		}
		if err := nodes.Put([]byte(nodeId), out); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, map[string]string{"color": color}, nil
	})
}
