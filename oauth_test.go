package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tokenForm posts to /oauth/token.
func (f *mapsFixture) tokenForm(v url.Values) (int, map[string]interface{}) {
	req := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	var out map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (f *mapsFixture) raw(method, path string, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	return rec
}

func challengeOf(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestOAuthConnect(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "oauth")
	srv := httptest.NewServer(f.srv)
	t.Cleanup(srv.Close)

	// discovery
	rec := f.raw(http.MethodGet, "/.well-known/oauth-protected-resource/mcp", "")
	require.Equal(t, http.StatusOK, rec.Code)
	var prm map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prm))
	assert.Equal(t, site()+"/mcp", prm["resource"])
	rec = f.raw(http.MethodGet, "/.well-known/oauth-authorization-server", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"S256"`)
	assert.Equal(t, "*", rec.Header().Get("Access-Control-Allow-Origin"))
	rec = f.raw(http.MethodPost, "/mcp", "{}")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/mcp")

	// registration
	rec = f.raw(http.MethodPost, "/oauth/register", `{"redirect_uris":["http://evil.example/cb"],"client_name":"x"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code, "http only to this computer")
	rec = f.raw(http.MethodPost, "/oauth/register", `{"redirect_uris":["https://claude.ai/api/mcp/auth_callback"],"client_name":"Claude"}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var reg map[string]interface{}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &reg))
	clientId := reg["client_id"].(string)

	verifier := strings.Repeat("v", 50)
	ask := url.Values{"client_id": {clientId}, "redirect_uri": {"https://claude.ai/api/mcp/auth_callback"}, "response_type": {"code"},
		"state": {"st8"}, "code_challenge": {challengeOf(verifier)}, "code_challenge_method": {"S256"}, "scope": {"read build"},
		"resource": {site() + "/mcp"}}

	// authorize hands over to /connect; a wrong redirect never goes back to the app
	rec = f.raw(http.MethodGet, "/oauth/authorize?"+ask.Encode(), "")
	require.Equal(t, http.StatusFound, rec.Code)
	assert.True(t, strings.HasPrefix(rec.Header().Get("Location"), site()+"/connect?"), rec.Header().Get("Location"))
	bad := url.Values{}
	for k, v := range ask {
		bad[k] = v
	}
	bad.Set("redirect_uri", "https://evil.example/cb")
	rec = f.raw(http.MethodGet, "/oauth/authorize?"+bad.Encode(), "")
	assert.Contains(t, rec.Header().Get("Location"), "/connect?problem=")

	// the person sees the request; without AI access they can't approve
	var info ConnectRequest
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/oauth/request?"+ask.Encode(), "google_alice", nil, &info))
	assert.Equal(t, "Claude", info.App)
	assert.Equal(t, "claude.ai", info.AppHost)
	assert.Equal(t, ScopeBuild, info.Scope)
	assert.False(t, info.Allowed)
	req := AuthorizeRequest{ClientID: clientId, RedirectURI: ask.Get("redirect_uri"), ResponseType: "code", State: "st8",
		CodeChallenge: challengeOf(verifier), Method: "S256", Scope: "read build"}
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, "/api/v1/oauth/approve", "google_alice", map[string]interface{}{"request": req, "scope": "build", "approve": true}, nil))
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPut, "/api/v1/admin/ai-access/alice-smith", "google_admin", nil, nil))

	// deny goes back with access_denied
	var back map[string]string
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/oauth/approve", "google_alice", map[string]interface{}{"request": req, "approve": false}, &back))
	assert.Contains(t, back["redirect"], "error=access_denied")

	approve := func(scope string) string {
		var back map[string]string
		require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/oauth/approve", "google_alice", map[string]interface{}{"request": req, "scope": scope, "approve": true}, &back))
		u, err := url.Parse(back["redirect"])
		require.NoError(t, err)
		assert.Equal(t, "claude.ai", u.Host)
		assert.Equal(t, "st8", u.Query().Get("state"))
		return u.Query().Get("code")
	}
	exchange := func(code, verifier string) (int, map[string]interface{}) {
		return f.tokenForm(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientId},
			"redirect_uri": {req.RedirectURI}, "code_verifier": {verifier}})
	}

	// a wrong verifier fails, and spends the code
	code := approve("build")
	status, out := exchange(code, strings.Repeat("w", 50))
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "invalid_grant", out["error"])
	status, _ = exchange(code, verifier)
	assert.Equal(t, http.StatusBadRequest, status, "codes work once")

	code = approve("build")
	status, out = exchange(code, verifier)
	require.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, "build", out["scope"])
	access, refresh := out["access_token"].(string), out["refresh_token"].(string)
	assert.True(t, strings.HasPrefix(access, accessPrefix))

	// the access token works on /mcp
	s, err := connectMCP(t, srv.URL, access)
	require.NoError(t, err)
	made := s.ok("create_map", map[string]any{"title": "Via OAuth", "nodes": []any{map[string]any{"key": "a", "title": "A"}}})
	assert.NotEmpty(t, made["map_id"])

	// refresh rotates
	status, out = f.tokenForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientId}})
	require.Equal(t, http.StatusOK, status, out)
	access2 := out["access_token"].(string)
	status, _ = f.tokenForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientId}})
	assert.Equal(t, http.StatusBadRequest, status, "a refresh token works once")
	_, err = connectMCP(t, srv.URL, access2)
	require.NoError(t, err)

	// connected apps: listed, and disconnecting stops the app
	var conns []OAuthGrant
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/connections", "google_alice", nil, &conns))
	require.Len(t, conns, 1)
	assert.Equal(t, "Claude", conns[0].ClientName)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodDelete, "/api/v1/me/connections/"+conns[0].ID, "google_bob", nil, nil))
	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/me/connections/"+conns[0].ID, "google_alice", nil, nil))
	_, err = connectMCP(t, srv.URL, access2)
	assert.Error(t, err)

	// an app that asked only to read gets read, whatever is ticked
	req.Scope = "read"
	code = approve("build")
	status, out = exchange(code, verifier)
	require.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, "read", out["scope"])
	s, err = connectMCP(t, srv.URL, out["access_token"].(string))
	require.NoError(t, err)
	_, e := s.call("create_map", map[string]any{"title": "No", "nodes": []any{map[string]any{"key": "a", "title": "A"}}})
	assert.Contains(t, e, "can only read")
}

func TestRedirectMatching(t *testing.T) {
	assert.True(t, redirectMatches([]string{"http://localhost:1234/callback"}, "http://localhost:5555/callback"), "loopback, any port")
	assert.False(t, redirectMatches([]string{"http://localhost:1234/callback"}, "http://localhost:5555/other"))
	assert.False(t, redirectMatches([]string{"https://claude.ai/cb"}, "https://claude.ai/cb2"))
	assert.NoError(t, checkRedirectURI("cursor://anysphere.cursor-mcp/oauth/callback"))
	assert.Error(t, checkRedirectURI("javascript:alert(1)"))
	assert.Error(t, checkRedirectURI("http://example.com/cb"))
	assert.NoError(t, checkRedirectURI("http://127.0.0.1:33418/cb"))
}
