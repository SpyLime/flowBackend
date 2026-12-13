package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/go-pkgz/auth/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// doPower is f.do with the admin-power header set; it returns the code and the raw body.
func (f *mapsFixture) doPower(method, path, userId string, body interface{}, use bool) (int, map[string]interface{}) {
	var buf bytes.Buffer
	if body != nil {
		require.NoError(f.t, json.NewEncoder(&buf).Encode(body))
	}
	f.clock.Tick()
	req := httptest.NewRequest(method, path, &buf)
	if use {
		req.Header.Set(AdminPowerHeader, "use")
	}
	jwt, err := createUserToken(token.User{ID: userId, Name: userId}, f.secret)
	require.NoError(f.t, err)
	req.AddCookie(&http.Cookie{Name: "flow_jwt", Value: jwt})
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	out := map[string]interface{}{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (f *mapsFixture) adminNotes(userId string) []NotificationView {
	var got struct {
		Items []NotificationView `json:"items"`
	}
	require.Equal(f.t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", userId, nil, &got))
	var out []NotificationView
	for _, n := range got.Items {
		if n.Kind == NoteAdminAction {
			out = append(out, n)
		}
	}
	return out
}

func TestAdminPower(t *testing.T) {
	f := newMapsFixture(t, "admin-power")
	var pub, priv MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Open Guard"}, &pub))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Secret", Visibility: VisibilityPrivate}, &priv))

	// seeing needs no asking: the admin still sees everything, and learns their real role
	var seen MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+priv.ID, "google_admin", nil, &seen))
	assert.Equal(t, RoleOwner, seen.MyRole, "acts as owner when asked")
	assert.Equal(t, RoleNone, seen.RealRole, "but has no role of their own")

	// changing settings: refused with admin_power until they ask to use it
	path := "/api/v1/maps/" + pub.ID
	code, body := f.doPower(http.MethodPatch, path, "google_admin", MapUpdate{Description: strPtr("tidied")}, false)
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, "admin_power", body["code"])
	assert.Empty(t, f.adminNotes("google_alice"), "nothing happened, so nothing to tell")

	code, _ = f.doPower(http.MethodPatch, path, "google_admin", MapUpdate{Description: strPtr("tidied")}, true)
	assert.Equal(t, http.StatusOK, code)
	notes := f.adminNotes("google_alice")
	require.Len(t, notes, 1, "the owner hears about it")
	assert.Equal(t, "changed the settings of|Open Guard", notes[0].Text)

	code, _ = f.doPower(http.MethodPatch, path, "google_admin", MapUpdate{Description: strPtr("again")}, true)
	assert.Equal(t, http.StatusOK, code)
	assert.Len(t, f.adminNotes("google_alice"), 1, "the same change again soon after isn't announced twice")

	// a private map they can't really see is the same: asked first
	code, body = f.doPower(http.MethodPatch, "/api/v1/maps/"+priv.ID, "google_admin", MapUpdate{Description: strPtr("x")}, false)
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, "admin_power", body["code"])

	// editing a node: same
	var md struct {
		Nodes []struct {
			Id string `json:"id"`
		} `json:"nodes"`
	}
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/map/"+pub.ID, "google_alice", nil, &md))
	require.NotEmpty(t, md.Nodes)
	colorPath := "/api/v1/maps/" + pub.ID + "/nodes/" + url.PathEscape(md.Nodes[0].Id) + "/color"
	code, body = f.doPower(http.MethodPut, colorPath, "google_admin", map[string]string{"color": "#ff0000"}, false)
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, "admin_power", body["code"])
	code, _ = f.doPower(http.MethodPut, colorPath, "google_admin", map[string]string{"color": "#ff0000"}, true)
	assert.Equal(t, http.StatusOK, code)
	assert.Len(t, f.adminNotes("google_alice"), 2)

	// someone else's discussion: only its author may edit it, so admin power isn't offered...
	var d Discussion
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+pub.ID+"/discussions", "google_bob", NewDiscussion{Title: "Question"}, &d))
	dPath := "/api/v1/maps/" + pub.ID + "/discussions/" + strconv.Itoa(d.Number)
	code, body = f.doPower(http.MethodPatch, dPath, "google_admin", map[string]string{"title": "Better question"}, false)
	assert.Equal(t, http.StatusForbidden, code)
	assert.NotEqual(t, "admin_power", body["code"], "admin power wouldn't help, so don't offer it")
	// ...but deleting it, which admin power allows, is offered
	code, body = f.doPower(http.MethodDelete, dPath, "google_admin", nil, false)
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, "admin_power", body["code"])
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, dPath, "google_alice", nil, nil), "the refused attempt changed nothing")
	code, _ = f.doPower(http.MethodDelete, dPath, "google_admin", nil, true)
	assert.Equal(t, http.StatusNoContent, code)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, dPath, "google_alice", nil, nil))

	// things anyone may do, and an admin's own maps, need no asking
	code, _ = f.doPower(http.MethodPost, "/api/v1/maps/"+pub.ID+"/discussions", "google_admin", NewDiscussion{Title: "Hi"}, false)
	assert.Equal(t, http.StatusCreated, code)
	var mine MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_admin", NewMapRequest{Title: "Admin Map"}, &mine))
	code, _ = f.doPower(http.MethodPatch, "/api/v1/maps/"+mine.ID, "google_admin", MapUpdate{Description: strPtr("mine")}, false)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, mine.MyRole, mine.RealRole)

	// people who aren't admins are unaffected by the header
	code, body = f.doPower(http.MethodPatch, path, "google_bob", MapUpdate{Description: strPtr("bob")}, true)
	assert.Equal(t, http.StatusForbidden, code)
	assert.NotEqual(t, "admin_power", body["code"])
	assert.False(t, strings.Contains(strings.ToLower(asString(body["error"])), "admin"))
}

func strPtr(s string) *string { return &s }

func asString(v interface{}) string {
	s, _ := v.(string)
	return s
}
