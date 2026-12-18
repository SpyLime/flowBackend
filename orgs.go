package main

// Organizations (a gym, a team): an org has a handle like a user's, and maps
// can belong to it at /<org handle>/<slug>. The org is the map's owner of
// record; its admins act as owners of every org map, its members get the
// org's default role on them, and anyone can still be given a role on one
// map as usual. Users keep their personal maps. (This relaxes D6: an org map
// has one owner, the org, but several people can act as its owner.)
//
//	orgs/<org id> -> Org     (org ids start with "org_"; handles live in handles/userhandles)

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

const (
	KeyOrgs      = "orgs"
	NoteOrgAdded = "org-added" // to someone added to an org; Text is "name|handle"

	OrgMember = 1
	OrgAdmin  = 2

	maxOrgDescription = 5000 // runes
)

type Org struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	DefaultRole int            `json:"defaultRole"` // map role members get on org maps
	Members     map[string]int `json:"members"`     // user id -> OrgMember or OrgAdmin
	CreatedAt   time.Time      `json:"createdAt"`
}

type OrgMemberView struct {
	UserRef
	Role string `json:"role"` // admin or member
}

// OrgView is an org as the API shows it.
type OrgView struct {
	ID          string          `json:"id"`
	Handle      string          `json:"handle"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	DefaultRole int             `json:"defaultRole"`
	Members     []OrgMemberView `json:"members"`
	MyRole      string          `json:"myRole,omitempty"` // admin, member or ""
	MapCount    int             `json:"mapCount"`
}

// NewOrgRequest is the body of POST /api/v1/orgs.
type NewOrgRequest struct {
	Handle      string `json:"handle"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// OrgUpdate is the body of PATCH /api/v1/orgs/{handle}.
type OrgUpdate struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	DefaultRole *int    `json:"defaultRole"`
}

func isOrgId(id string) bool { return strings.HasPrefix(id, "org_") }

func orgRoleName(r int) string {
	switch r {
	case OrgAdmin:
		return "admin"
	case OrgMember:
		return "member"
	}
	return ""
}

func getOrgTx(tx *bolt.Tx, orgId string) (Org, bool) {
	var o Org
	b := tx.Bucket([]byte(KeyOrgs))
	if b == nil || !isOrgId(orgId) {
		return o, false
	}
	v := b.Get([]byte(orgId))
	if v == nil || json.Unmarshal(v, &o) != nil {
		return o, false
	}
	return o, true
}

func putOrgTx(tx *bolt.Tx, o Org) error {
	b, err := tx.CreateBucketIfNotExists([]byte(KeyOrgs))
	if err != nil {
		return err
	}
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	return b.Put([]byte(o.ID), data)
}

func orgByHandleTx(tx *bolt.Tx, handle string) (Org, error) {
	id, ok := userIdForHandleTx(tx, handle)
	if !ok {
		return Org{}, &mapAccessError{http.StatusNotFound, "no organization with that handle"}
	}
	o, ok := getOrgTx(tx, id)
	if !ok {
		return Org{}, &mapAccessError{http.StatusNotFound, "no organization with that handle"}
	}
	return o, nil
}

// orgMapRole is the role userId gets on a map owned by namespace through the org.
func orgMapRoleTx(tx *bolt.Tx, namespace, userId string) int {
	if !isOrgId(namespace) {
		return RoleNone
	}
	o, ok := getOrgTx(tx, namespace)
	if !ok {
		return RoleNone
	}
	switch o.Members[userId] {
	case OrgAdmin:
		return RoleOwner
	case OrgMember:
		return o.DefaultRole
	}
	return RoleNone
}

// memberRoleTx is userId's role on the map from the map or its org, without
// the site admin's blanket access.
func memberRoleTx(tx *bolt.Tx, meta MapMeta, userId string) int {
	r := meta.Roles[userId]
	if o := orgMapRoleTx(tx, meta.Namespace, userId); o > r {
		r = o
	}
	return r
}

// ownerPeopleTx is who to tell about something happening to maps in
// namespace: the user, or an org's admins.
func ownerPeopleTx(tx *bolt.Tx, namespace string) []string {
	o, ok := getOrgTx(tx, namespace)
	if !ok {
		return []string{namespace}
	}
	var out []string
	for id, r := range o.Members {
		if r == OrgAdmin {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func newOrgId() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "org_" + hex.EncodeToString(b)
}

func createOrgTx(tx *bolt.Tx, clock Clock, req NewOrgRequest, userId string) (Org, error) {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return Org{}, errors.New("give the organization a name")
	}
	if len(req.Name) > 100 {
		return Org{}, errors.New("organization names are at most 100 characters")
	}
	handle := strings.ToLower(strings.TrimSpace(req.Handle))
	if handle == "" {
		handle = slugify(req.Name, 39)
	}
	if _, taken := userIdForHandleTx(tx, handle); taken {
		return Org{}, &mapAccessError{http.StatusConflict, "that handle is taken"}
	}
	if utf8.RuneCountInString(strings.TrimSpace(req.Description)) > maxOrgDescription {
		return Org{}, fmt.Errorf("descriptions are at most %d characters", maxOrgDescription)
	}
	o := Org{
		ID: newOrgId(), Name: req.Name, Description: strings.TrimSpace(req.Description),
		DefaultRole: RoleEditor, Members: map[string]int{userId: OrgAdmin}, CreatedAt: clock.Now(),
	}
	if err := setHandleTx(tx, o.ID, handle); err != nil {
		return Org{}, err
	}
	return o, putOrgTx(tx, o)
}

func orgMapCountTx(tx *bolt.Tx, orgId string) int {
	n := 0
	if b := tx.Bucket([]byte(KeyMaps)); b != nil {
		b.ForEach(func(_, v []byte) error {
			var m MapMeta
			if json.Unmarshal(v, &m) == nil && m.Namespace == orgId {
				n++
			}
			return nil
		})
	}
	return n
}

func orgViewTx(tx *bolt.Tx, o Org, userId string) OrgView {
	v := OrgView{ID: o.ID, Handle: handleOfTx(tx, o.ID), Name: o.Name, Description: o.Description, DefaultRole: o.DefaultRole,
		Members: []OrgMemberView{}, MyRole: orgRoleName(o.Members[userId]), MapCount: orgMapCountTx(tx, o.ID)}
	for id, r := range o.Members {
		v.Members = append(v.Members, OrgMemberView{UserRef: userRefTx(tx, id), Role: orgRoleName(r)})
	}
	sort.Slice(v.Members, func(i, j int) bool {
		if v.Members[i].Role != v.Members[j].Role {
			return v.Members[i].Role == "admin"
		}
		return v.Members[i].Handle < v.Members[j].Handle
	})
	return v
}

func adminCount(o Org) int {
	n := 0
	for _, r := range o.Members {
		if r == OrgAdmin {
			n++
		}
	}
	return n
}

// setOrgMemberTx gives userId an org role (0 removes them), keeping at least one admin.
func setOrgMemberTx(tx *bolt.Tx, o Org, userId string, role int) (Org, error) {
	if role < 0 || role > OrgAdmin {
		return o, errors.New("role must be admin or member")
	}
	// removing works even when the account is gone, so a deleted user's
	// membership can still be cleaned up
	if role > 0 {
		if _, err := getUserRx(tx, userId); err != nil {
			return o, errors.New("no such user")
		}
	}
	if o.Members[userId] == OrgAdmin && role != OrgAdmin && adminCount(o) == 1 {
		return o, errors.New("an organization needs at least one admin; make someone else an admin first")
	}
	if role == 0 {
		delete(o.Members, userId)
	} else {
		o.Members[userId] = role
	}
	return o, putOrgTx(tx, o)
}

// myOrgsTx lists the orgs userId belongs to.
func myOrgsTx(tx *bolt.Tx, userId string) []OrgView {
	out := []OrgView{}
	if b := tx.Bucket([]byte(KeyOrgs)); b != nil {
		b.ForEach(func(_, v []byte) error {
			var o Org
			if json.Unmarshal(v, &o) == nil && o.Members[userId] > 0 {
				out = append(out, orgViewTx(tx, o, userId))
			}
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Handle < out[j].Handle })
	return out
}

// ---------- handlers ----------

// withOrg runs fn on the org named in the URL. Changes need an org admin.
func (h mapHandlers) withOrg(w http.ResponseWriter, r *http.Request, write bool,
	fn func(tx *bolt.Tx, o Org, userId string) (int, interface{}, error)) {
	userId := requestUserId(r)
	if write && userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var status int
	var body interface{}
	run := func(tx *bolt.Tx) error {
		o, err := orgByHandleTx(tx, mux.Vars(r)["handle"])
		if err != nil {
			return err
		}
		status, body, err = fn(tx, o, userId)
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

func requireOrgAdmin(tx *bolt.Tx, o Org, userId string) error {
	if o.Members[userId] == OrgAdmin {
		return nil
	}
	if u, err := getUserRx(tx, userId); err == nil && u.Role == KeyAdmin {
		return nil
	}
	return &mapAccessError{http.StatusForbidden, "only the organization's admins can do that"}
}

func (h mapHandlers) createOrg(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateCreate) {
		return
	}
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in to create an organization"))
		return
	}
	var req NewOrgRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var view OrgView
	err := h.db.Update(func(tx *bolt.Tx) error {
		o, err := createOrgTx(tx, h.clock, req, userId)
		if err != nil {
			return err
		}
		view = orgViewTx(tx, o, userId)
		return nil
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

func (h mapHandlers) org(w http.ResponseWriter, r *http.Request) {
	h.withOrg(w, r, false, func(tx *bolt.Tx, o Org, userId string) (int, interface{}, error) {
		return http.StatusOK, orgViewTx(tx, o, userId), nil
	})
}

func (h mapHandlers) updateOrg(w http.ResponseWriter, r *http.Request) {
	var u OrgUpdate
	if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withOrg(w, r, true, func(tx *bolt.Tx, o Org, userId string) (int, interface{}, error) {
		if err := requireOrgAdmin(tx, o, userId); err != nil {
			return 0, nil, err
		}
		if u.Name != nil {
			name := strings.TrimSpace(*u.Name)
			if name == "" || len(name) > 100 {
				return 0, nil, errors.New("organization names are 1-100 characters")
			}
			o.Name = name
		}
		if u.Description != nil {
			desc := strings.TrimSpace(*u.Description)
			if utf8.RuneCountInString(desc) > maxOrgDescription {
				return 0, nil, fmt.Errorf("descriptions are at most %d characters", maxOrgDescription)
			}
			o.Description = desc
		}
		if u.DefaultRole != nil {
			if *u.DefaultRole < RoleViewer || *u.DefaultRole > RoleMaintainer {
				return 0, nil, errors.New("members' default role must be viewer, editor or maintainer")
			}
			o.DefaultRole = *u.DefaultRole
		}
		if err := putOrgTx(tx, o); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, orgViewTx(tx, o, userId), nil
	})
}

func (h mapHandlers) setOrgMember(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Role string `json:"role"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	role := map[string]int{"admin": OrgAdmin, "member": OrgMember}[body.Role]
	if role == 0 {
		writeError(w, http.StatusBadRequest, errors.New("role must be admin or member"))
		return
	}
	h.withOrg(w, r, true, func(tx *bolt.Tx, o Org, userId string) (int, interface{}, error) {
		if err := requireOrgAdmin(tx, o, userId); err != nil {
			return 0, nil, err
		}
		member, ok := userIdForHandleTx(tx, mux.Vars(r)["user"])
		if !ok || isOrgId(member) {
			return 0, nil, &mapAccessError{http.StatusNotFound, "no user with that handle"}
		}
		isNew := o.Members[member] == 0
		o, err := setOrgMemberTx(tx, o, member, role)
		if err != nil {
			return 0, nil, err
		}
		if isNew {
			if err := notifyTx(tx, h.clock, []string{member}, Notification{Kind: NoteOrgAdded, Actor: userId, Text: o.Name + "|" + handleOfTx(tx, o.ID)}); err != nil {
				return 0, nil, err
			}
		}
		return http.StatusOK, orgViewTx(tx, o, userId), nil
	})
}

// removeOrgMember: admins remove anyone; members can leave.
func (h mapHandlers) removeOrgMember(w http.ResponseWriter, r *http.Request) {
	h.withOrg(w, r, true, func(tx *bolt.Tx, o Org, userId string) (int, interface{}, error) {
		member, ok := userIdForHandleTx(tx, mux.Vars(r)["user"])
		if !ok || o.Members[member] == 0 {
			return 0, nil, &mapAccessError{http.StatusNotFound, "they aren't a member"}
		}
		if member != userId {
			if err := requireOrgAdmin(tx, o, userId); err != nil {
				return 0, nil, err
			}
		}
		o, err := setOrgMemberTx(tx, o, member, 0)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, orgViewTx(tx, o, userId), nil
	})
}

func (h mapHandlers) myOrgs(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var out []OrgView
	h.db.View(func(tx *bolt.Tx) error {
		out = myOrgsTx(tx, userId)
		return nil
	})
	writeJSON(w, http.StatusOK, out)
}

// moveToOrgTx hands a map the caller just made to the org named by handle
// (empty: leave it with the caller). Any member of the org can do this.
func moveToOrgTx(tx *bolt.Tx, clock Clock, meta MapMeta, handle, userId string) (MapMeta, error) {
	if handle == "" || strings.EqualFold(handle, handleOfTx(tx, userId)) {
		return meta, nil
	}
	o, err := orgByHandleTx(tx, handle)
	if err != nil {
		return meta, err
	}
	if o.Members[userId] == 0 {
		return meta, &mapAccessError{http.StatusForbidden, "you can only make maps in organizations you belong to"}
	}
	return transferMapTx(tx, clock, meta, o.ID)
}
