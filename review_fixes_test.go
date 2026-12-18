package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A fork owned by an org still follows a private map that the org's admins
// can see: the org itself is never a member of the map.
func TestOrgForkOfPrivateMapFollows(t *testing.T) {
	f := newForkFixture(t, "org_fork_private")
	f.makeOrg("google_alice", "gym")
	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))

	fk := f.fork(f.up.ID, "google_alice", ForkRequest{NewMapRequest: NewMapRequest{Owner: "gym", Visibility: VisibilityPrivate}})
	f.rename(f.up.ID, "google_alice", f.a, "Hip bump sweep")
	assert.Equal(t, "Hip bump sweep", f.node(fk.ID, f.a).Title, "the org's admin can see upstream, so the fork follows")

	var p SyncPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/compare", "google_alice", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+fk.ID+"/sync", "google_alice", nil, &p))
}

// Someone who knows an app's client_id can't use up that app's token budget
// from another address.
func TestOAuthTokenLimitKeepsIPs(t *testing.T) {
	f := newMapsFixture(t, "oauth_token_limit_ip")
	post := func(ip string) int {
		v := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"nope"}, "client_id": {"app-a"}}
		req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(v.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = ip + ":1"
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		return rec.Code
	}
	for i := 0; i < rateTokenIP.Max; i++ {
		require.NotEqual(t, http.StatusTooManyRequests, post("198.51.100.7"))
	}
	assert.Equal(t, http.StatusTooManyRequests, post("198.51.100.7"))
	assert.NotEqual(t, http.StatusTooManyRequests, post("203.0.113.9"), "the same app from elsewhere has its own budget")
}
