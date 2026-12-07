package main

// Personal progress: each person marks a map's nodes as learning, drilling or
// solid. It is private: only that person sees it, plus the map's maintainers
// and owners (an org map's admins included), who see their students'.
//
//	progress/<map id>/<user id> -> {nodeId: Mark}

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

const (
	KeyProgress = "progress"

	ProgressLearning = "learning"
	ProgressDrilling = "drilling"
	ProgressSolid    = "solid"
)

type ProgressMark struct {
	Level     string    `json:"level"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// ProgressCounts counts a person's marks on one map.
type ProgressCounts struct {
	Learning int `json:"learning"`
	Drilling int `json:"drilling"`
	Solid    int `json:"solid"`
}

// Progress is one person's marks on a map.
type Progress struct {
	User      UserRef                 `json:"user"`
	Nodes     map[string]ProgressMark `json:"nodes"`
	Counts    ProgressCounts          `json:"counts"`
	UpdatedAt *time.Time              `json:"updatedAt,omitempty"` // latest mark
}

func validLevel(l string) bool {
	return l == ProgressLearning || l == ProgressDrilling || l == ProgressSolid
}

func readProgressTx(tx *bolt.Tx, mapId, userId string) map[string]ProgressMark {
	out := map[string]ProgressMark{}
	root := tx.Bucket([]byte(KeyProgress))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	if v := root.Bucket([]byte(mapId)).Get([]byte(userId)); v != nil {
		json.Unmarshal(v, &out)
	}
	return out
}

// progressViewTx drops marks on nodes the map no longer has and counts the rest.
func progressViewTx(tx *bolt.Tx, mapId, userId string, marks map[string]ProgressMark) Progress {
	p := Progress{User: userRefTx(tx, userId), Nodes: map[string]ProgressMark{}}
	for id, m := range marks {
		if _, _, ok := readNodeTx(tx, mapId, id); !ok {
			continue
		}
		p.Nodes[id] = m
		switch m.Level {
		case ProgressLearning:
			p.Counts.Learning++
		case ProgressDrilling:
			p.Counts.Drilling++
		case ProgressSolid:
			p.Counts.Solid++
		}
		if p.UpdatedAt == nil || m.UpdatedAt.After(*p.UpdatedAt) {
			t := m.UpdatedAt
			p.UpdatedAt = &t
		}
	}
	return p
}

// setProgressTx marks nodeId at level for userId; an empty level clears it.
func setProgressTx(tx *bolt.Tx, clock Clock, mapId, userId, nodeId, level string) error {
	if level != "" && !validLevel(level) {
		return errors.New("progress is learning, drilling or solid")
	}
	if _, _, ok := readNodeTx(tx, mapId, nodeId); !ok {
		return &mapAccessError{http.StatusNotFound, "that node isn't in this map"}
	}
	marks := readProgressTx(tx, mapId, userId)
	if level == "" {
		delete(marks, nodeId)
	} else {
		marks[nodeId] = ProgressMark{Level: level, UpdatedAt: clock.Now()}
	}
	root, err := tx.CreateBucketIfNotExists([]byte(KeyProgress))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(mapId))
	if err != nil {
		return err
	}
	if len(marks) == 0 {
		return b.Delete([]byte(userId))
	}
	data, err := json.Marshal(marks)
	if err != nil {
		return err
	}
	return b.Put([]byte(userId), data)
}

// studentsTx is everyone's progress on mapId, most recently active first.
func studentsTx(tx *bolt.Tx, mapId string) []Progress {
	out := []Progress{}
	root := tx.Bucket([]byte(KeyProgress))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return out
	}
	root.Bucket([]byte(mapId)).ForEach(func(k, v []byte) error {
		marks := map[string]ProgressMark{}
		if json.Unmarshal(v, &marks) == nil {
			if p := progressViewTx(tx, mapId, string(k), marks); len(p.Nodes) > 0 {
				out = append(out, p)
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt.After(*out[j].UpdatedAt) })
	return out
}

func forgetProgressTx(tx *bolt.Tx, mapId string) error {
	root := tx.Bucket([]byte(KeyProgress))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return nil
	}
	return root.DeleteBucket([]byte(mapId))
}

// ---------- handlers ----------

// myProgress is the caller's progress on the map (empty when signed out).
func (h mapHandlers) myProgress(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		if userId == "" {
			return http.StatusOK, Progress{Nodes: map[string]ProgressMark{}}, nil
		}
		return http.StatusOK, progressViewTx(tx, meta.ID, userId, readProgressTx(tx, meta.ID, userId)), nil
	})
}

// setProgress marks one node: {"level": "learning" | "drilling" | "solid" | ""}.
func (h mapHandlers) setProgress(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Level string `json:"level"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleNone, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		if err := setProgressTx(tx, h.clock, meta.ID, userId, mux.Vars(r)["node"], body.Level); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, progressViewTx(tx, meta.ID, userId, readProgressTx(tx, meta.ID, userId)), nil
	})
}

// students is everyone's progress on the map, for its maintainers and owners.
func (h mapHandlers) students(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleMaintainer, false, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		return http.StatusOK, studentsTx(tx, meta.ID), nil
	})
}
