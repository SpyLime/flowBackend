package main

// "Not the same": a map's maintainers can mark a node and a lookalike as
// different, so the pair stops showing under Possible duplicates.
//
//	notduplicates/<map id>/<node id>|<other node id> -> NotSame

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

const KeyNotDuplicates = "notduplicates"

// NotSame records who marked a pair as different, and when.
type NotSame struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// NotSameView is NotSame as the app shows it.
type NotSameView struct {
	By UserRef   `json:"by"`
	At time.Time `json:"at"`
}

func notSameKey(nodeId, otherId string) []byte { return []byte(nodeId + "|" + otherId) }

func notSameTx(tx *bolt.Tx, mapId, nodeId, otherId string) *NotSame {
	root := tx.Bucket([]byte(KeyNotDuplicates))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return nil
	}
	v := root.Bucket([]byte(mapId)).Get(notSameKey(nodeId, otherId))
	var ns NotSame
	if v == nil || json.Unmarshal(v, &ns) != nil {
		return nil
	}
	return &ns
}

func forgetNotSameTx(tx *bolt.Tx, mapId string) error {
	if root := tx.Bucket([]byte(KeyNotDuplicates)); root != nil && root.Bucket([]byte(mapId)) != nil {
		return root.DeleteBucket([]byte(mapId))
	}
	return nil
}

// markNotSame: PUT marks the pair as different, DELETE shows it again.
func (h mapHandlers) markNotSame(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleMaintainer, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		v := mux.Vars(r)
		nodeId, otherId := v["nodeId"], v["otherId"]
		if _, _, err := nodeDataFinderTx(tx, meta.ID, nodeId); err != nil {
			return 0, nil, &mapAccessError{http.StatusNotFound, "that node isn't on this map"}
		}
		root, err := tx.CreateBucketIfNotExists([]byte(KeyNotDuplicates))
		if err != nil {
			return 0, nil, err
		}
		b, err := root.CreateBucketIfNotExists([]byte(meta.ID))
		if err != nil {
			return 0, nil, err
		}
		if r.Method == http.MethodDelete {
			return http.StatusNoContent, nil, b.Delete(notSameKey(nodeId, otherId))
		}
		data, _ := json.Marshal(NotSame{By: userId, At: h.clock.Now()})
		return http.StatusNoContent, nil, b.Put(notSameKey(nodeId, otherId), data)
	})
}
