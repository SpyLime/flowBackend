package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (f *forkFixture) makeOrg(user, handle string) OrgView {
	var o OrgView
	require.Equal(f.t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/orgs", user, NewOrgRequest{Handle: handle, Name: "Gym " + handle}, &o))
	return o
}

func TestOrgOwnsMapsAndGivesRoles(t *testing.T) {
	f := newForkFixture(t, "org_roles")
	o := f.makeOrg("google_alice", "tenth-planet")
	assert.Equal(t, "admin", o.MyRole)

	// handles are shared with users
	assert.Equal(t, http.StatusConflict, f.do(http.MethodPost, "/api/v1/orgs", "google_bob", NewOrgRequest{Handle: "tenth-planet", Name: "Copy"}, nil))

	// Alice makes a private map in the org
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice",
		NewMapRequest{Title: "Curriculum", Visibility: VisibilityPrivate, Owner: "tenth-planet"}, &m))
	assert.Equal(t, "tenth-planet", m.Owner.Handle)
	assert.True(t, m.Owner.Org)
	assert.Equal(t, RoleOwner, m.MyRole, "org admins act as owners")

	// Bob can't see it until he joins; then he gets the default role (editor)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/"+m.ID, "google_bob", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/orgs/tenth-planet/members/bob", "google_alice", map[string]string{"role": "member"}, nil))
	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID, "google_bob", nil, &d))
	assert.Equal(t, RoleEditor, d.MyRole)
	assert.Equal(t, 1, countKind(f.notes("google_bob"), NoteOrgAdded))

	// the default role is the org's to set
	viewer := RoleViewer
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/orgs/tenth-planet", "google_alice", OrgUpdate{DefaultRole: &viewer}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID, "google_bob", nil, &d))
	assert.Equal(t, RoleViewer, d.MyRole)

	// members can't manage the org
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPatch, "/api/v1/orgs/tenth-planet", "google_bob", OrgUpdate{DefaultRole: &viewer}, nil))

	// "Your maps" includes org maps
	var mine []MapSummary
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps?member=me", "google_bob", nil, &mine))
	found := false
	for _, s := range mine {
		found = found || s.ID == m.ID
	}
	assert.True(t, found)

	// the org's page lists its maps and members
	var prof struct {
		User UserRef      `json:"user"`
		Org  OrgView      `json:"org"`
		Maps []MapSummary `json:"maps"`
	}
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/tenth-planet", "google_bob", nil, &prof))
	assert.True(t, prof.User.Org)
	assert.Len(t, prof.Org.Members, 2)
	assert.Len(t, prof.Maps, 1)
}

func TestOrgKeepsAnAdminAndMembersCanLeave(t *testing.T) {
	f := newForkFixture(t, "org_admins")
	f.makeOrg("google_alice", "gym")
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodDelete, "/api/v1/orgs/gym/members/alice-smith", "google_alice", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/orgs/gym/members/bob", "google_alice", map[string]string{"role": "member"}, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodDelete, "/api/v1/orgs/gym/members/bob", "google_bob", nil, nil))

	var mine []OrgView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/orgs", "google_alice", nil, &mine))
	require.Len(t, mine, 1)
	assert.Equal(t, "gym", mine[0].Handle)
}

func TestMoveMapIntoOrgNeedsOrgAdmin(t *testing.T) {
	f := newForkFixture(t, "org_transfer")
	f.makeOrg("google_alice", "gym")
	var bobs MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's"}, &bobs))
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, "/api/v1/maps/"+bobs.ID+"/transfer", "google_bob", map[string]string{"handle": "gym"}, nil))

	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+f.up.ID+"/transfer", "google_alice", map[string]string{"handle": "gym"}, &d))
	assert.Equal(t, "gym", d.Owner.Handle)
	assert.Equal(t, RoleOwner, d.MyRole)

	// fork straight into an org
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/orgs/gym/members/bob", "google_alice", map[string]string{"role": "member"}, nil))
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{NewMapRequest: NewMapRequest{Title: "Gym copy", Owner: "gym"}})
	assert.Equal(t, "gym", fk.Owner.Handle)
}
