package main

// Watching a map: you hear about its changes, new releases, pull requests and
// discussions in your notifications. You watch maps you're a member of, maps
// you've starred and maps you've forked without doing anything; you can stop
// watching any of them, or watch any other map you can see.
//
//	watches/<map id>/<user id> -> "1" (watching) or "0" (stopped watching)

import (
	"encoding/json"
	"net/http"
	"sort"

	bolt "go.etcd.io/bbolt"
)

const (
	KeyWatches = "watches"

	NoteMapUpdated     = "map-updated"     // nodes or connections changed: one unread at a time per map
	NoteReleaseCreated = "release-created" // a new release
	watchWhyMember     = "member"
	watchWhyStarred    = "starred"
	watchWhyForked     = "forked"
	watchWhyChosen     = "chosen"
)

// WatchState is how the caller watches a map.
type WatchState struct {
	Watching bool   `json:"watching"`
	Why      string `json:"why,omitempty"` // member, starred, forked or chosen
}

func explicitWatchTx(tx *bolt.Tx, mapId, userId string) (on, set bool) {
	root := tx.Bucket([]byte(KeyWatches))
	if root == nil || root.Bucket([]byte(mapId)) == nil {
		return false, false
	}
	v := root.Bucket([]byte(mapId)).Get([]byte(userId))
	if v == nil {
		return false, false
	}
	return string(v) == "1", true
}

// autoWatchWhyTx says why userId watches meta without choosing to, or "".
func autoWatchWhyTx(tx *bolt.Tx, meta MapMeta, userId string) string {
	if memberRoleTx(tx, meta, userId) > RoleNone {
		return watchWhyMember
	}
	if hasStarredTx(tx, meta.ID, userId) {
		return watchWhyStarred
	}
	for _, f := range forksOfTx(tx, meta.ID) {
		if fm, err := getMapMetaTx(tx, f); err == nil && containsString(ownerPeopleTx(tx, fm.Namespace), userId) {
			return watchWhyForked
		}
	}
	return ""
}

func watchStateTx(tx *bolt.Tx, meta MapMeta, userId string) WatchState {
	if userId == "" {
		return WatchState{}
	}
	if on, set := explicitWatchTx(tx, meta.ID, userId); set {
		if on {
			why := autoWatchWhyTx(tx, meta, userId)
			if why == "" {
				why = watchWhyChosen
			}
			return WatchState{Watching: true, Why: why}
		}
		return WatchState{}
	}
	why := autoWatchWhyTx(tx, meta, userId)
	return WatchState{Watching: why != "", Why: why}
}

func setWatchTx(tx *bolt.Tx, mapId, userId string, on bool) error {
	root, err := tx.CreateBucketIfNotExists([]byte(KeyWatches))
	if err != nil {
		return err
	}
	b, err := root.CreateBucketIfNotExists([]byte(mapId))
	if err != nil {
		return err
	}
	v := "0"
	if on {
		v = "1"
	}
	return b.Put([]byte(userId), []byte(v))
}

// watchersTx is everyone watching meta who can still see it.
func watchersTx(tx *bolt.Tx, meta MapMeta) []string {
	candidates := map[string]bool{}
	for id, r := range meta.Roles {
		if r > RoleNone && !isOrgId(id) {
			candidates[id] = true
		}
	}
	if o, ok := getOrgTx(tx, meta.Namespace); ok {
		for id := range o.Members {
			candidates[id] = true
		}
	}
	if root := tx.Bucket([]byte(KeyStars)); root != nil && root.Bucket([]byte(meta.ID)) != nil {
		root.Bucket([]byte(meta.ID)).ForEach(func(k, _ []byte) error { candidates[string(k)] = true; return nil })
	}
	for _, f := range forksOfTx(tx, meta.ID) {
		if fm, err := getMapMetaTx(tx, f); err == nil {
			for _, p := range ownerPeopleTx(tx, fm.Namespace) {
				candidates[p] = true
			}
		}
	}
	if root := tx.Bucket([]byte(KeyWatches)); root != nil && root.Bucket([]byte(meta.ID)) != nil {
		root.Bucket([]byte(meta.ID)).ForEach(func(k, v []byte) error {
			candidates[string(k)] = string(v) == "1"
			return nil
		})
	}
	out := []string{}
	for id, on := range candidates {
		if !on {
			continue
		}
		if meta.Visibility == VisibilityPrivate && roleOnMapTx(tx, meta, id) == RoleNone {
			continue
		}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func forgetWatchesTx(tx *bolt.Tx, mapId string) error {
	if root := tx.Bucket([]byte(KeyWatches)); root != nil && root.Bucket([]byte(mapId)) != nil {
		return root.DeleteBucket([]byte(mapId))
	}
	return nil
}

// hasUnreadUpdateTx: does userId already have an unread "map updated" for mapId?
func hasUnreadUpdateTx(tx *bolt.Tx, userId, mapId string) bool {
	root := tx.Bucket([]byte(KeyNotifications))
	if root == nil || root.Bucket([]byte(userId)) == nil {
		return false
	}
	c := root.Bucket([]byte(userId)).Cursor()
	for k, v := c.Last(); k != nil; k, v = c.Prev() {
		var n Notification
		if json.Unmarshal(v, &n) != nil {
			continue
		}
		if n.Kind == NoteMapUpdated && n.MapID == mapId && !n.Read {
			return true
		}
	}
	return false
}

// notifyMapUpdatedTx tells watchers that meta's nodes or connections changed,
// without piling up: someone with an unread update for the map gets no more.
func notifyMapUpdatedTx(tx *bolt.Tx, clock Clock, meta MapMeta, actor string) error {
	var to []string
	for _, u := range watchersTx(tx, meta) {
		if u != actor && !hasUnreadUpdateTx(tx, u, meta.ID) {
			to = append(to, u)
		}
	}
	if len(to) == 0 {
		return nil
	}
	return notifyTx(tx, clock, to, Notification{Kind: NoteMapUpdated, Actor: actor, MapID: meta.ID, Text: meta.Title})
}

// ---------- handlers ----------

func (h mapHandlers) setWatch(w http.ResponseWriter, r *http.Request, on bool) {
	h.withMap(w, r, RoleNone, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		if err := setWatchTx(tx, meta.ID, userId, on); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, watchStateTx(tx, meta, userId), nil
	})
}

func (h mapHandlers) watch(w http.ResponseWriter, r *http.Request)   { h.setWatch(w, r, true) }
func (h mapHandlers) unwatch(w http.ResponseWriter, r *http.Request) { h.setWatch(w, r, false) }
