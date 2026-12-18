package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// privateWithBob makes Alice's map private with Bob as a viewer, and gives Bob
// a fork of it.
func privateWithBob(t *testing.T, f *forkFixture) MapDetail {
	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/members/bob", "google_alice", map[string]int{"role": RoleViewer}, nil))
	return f.fork(f.up.ID, "google_bob", ForkRequest{})
}

// A profile doesn't list activity on maps the visitor can't see.
func TestProfileHidesPrivateActivity(t *testing.T) {
	f := newForkFixture(t, "profile_private") // Alice made Sweep and Choke on "Guard"
	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))

	titles := func(viewer string) []string {
		var u openapi.User
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/user/google_alice", viewer, nil, &u))
		out := []string{}
		for _, c := range u.Created {
			out = append(out, c.Title)
		}
		return out
	}
	assert.Contains(t, titles("google_alice"), "Sweep", "her own page shows everything")
	assert.NotContains(t, titles(""), "Sweep", "anonymous visitors don't see private node titles")
	assert.NotContains(t, titles("google_bob"), "Sweep")
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+f.up.ID+"/members/bob", "google_alice", map[string]int{"role": RoleViewer}, nil))
	assert.Contains(t, titles("google_bob"), "Sweep", "a member of the map sees it")
}

// Edits on a private map stop reaching the fork of someone removed from it,
// and they can't read upstream through compare or sync either.
func TestRemovedViewerStopsSeeingUpstream(t *testing.T) {
	f := newForkFixture(t, "removed_viewer")
	fk := privateWithBob(t, f)

	f.rename(f.up.ID, "google_alice", f.a, "Hip bump sweep")
	assert.Equal(t, "Hip bump sweep", f.node(fk.ID, f.a).Title, "still a viewer: the fork follows")
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/compare", "google_bob", nil, nil))

	require.Equal(t, http.StatusOK, f.do(http.MethodDelete, "/api/v1/maps/"+f.up.ID+"/members/bob", "google_alice", nil, nil))
	f.rename(f.up.ID, "google_alice", f.a, "Secret sweep")
	assert.Equal(t, "Hip bump sweep", f.node(fk.ID, f.a).Title, "removed: later edits don't reach the fork")

	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/compare", "google_bob", nil, nil))
	var p SyncPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync", "google_bob", nil, &p))
	assert.Empty(t, p.Updates)
	assert.Empty(t, p.Nodes)
}

// A release holding nodes picked from a private map keeps the map from going
// public even after those nodes were deleted from the live map.
func TestPublishingRefusedForPrivateReleases(t *testing.T) {
	f := newForkFixture(t, "private_releases")
	privateWithBob(t, f)
	public := VisibilityPublic

	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Mine", Visibility: VisibilityPrivate}, &mine))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/pick", "google_bob",
		PickRequest{From: f.up.ID, NodeIds: []string{f.bK}}, nil))
	var rel ReleaseSummary
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+mine.ID+"/releases", "google_bob", NewRelease{Name: "v1"}, &rel))
	q := url.Values{"nodeId": {f.bK}, "tid": {mine.ID}}
	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/node?"+q.Encode(), "google_bob", nil, nil))

	rec := httptestPatch(f, "/api/v1/maps/"+mine.ID, "google_bob", MapUpdate{Visibility: &public})
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Body.String(), "v1")
	assert.Contains(t, rec.Body.String(), "Delete those releases")

	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/maps/"+mine.ID+"/releases/"+rel.Tag, "google_bob", nil, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+mine.ID, "google_bob", MapUpdate{Visibility: &public}, nil))
}

func httptestPatch(f *forkFixture, path, user string, body interface{}) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	require.NoError(f.t, json.NewEncoder(&buf).Encode(body))
	req := httptest.NewRequest(http.MethodPatch, path, &buf)
	jwt, err := createUserToken(token.User{ID: user, Name: user}, f.secret)
	require.NoError(f.t, err)
	req.AddCookie(&http.Cookie{Name: "flow_jwt", Value: jwt})
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec
}

// Deleting the newest discussion doesn't free its number.
func TestDiscussionNumbersAreNotReused(t *testing.T) {
	f := newForkFixture(t, "discussion_numbers")
	base := "/api/v1/maps/" + f.up.ID + "/discussions"
	var d DiscussionView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "One"}, &d))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Two"}, &d))
	assert.Equal(t, 2, d.Number)
	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, base+"/2", "google_bob", nil, nil))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Three"}, &d))
	assert.Equal(t, 3, d.Number)

	// data from before the sequence: the highest key seeds it
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		require.NoError(t, putDiscussionTx(tx, Discussion{Number: 9, MapID: f.up.ID, Title: "Old", Status: DiscussionOpen}))
		n, err := nextDiscussionNumberTx(tx, f.up.ID)
		require.NoError(t, err)
		assert.Equal(t, 10, n)
		return nil
	}))
}

// Free text has size limits.
func TestTextLimits(t *testing.T) {
	f := newForkFixture(t, "text_limits")
	base := "/api/v1/maps/" + f.up.ID + "/discussions"
	long := func(n int) string { return strings.Repeat("é", n) }
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: long(maxThreadTitle + 1)}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Hi", Body: long(maxThreadBody + 1)}, nil))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: long(maxThreadTitle), Body: long(maxThreadBody)}, nil),
		"the limits count characters, not bytes")
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, base+"/1/comments", "google_bob", map[string]string{"body": long(maxThreadBody + 1)}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/issues", "google_bob", map[string]string{"kind": "bug", "title": long(maxThreadTitle + 1)}, nil))

	f.makeOrg("google_alice", "gym")
	desc := long(maxOrgDescription + 1)
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPatch, "/api/v1/orgs/gym", "google_alice", OrgUpdate{Description: &desc}, nil))
	desc = long(maxOrgDescription)
	assert.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/orgs/gym", "google_alice", OrgUpdate{Description: &desc}, nil))

	// no body on /api over 1 MiB
	big := `{"title":"x","body":"` + strings.Repeat("a", maxAPIBody) + `"}`
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, base, "google_bob", rawJSON(big), nil))

	assert.True(t, isImportPath("/api/v1/import"))
	assert.True(t, isImportPath("/api/v1/import/preview"))
	assert.True(t, isImportPath("/api/v1/maps/abc/import"))
	assert.False(t, isImportPath("/api/v1/maps/abc/discussions"))
}

// rawJSON is sent as is by mapsFixture.do.
type rawJSON string

func (r rawJSON) MarshalJSON() ([]byte, error) { return []byte(r), nil }

// Removing someone from an org works even when their account is gone.
func TestOrgRemoveDeletedUser(t *testing.T) {
	f := newForkFixture(t, "org_ghost")
	v := f.makeOrg("google_alice", "gym")
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		o, ok := getOrgTx(tx, v.ID)
		require.True(t, ok)
		o.Members["google_ghost"] = OrgMember
		o, err := setOrgMemberTx(tx, o, "google_ghost", 0)
		require.NoError(t, err)
		assert.NotContains(t, o.Members, "google_ghost")
		_, err = setOrgMemberTx(tx, o, "google_ghost", OrgMember)
		assert.Error(t, err, "adding still needs a real account")
		return nil
	}))
}

// Someone can clear their own location and description.
func TestClearOwnProfileFields(t *testing.T) {
	f := newMapsFixture(t, "clear_profile")
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/user", "google_bob", openapi.User{Id: "google_bob", Location: "Austin", Description: "Blue belt"}, nil))
	u, err := getUser(f.db, "google_bob")
	require.NoError(t, err)
	require.Equal(t, "Austin", u.Location)
	u.Location, u.Description = "", ""
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/user", "google_bob", u, nil))
	u, err = getUser(f.db, "google_bob")
	require.NoError(t, err)
	assert.Empty(t, u.Location)
	assert.Empty(t, u.Description)

	// an admin's partial edit of someone else leaves the rest alone
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/user", "google_bob", openapi.User{Id: "google_bob", Location: "Austin"}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/user", "google_admin", openapi.User{Id: "google_bob", IsFlagged: true}, nil))
	u, err = getUser(f.db, "google_bob")
	require.NoError(t, err)
	assert.Equal(t, "Austin", u.Location)
}

// The token endpoint's limit is per app, not per IP: a vendor's connectors
// share egress IPs.
func TestOAuthTokenLimitPerClient(t *testing.T) {
	f := newMapsFixture(t, "oauth_token_limit")
	post := func(client string) int {
		code, _ := f.tokenForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"nope"}, "client_id": {client}})
		return code
	}
	for i := 0; i < rateTokenIP.Max; i++ {
		require.NotEqual(t, http.StatusTooManyRequests, post("app-a"))
	}
	assert.Equal(t, http.StatusTooManyRequests, post("app-a"))
	assert.NotEqual(t, http.StatusTooManyRequests, post("app-b"), "another app from the same IP has its own budget")
}
