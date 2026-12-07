package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-pkgz/auth/token"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

// registerMapRoutes adds the maps, handles and profile endpoints.
func registerMapRoutes(router *mux.Router, db *bolt.DB, clock Clock) {
	h := mapHandlers{db: db, clock: clock}
	router.HandleFunc("/api/v1/maps", h.list).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps", h.create).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}", h.get).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}", h.update).Methods(http.MethodPatch)
	router.HandleFunc("/api/v1/maps/{id}", h.remove).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/maps/{id}/members/{handle}", h.setMember).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/maps/{id}/members/{handle}", h.removeMember).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/maps/{id}/transfer", h.transfer).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/forks", h.fork).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/forks", h.forks).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/entries", h.entries).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/contributors", h.contributors).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/nodes/{nodeId}/history", h.history).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/handles/{handle}", h.profile).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/handles/{handle}/maps/{slug}", h.resolve).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/me/handle", h.setMyHandle).Methods(http.MethodPut)
}

type mapHandlers struct {
	db    *bolt.DB
	clock Clock
}

// ctxUserId is the signed-in caller in a generated API handler, or "".
func ctxUserId(ctx context.Context) string {
	if u, ok := ctx.Value(userInfoKey).(token.User); ok {
		return u.ID
	}
	return ""
}

// requestUserId is the signed-in caller, or "" for an anonymous request.
func requestUserId(r *http.Request) string {
	if u, ok := r.Context().Value(userInfoKey).(token.User); ok {
		return u.ID
	}
	return ""
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// statusFor maps an error from the maps code to an HTTP status.
func statusFor(err error) int {
	var ae *mapAccessError
	switch {
	case errors.As(err, &ae):
		return ae.Status
	case errors.Is(err, errMapNotFound):
		return http.StatusNotFound
	case errors.Is(err, errSlugTaken), errors.Is(err, errHandleTaken):
		return http.StatusConflict
	default:
		return http.StatusBadRequest
	}
}

func (h mapHandlers) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	maps, err := listMaps(h.db, requestUserId(r), MapQuery{
		Text:   q.Get("q"),
		Tag:    q.Get("tag"),
		Owner:  q.Get("owner"),
		Member: q.Get("member") == "me",
		Sort:   q.Get("sort"),
		Limit:  limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, maps)
}

func (h mapHandlers) create(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in to create a map"))
		return
	}
	var req NewMapRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var detail MapDetail
	err := h.db.Update(func(tx *bolt.Tx) error {
		user, err := getUserRx(tx, userId)
		if err != nil {
			return &mapAccessError{http.StatusUnauthorized, "unknown user"}
		}
		meta, err := createMapTx(tx, h.clock, "", req, user)
		if err != nil {
			return err
		}
		detail = detailTx(tx, meta, RoleOwner, userId)
		return nil
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, detail)
}

// withMap loads the map named in the URL, checks the caller has minRole, and
// runs fn in a read-only (write=false) or read-write transaction.
func (h mapHandlers) withMap(w http.ResponseWriter, r *http.Request, minRole int, write bool,
	fn func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error)) {
	userId := requestUserId(r)
	if write && userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var status int
	var body interface{}
	run := func(tx *bolt.Tx) error {
		meta, role, err := checkMapAccessTx(tx, mux.Vars(r)["id"], userId, minRole)
		if err != nil {
			return err
		}
		status, body, err = fn(tx, meta, role, userId)
		return err
	}
	var err error
	if write {
		err = h.db.Update(run)
	} else {
		err = h.db.View(run)
	}
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	if body == nil {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, status, body)
}

func (h mapHandlers) get(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		return http.StatusOK, detailTx(tx, meta, role, userId), nil
	})
}

func (h mapHandlers) update(w http.ResponseWriter, r *http.Request) {
	var u MapUpdate
	if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleOwner, true, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		meta, err := updateMapTx(tx, h.clock, meta, u)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, detailTx(tx, meta, role, userId), nil
	})
}

func (h mapHandlers) remove(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleOwner, true, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		return http.StatusNoContent, nil, deleteMapTx(tx, meta)
	})
}

func (h mapHandlers) setMember(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Role int `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if body.Role < RoleViewer || body.Role > RoleMaintainer {
		writeError(w, http.StatusBadRequest, errors.New("role must be 1 (viewer) to 3 (maintainer); a map has one owner"))
		return
	}
	h.withMap(w, r, RoleOwner, true, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		memberId, ok := userIdForHandleTx(tx, mux.Vars(r)["handle"])
		if !ok {
			return 0, nil, &mapAccessError{http.StatusNotFound, "no user with that handle"}
		}
		meta, err := setMemberRoleTx(tx, meta, memberId, body.Role)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, detailTx(tx, meta, role, userId), nil
	})
}

// contributors lists who shaped the map's current nodes, and which nodes.
func (h mapHandlers) contributors(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		list, err := contributorsTx(tx, meta.ID)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, list, nil
	})
}

// history is a node's versions, newest first.
func (h mapHandlers) history(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		list, err := nodeHistoryTx(tx, meta.ID, mux.Vars(r)["nodeId"])
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, list, nil
	})
}

// transfer hands the map to another person, who becomes its owner of record.
func (h mapHandlers) transfer(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Handle string `json:"handle"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleOwner, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		newOwner, ok := userIdForHandleTx(tx, body.Handle)
		if !ok {
			return 0, nil, &mapAccessError{http.StatusNotFound, "no user with that handle"}
		}
		meta, err := transferMapTx(tx, h.clock, meta, newOwner)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, detailTx(tx, meta, roleOnMapTx(tx, meta, userId), userId), nil
	})
}

// removeMember takes someone off a map. Owners can remove anyone; members can remove themselves.
func (h mapHandlers) removeMember(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, true, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		memberId, ok := userIdForHandleTx(tx, mux.Vars(r)["handle"])
		if !ok {
			return 0, nil, &mapAccessError{http.StatusNotFound, "no user with that handle"}
		}
		if role < RoleOwner && memberId != userId {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only owners can remove other people"}
		}
		meta, err := setMemberRoleTx(tx, meta, memberId, RoleNone)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, detailTx(tx, meta, roleOnMapTx(tx, meta, userId), userId), nil
	})
}

// profile is a user's page: who they are and the maps under their handle that the caller can see.
func (h mapHandlers) profile(w http.ResponseWriter, r *http.Request) {
	handle := mux.Vars(r)["handle"]
	var ref UserRef
	found := false
	_ = h.db.View(func(tx *bolt.Tx) error {
		if id, ok := userIdForHandleTx(tx, handle); ok {
			ref, found = userRefTx(tx, id), true
		}
		return nil
	})
	if !found {
		writeError(w, http.StatusNotFound, errors.New("no user with that handle"))
		return
	}
	maps, err := listMaps(h.db, requestUserId(r), MapQuery{Owner: handle})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"user": ref, "maps": maps})
}

// resolve finds a map by its URL, /<handle>/<slug>.
func (h mapHandlers) resolve(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	userId := requestUserId(r)
	var detail MapDetail
	err := h.db.View(func(tx *bolt.Tx) error {
		ns, ok := userIdForHandleTx(tx, vars["handle"])
		if !ok {
			return errMapNotFound
		}
		b := tx.Bucket([]byte(KeyMapSlugs))
		if b == nil {
			return errMapNotFound
		}
		mapId := b.Get(slugKey(ns, vars["slug"]))
		if mapId == nil {
			return errMapNotFound
		}
		meta, role, err := checkMapAccessTx(tx, string(mapId), userId, RoleNone)
		if err != nil {
			return err
		}
		detail = detailTx(tx, meta, role, userId)
		return nil
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

func (h mapHandlers) setMyHandle(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var body struct {
		Handle string `json:"handle"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var ref UserRef
	err := h.db.Update(func(tx *bolt.Tx) error {
		if err := setHandleTx(tx, userId, body.Handle); err != nil {
			return err
		}
		ref = userRefTx(tx, userId)
		return nil
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, ref)
}

// fork makes a new map, owned by the caller, from some or all of this map's
// nodes. Anyone who can see a map can fork it (D4).
func (h mapHandlers) fork(w http.ResponseWriter, r *http.Request) {
	var req ForkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleNone, true, func(tx *bolt.Tx, src MapMeta, _ int, userId string) (int, interface{}, error) {
		user, err := getUserRx(tx, userId)
		if err != nil {
			return 0, nil, &mapAccessError{http.StatusUnauthorized, "unknown user"}
		}
		meta, err := forkMapTx(tx, h.clock, src, req, user)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, detailTx(tx, meta, RoleOwner, userId), nil
	})
}

// forks lists the forks of this map that the caller can see.
func (h mapHandlers) forks(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		return http.StatusOK, forkListTx(tx, meta.ID, userId), nil
	})
}

// entries says, for a fork, which nodes still mirror the map they came from.
func (h mapHandlers) entries(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		return http.StatusOK, nodeEntriesTx(tx, meta.ID, userId), nil
	})
}
