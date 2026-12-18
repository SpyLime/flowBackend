package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-pkgz/auth/token"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

// registerMapRoutes adds the maps, handles and profile endpoints.
func registerMapRoutes(router *mux.Router, db *bolt.DB, clock Clock) {
	h := mapHandlers{db: db, clock: clock, limits: newRateLimiter()}
	go h.sweepOAuthLoop()
	registerIssueRoutes(router, h)
	router.HandleFunc("/api/v1/admin/metrics", h.siteMetrics).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/me/tokens", h.myTokens).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/me/tokens", h.createToken).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/me/tokens/{tid}", h.revokeToken).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/admin/ai-access", h.aiAccessList).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/admin/ai-access/{handle}", h.setAIAccess).Methods(http.MethodPut, http.MethodDelete)
	router.HandleFunc("/api/v1/admin/ai-open", h.setAIOpen).Methods(http.MethodPut, http.MethodDelete)
	router.Handle("/mcp", newMCPHandler(h))
	router.HandleFunc("/.well-known/oauth-protected-resource", protectedResourceMeta)
	router.HandleFunc("/.well-known/oauth-protected-resource/mcp", protectedResourceMeta)
	router.HandleFunc("/.well-known/oauth-authorization-server", authServerMeta)
	router.HandleFunc("/.well-known/oauth-authorization-server/mcp", authServerMeta)
	router.HandleFunc("/oauth/register", h.oauthRegister)
	router.HandleFunc("/oauth/token", h.oauthTokenEndpoint)
	router.HandleFunc("/oauth/authorize", h.oauthAuthorize).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/oauth/request", h.oauthRequestInfo).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/oauth/approve", h.oauthApprove).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/me/connections", h.myConnections).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/me/connections/{gid}", h.dropConnection).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/import/preview", h.importPreview).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/import", h.importNewMap).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/import", h.importIntoMap).Methods(http.MethodPost)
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
	router.HandleFunc("/api/v1/maps/{id}/compare", h.compare).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/pick", h.pick).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/sync", h.syncPreview).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/sync", h.sync).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/sync/resolve", h.syncResolve).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/star", h.star).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/maps/{id}/star", h.unstar).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/maps/{id}/watch", h.watch).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/maps/{id}/watch", h.unwatch).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/maps/{id}/nodes/{nodeId}/restore", h.restore).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/nodes/{nodeId}/color", h.setNodeColor).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/maps/{id}/discussions", h.discussions).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/discussions", h.createDiscussion).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/discussions/{n:[0-9]+}", h.discussion).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/discussions/{n:[0-9]+}/comments", h.commentDiscussion).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/discussions/{n:[0-9]+}/status", h.discussionStatus).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/maps/{id}/discussions/{n:[0-9]+}", h.editDiscussion).Methods(http.MethodPatch)
	router.HandleFunc("/api/v1/maps/{id}/discussions/{n:[0-9]+}", h.deleteDiscussion).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/maps/{id}/discussions/{n:[0-9]+}/comments/{c:[0-9]+}", h.editReply).Methods(http.MethodPatch)
	router.HandleFunc("/api/v1/maps/{id}/discussions/{n:[0-9]+}/comments/{c:[0-9]+}", h.deleteReply).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/me/notifications", h.notifications).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/me/notifications/read", h.readNotifications).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/pulls", h.pulls).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/pulls", h.openPull).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/pulls/{n:[0-9]+}", h.pull).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/pulls/{n:[0-9]+}/comments", h.commentPull).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/pulls/{n:[0-9]+}/resolve", h.resolvePull).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/pulls/{n:[0-9]+}/merge", h.mergePull).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/pulls/{n:[0-9]+}/close", h.closePull).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/contributors", h.contributors).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/node-search", h.nodeSearch).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/duplicates", h.duplicates).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/duplicates/{nodeId}/not-same/{otherId}", h.markNotSame).Methods(http.MethodPut, http.MethodDelete)
	router.HandleFunc("/api/v1/maps/{id}/merges", h.merges).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/merges", h.proposeMerge).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/merges/{n:[0-9]+}", h.merge).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/merges/{n:[0-9]+}/accept", h.acceptMerge).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/merges/{n:[0-9]+}/close", h.closeMerge).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/nodes/{nodeId}/merges", h.nodeMerges).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/pick-updates", h.pickUpdates).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/pick-sources", h.pickSources).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/pick-updates/resolve", h.resolvePick).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/progress", h.myProgress).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/progress/students", h.students).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/progress/{node}", h.setProgress).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/maps/{id}/releases", h.releases).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/releases", h.createRelease).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/maps/{id}/releases/{tag}", h.release).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/maps/{id}/releases/{tag}", h.deleteRelease).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/maps/{id}/nodes/{nodeId}/history", h.history).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/handles/{handle}", h.profile).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/handles/{handle}/moved", h.movedHandle).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/handles/{handle}/maps/{slug}", h.resolve).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/me/handle", h.setMyHandle).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/orgs", h.createOrg).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/me/orgs", h.myOrgs).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/orgs/{handle}", h.org).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/orgs/{handle}", h.updateOrg).Methods(http.MethodPatch)
	router.HandleFunc("/api/v1/orgs/{handle}/members/{user}", h.setOrgMember).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/orgs/{handle}/members/{user}", h.removeOrgMember).Methods(http.MethodDelete)
}

type mapHandlers struct {
	db     *bolt.DB
	clock  Clock
	limits *rateLimiter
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
	if errors.Is(err, errAdminPower) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error(), "code": "admin_power"})
		return
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

// statusFor maps an error from the maps code to an HTTP status.
func statusFor(err error) int {
	var ae *mapAccessError
	switch {
	case errors.Is(err, errAdminPower):
		return http.StatusForbidden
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
		Text:    q.Get("q"),
		Tag:     q.Get("tag"),
		Owner:   q.Get("owner"),
		Member:  q.Get("member") == "me",
		Starred: q.Get("starred") == "me",
		Sort:    q.Get("sort"),
		Limit:   limit,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, maps)
}

func (h mapHandlers) create(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateCreate) {
		return
	}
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
		if meta, err = moveToOrgTx(tx, h.clock, meta, req.Owner, userId); err != nil {
			return err
		}
		detail = detailTx(tx, meta, roleOnMapTx(tx, meta, userId), userId)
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
	// a site admin changes maps with their own role unless the request asks
	// to use admin power (see admin_power.go)
	useAdmin := wantsAdminPower(r.Context())
	lowered := false
	run := func(tx *bolt.Tx) error {
		if write && !useAdmin && isSiteAdminTx(tx, userId) {
			lowered = true
			defer lowerTx(tx)()
		}
		meta, role, err := checkMapAccessTx(tx, mux.Vars(r)["id"], userId, minRole)
		if err != nil {
			return err
		}
		status, body, err = fn(tx, meta, role, userId)
		if err != nil {
			return err
		}
		if write && useAdmin && isSiteAdminTx(tx, userId) && realRoleTx(tx, meta, userId) < RoleOwner {
			return notifyAdminActionTx(tx, h.clock, meta, userId, adminActionText(r))
		}
		return nil
	}
	var err error
	if write {
		err = h.db.Update(run)
		if err != nil && lowered && isRefusal(err) && h.adminPowerWouldWork(r, minRole, userId, fn) {
			err = errAdminPower
		}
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
		if u.Visibility != nil && *u.Visibility == VisibilityPublic && meta.Visibility != VisibilityPublic {
			if srcs := privateSourcesTx(tx, meta.ID, userId); len(srcs) > 0 {
				return 0, nil, &mapAccessError{http.StatusForbidden, "this map holds nodes from private maps you don't maintain, so making it public " +
					"would publish them: " + strings.Join(srcs, ", ") + ". Delete those nodes first, or ask those maps' maintainers to make their maps public."}
			}
			if tags := privateReleasesTx(tx, meta.ID, userId); len(tags) > 0 {
				return 0, nil, &mapAccessError{http.StatusForbidden, "these releases hold nodes from private maps you don't maintain, so making this map public " +
					"would publish them: " + strings.Join(tags, ", ") + ". Delete those releases first, or ask those maps' maintainers to make their maps public."}
			}
		}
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
		if err := notifyTx(tx, h.clock, []string{memberId}, Notification{Kind: NoteMemberAdded, Actor: userId, MapID: meta.ID, Text: roleName(body.Role)}); err != nil {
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
			return 0, nil, &mapAccessError{http.StatusNotFound, "no user or organization with that handle"}
		}
		if o, isOrg := getOrgTx(tx, newOwner); isOrg {
			if err := requireOrgAdmin(tx, o, userId); err != nil {
				return 0, nil, &mapAccessError{http.StatusForbidden, "you can only move a map into an organization you're an admin of"}
			}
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

// movedHandle says what a changed handle is now, so old links can follow it: {"handle": "..."} or 404.
func (h mapHandlers) movedHandle(w http.ResponseWriter, r *http.Request) {
	var now string
	var ok bool
	h.db.View(func(tx *bolt.Tx) error {
		now, ok = movedHandleTx(tx, mux.Vars(r)["handle"])
		return nil
	})
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("that handle hasn't moved"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"handle": now})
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
	out := map[string]interface{}{"user": ref, "maps": maps}
	if ref.Org {
		h.db.View(func(tx *bolt.Tx) error {
			if o, ok := getOrgTx(tx, ref.ID); ok {
				out["org"] = orgViewTx(tx, o, requestUserId(r))
			}
			return nil
		})
	}
	writeJSON(w, http.StatusOK, out)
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
	if !h.allow(w, r, rateCreate) {
		return
	}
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
		if meta, err = moveToOrgTx(tx, h.clock, meta, req.Owner, userId); err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, ownerPeopleTx(tx, src.Namespace), Notification{Kind: NoteMapForked, Actor: userId, MapID: meta.ID, Text: src.Title}); err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, detailTx(tx, meta, roleOnMapTx(tx, meta, userId), userId), nil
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

// ---------- pull requests ----------

// compare shows what a fork would propose to the map it was forked from.
// With ?with={map id} it compares this map with any other map instead.
func (h mapHandlers) compare(w http.ResponseWriter, r *http.Request) {
	if other := r.URL.Query().Get("with"); other != "" {
		h.compareWith(w, r, other)
		return
	}
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		if meta.ForkedFrom == "" {
			return 0, nil, errors.New("this map isn't a fork")
		}
		if !callerSeesUpstreamTx(tx, meta, userId) {
			return 0, nil, &mapAccessError{404, "you can't see the map this was forked from"}
		}
		changes, err := pullChangesTx(tx, meta.ID, meta.ForkedFrom)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, changes, nil
	})
}

// pulls lists the map's pull requests, newest first, without their changes.
func (h mapHandlers) pulls(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		out := []PullView{}
		for _, pr := range listPullsTx(tx, meta.ID) {
			out = append(out, PullView{
				PullRequest: pr, AuthorRef: userRefTx(tx, pr.Author),
				FromMap: mapPointerTx(tx, pr.From, userId), ToMap: mapPointerTx(tx, pr.To, userId),
				People: map[string]UserRef{},
			})
		}
		return http.StatusOK, out, nil
	})
}

// openPull opens a pull request from one of the caller's forks to this map.
func (h mapHandlers) openPull(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateCreate) {
		return
	}
	var req OpenPullRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleNone, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		pr, err := openPullTx(tx, h.clock, meta, req, userId)
		if err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, append(mapMaintainersTx(tx, meta), watchersTx(tx, meta)...), Notification{Kind: NotePullOpened, Actor: userId, MapID: meta.ID, Pull: pr.Number, Text: pr.Title}); err != nil {
			return 0, nil, err
		}
		v, err := pullViewTx(tx, pr, userId)
		return http.StatusCreated, v, err
	})
}

// withPull loads PR {n} of the map named in the URL, which the caller must be
// able to see, and runs fn.
func (h mapHandlers) withPull(w http.ResponseWriter, r *http.Request, write bool,
	fn func(tx *bolt.Tx, pr PullRequest, userId string) (int, interface{}, error)) {
	h.withMap(w, r, RoleNone, write, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		var n int
		fmt.Sscanf(mux.Vars(r)["n"], "%d", &n)
		pr, err := getPullTx(tx, meta.ID, n)
		if err != nil {
			return 0, nil, err
		}
		return fn(tx, pr, userId)
	})
}

func (h mapHandlers) pull(w http.ResponseWriter, r *http.Request) {
	h.withPull(w, r, false, func(tx *bolt.Tx, pr PullRequest, userId string) (int, interface{}, error) {
		v, err := pullViewTx(tx, pr, userId)
		return http.StatusOK, v, err
	})
}

func (h mapHandlers) commentPull(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateComment) {
		return
	}
	var body struct {
		Body   string `json:"body"`
		Review string `json:"review"`
		NodeID string `json:"nodeId"` // comment on one node
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withPull(w, r, true, func(tx *bolt.Tx, pr PullRequest, userId string) (int, interface{}, error) {
		pr, err := commentPullOnTx(tx, h.clock, pr, userId, body.Body, body.Review, body.NodeID)
		if err != nil {
			return 0, nil, err
		}
		last := pr.Comments[len(pr.Comments)-1]
		if last.Review != "" {
			err = notifyTx(tx, h.clock, []string{pr.Author}, Notification{Kind: NotePullReview, Actor: userId, MapID: pr.To, Pull: pr.Number, Text: last.Review})
		} else {
			to := []string{pr.Author}
			for _, c := range pr.Comments {
				to = append(to, c.Author)
			}
			err = notifyTx(tx, h.clock, to, Notification{Kind: NotePullComment, Actor: userId, MapID: pr.To, Pull: pr.Number, Text: pr.Title})
		}
		if err != nil {
			return 0, nil, err
		}
		v, err := pullViewTx(tx, pr, userId)
		return http.StatusOK, v, err
	})
}

func (h mapHandlers) resolvePull(w http.ResponseWriter, r *http.Request) {
	var req ResolveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withPull(w, r, true, func(tx *bolt.Tx, pr PullRequest, userId string) (int, interface{}, error) {
		upRole, forkRole := pullRolesTx(tx, pr, userId)
		if !canResolvePull(pr, userId, upRole, forkRole) {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only the author, the fork's editors, or (if allowed) maintainers can resolve conflicts"}
		}
		user, err := getUserRx(tx, userId)
		if err != nil {
			return 0, nil, err
		}
		if err := resolvePullTx(tx, h.clock, pr, user, req); err != nil {
			return 0, nil, err
		}
		v, err := pullViewTx(tx, pr, userId)
		return http.StatusOK, v, err
	})
}

func (h mapHandlers) mergePull(w http.ResponseWriter, r *http.Request) {
	h.withPull(w, r, true, func(tx *bolt.Tx, pr PullRequest, userId string) (int, interface{}, error) {
		upRole, _ := pullRolesTx(tx, pr, userId)
		if !canMergePull(upRole) {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only the map's maintainers and owner can merge"}
		}
		pr, err := mergePullTx(tx, h.clock, pr, userId)
		if err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, []string{pr.Author}, Notification{Kind: NotePullMerged, Actor: userId, MapID: pr.To, Pull: pr.Number, Text: pr.Title}); err != nil {
			return 0, nil, err
		}
		v, err := pullViewTx(tx, pr, userId)
		return http.StatusOK, v, err
	})
}

func (h mapHandlers) closePull(w http.ResponseWriter, r *http.Request) {
	h.withPull(w, r, true, func(tx *bolt.Tx, pr PullRequest, userId string) (int, interface{}, error) {
		upRole, forkRole := pullRolesTx(tx, pr, userId)
		if !canClosePull(pr, userId, upRole, forkRole) {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only the author, the fork's editors or the map's maintainers can close this"}
		}
		pr, err := closePullTx(tx, h.clock, pr, userId)
		if err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, []string{pr.Author}, Notification{Kind: NotePullClosed, Actor: userId, MapID: pr.To, Pull: pr.Number, Text: pr.Title}); err != nil {
			return 0, nil, err
		}
		v, err := pullViewTx(tx, pr, userId)
		return http.StatusOK, v, err
	})
}

// ---------- extras ----------

func roleName(r int) string {
	return map[int]string{RoleViewer: "viewer", RoleEditor: "editor", RoleMaintainer: "maintainer", RoleOwner: "owner"}[r]
}

// syncPreview says what syncing this fork would bring in from upstream.
func (h mapHandlers) syncPreview(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		if meta.ForkedFrom != "" && !callerSeesUpstreamTx(tx, meta, userId) {
			scope := r.URL.Query().Get("scope")
			if scope != SyncAll {
				scope = SyncBranch
			}
			return http.StatusOK, SyncPreview{Nodes: []string{}, Edges: []string{}, Scope: scope, Updates: []NodeChange{}}, nil
		}
		p, err := syncPreviewTx(tx, meta, r.URL.Query().Get("scope"))
		return http.StatusOK, p, err
	})
}

// callerSeesUpstreamTx reports whether userId may see the map fork was forked
// from. An upstream that's gone counts as seen (there's nothing to show).
func callerSeesUpstreamTx(tx *bolt.Tx, fork MapMeta, userId string) bool {
	if _, err := getMapMetaTx(tx, fork.ForkedFrom); err != nil {
		return true
	}
	_, _, err := checkMapAccessTx(tx, fork.ForkedFrom, userId, RoleNone)
	return err == nil
}

// sync brings upstream's new nodes and connections into this fork.
func (h mapHandlers) sync(w http.ResponseWriter, r *http.Request) {
	h.withMap(w, r, RoleEditor, true, func(tx *bolt.Tx, meta MapMeta, _ int, _ string) (int, interface{}, error) {
		p, err := syncForkTx(tx, h.clock, meta, r.URL.Query().Get("scope"))
		return http.StatusOK, p, err
	})
}

// syncResolve settles one node the fork edited that upstream changed since:
// keep the fork's version ("mine") or take upstream's ("theirs"). Only the
// fork changes. Returns the sync preview as it now stands.
func (h mapHandlers) syncResolve(w http.ResponseWriter, r *http.Request) {
	var req ResolveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if req.Choice != "mine" && req.Choice != "theirs" {
		writeError(w, http.StatusBadRequest, errors.New("choose mine or theirs"))
		return
	}
	h.withMap(w, r, RoleEditor, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		if meta.ForkedFrom == "" {
			return 0, nil, errors.New("this map isn't a fork")
		}
		user, err := getUserRx(tx, userId)
		if err != nil {
			return 0, nil, &mapAccessError{http.StatusUnauthorized, "unknown user"}
		}
		if err := resolveForkNodeTx(tx, h.clock, meta.ID, meta.ForkedFrom, user, req); err != nil {
			return 0, nil, err
		}
		p, err := syncPreviewTx(tx, meta, r.URL.Query().Get("scope"))
		return http.StatusOK, p, err
	})
}

func (h mapHandlers) setStar(w http.ResponseWriter, r *http.Request, on bool) {
	h.withMap(w, r, RoleNone, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		if err := setStarTx(tx, meta.ID, userId, on); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, map[string]interface{}{"stars": starCountTx(tx, meta.ID), "starred": on}, nil
	})
}

func (h mapHandlers) star(w http.ResponseWriter, r *http.Request)   { h.setStar(w, r, true) }
func (h mapHandlers) unstar(w http.ResponseWriter, r *http.Request) { h.setStar(w, r, false) }

// restore sets a node's title and description back to an earlier version.
func (h mapHandlers) restore(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Version int `json:"version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleEditor, true, func(tx *bolt.Tx, meta MapMeta, _ int, userId string) (int, interface{}, error) {
		user, err := getUserRx(tx, userId)
		if err != nil {
			return 0, nil, err
		}
		nodeId := mux.Vars(r)["nodeId"]
		if err := restoreNodeTx(tx, h.clock, meta.ID, nodeId, body.Version, user); err != nil {
			return 0, nil, err
		}
		list, err := nodeHistoryTx(tx, meta.ID, nodeId)
		return http.StatusOK, list, err
	})
}

// notifications lists the caller's notifications, newest first.
func (h mapHandlers) notifications(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var body struct {
		Items  []NotificationView `json:"items"`
		Unread int                `json:"unread"`
	}
	h.db.View(func(tx *bolt.Tx) error {
		body.Items, body.Unread = notificationsTx(tx, h.clock.Now(), userId)
		return nil
	})
	writeJSON(w, http.StatusOK, body)
}

// readNotifications marks notifications read: the given ones, or all.
func (h mapHandlers) readNotifications(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var body struct {
		Seqs []int `json:"seqs"`
	}
	json.NewDecoder(r.Body).Decode(&body)
	if err := h.db.Update(func(tx *bolt.Tx) error { return markReadTx(tx, h.clock.Now(), userId, body.Seqs) }); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---------- discussions ----------

// discussions lists the map's discussions (?node= for one node's, ?kind=
// discussion or request for one kind; both kinds by default).
func (h mapHandlers) discussions(w http.ResponseWriter, r *http.Request) {
	kind := "any"
	if k := r.URL.Query().Get("kind"); k != "" {
		var ok bool
		if kind, ok = normalKind(k); !ok {
			writeError(w, http.StatusBadRequest, errors.New("kind must be discussion or request"))
			return
		}
	}
	h.withMap(w, r, RoleNone, false, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		out := []DiscussionView{}
		for _, d := range listThreadsTx(tx, meta.ID, r.URL.Query().Get("node"), kind) {
			out = append(out, discussionViewTx(tx, d, userId, role))
		}
		return http.StatusOK, out, nil
	})
}

// createDiscussion starts a discussion. Anyone signed in who can see the map can.
func (h mapHandlers) createDiscussion(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateCreate) {
		return
	}
	var req NewDiscussion
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withMap(w, r, RoleNone, true, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		d, err := createDiscussionTx(tx, h.clock, meta, req, userId)
		if err != nil {
			return 0, nil, err
		}
		kind := NoteDiscussionOpened
		if d.Kind == KindRequest {
			kind = NoteRequestOpened
		}
		if err := notifyTx(tx, h.clock, append(mapMaintainersTx(tx, meta), watchersTx(tx, meta)...), Notification{Kind: kind, Actor: userId, MapID: meta.ID, Discussion: d.Number, Text: d.Title}); err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, discussionViewTx(tx, d, userId, role), nil
	})
}

func (h mapHandlers) withDiscussion(w http.ResponseWriter, r *http.Request, write bool,
	fn func(tx *bolt.Tx, meta MapMeta, d Discussion, role int, userId string) (int, interface{}, error)) {
	h.withMap(w, r, RoleNone, write, func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error) {
		var n int
		fmt.Sscanf(mux.Vars(r)["n"], "%d", &n)
		d, err := getDiscussionTx(tx, meta.ID, n)
		if err != nil {
			return 0, nil, err
		}
		return fn(tx, meta, d, role, userId)
	})
}

func (h mapHandlers) discussion(w http.ResponseWriter, r *http.Request) {
	h.withDiscussion(w, r, false, func(tx *bolt.Tx, _ MapMeta, d Discussion, role int, userId string) (int, interface{}, error) {
		return http.StatusOK, discussionViewTx(tx, d, userId, role), nil
	})
}

func (h mapHandlers) commentDiscussion(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateComment) {
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withDiscussion(w, r, true, func(tx *bolt.Tx, meta MapMeta, d Discussion, role int, userId string) (int, interface{}, error) {
		d, err := commentDiscussionTx(tx, h.clock, d, userId, body.Body)
		if err != nil {
			return 0, nil, err
		}
		to := []string{d.Author}
		for _, c := range d.Comments {
			to = append(to, c.Author)
		}
		if err := notifyTx(tx, h.clock, to, Notification{Kind: NoteDiscussionComment, Actor: userId, MapID: meta.ID, Discussion: d.Number, Text: d.Title}); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, discussionViewTx(tx, d, userId, role), nil
	})
}

// editDiscussion changes a discussion's title or opening post: its author only.
func (h mapHandlers) editDiscussion(w http.ResponseWriter, r *http.Request) {
	var e DiscussionEdit
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withDiscussion(w, r, true, func(tx *bolt.Tx, _ MapMeta, d Discussion, role int, userId string) (int, interface{}, error) {
		d, err := editDiscussionTx(tx, h.clock, d, userId, e)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, discussionViewTx(tx, d, userId, role), nil
	})
}

// deleteDiscussion removes a discussion and its replies: its author or the map's maintainers.
func (h mapHandlers) deleteDiscussion(w http.ResponseWriter, r *http.Request) {
	h.withDiscussion(w, r, true, func(tx *bolt.Tx, _ MapMeta, d Discussion, role int, userId string) (int, interface{}, error) {
		return http.StatusNoContent, nil, deleteDiscussionTx(tx, d, userId, role)
	})
}

func replyID(r *http.Request) int {
	var c int
	fmt.Sscanf(mux.Vars(r)["c"], "%d", &c)
	return c
}

// editReply changes a reply: its author only.
func (h mapHandlers) editReply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withDiscussion(w, r, true, func(tx *bolt.Tx, _ MapMeta, d Discussion, role int, userId string) (int, interface{}, error) {
		d, err := editReplyTx(tx, h.clock, d, replyID(r), userId, body.Body)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, discussionViewTx(tx, d, userId, role), nil
	})
}

// deleteReply removes a reply: its author or the map's maintainers.
func (h mapHandlers) deleteReply(w http.ResponseWriter, r *http.Request) {
	h.withDiscussion(w, r, true, func(tx *bolt.Tx, _ MapMeta, d Discussion, role int, userId string) (int, interface{}, error) {
		d, err := deleteReplyTx(tx, d, replyID(r), userId, role)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, discussionViewTx(tx, d, userId, role), nil
	})
}

// discussionStatus closes or reopens a discussion: its author or the map's maintainers.
func (h mapHandlers) discussionStatus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withDiscussion(w, r, true, func(tx *bolt.Tx, _ MapMeta, d Discussion, role int, userId string) (int, interface{}, error) {
		if !canCloseDiscussion(d, userId, role) {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only its author or the map's maintainers can do that"}
		}
		d, err := setDiscussionStatusTx(tx, h.clock, d, userId, body.Status)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, discussionViewTx(tx, d, userId, role), nil
	})
}
