package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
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
	assert.Equal(t, site()+"/connect?problem=bad_redirect", rec.Header().Get("Location"))
	// other problems are shown on the site too, never bounced to the app's address
	bad = url.Values{}
	for k, v := range ask {
		bad[k] = v
	}
	bad.Set("response_type", "token")
	rec = f.raw(http.MethodGet, "/oauth/authorize?"+bad.Encode(), "")
	assert.Equal(t, site()+"/connect?problem=bad_request", rec.Header().Get("Location"))
	bad.Set("response_type", "code")
	bad.Set("code_challenge", "short")
	rec = f.raw(http.MethodGet, "/oauth/authorize?"+bad.Encode(), "")
	assert.Equal(t, site()+"/connect?problem=bad_request", rec.Header().Get("Location"), "a challenge is a sha256")

	// the person sees the request; without AI access they can't approve
	var info ConnectRequest
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/oauth/request?"+ask.Encode(), "google_alice", nil, &info))
	assert.Equal(t, "Claude", info.App)
	assert.Equal(t, "claude.ai", info.AppHost)
	assert.Equal(t, "web", info.AppKind)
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

	// a code used again (copied) ends the connection it made
	status, _ = exchange(code, verifier)
	assert.Equal(t, http.StatusBadRequest, status)
	_, err = connectMCP(t, srv.URL, access)
	assert.Error(t, err, "replaying a code cut off its connection")
	code = approve("build")
	status, out = exchange(code, verifier)
	require.Equal(t, http.StatusOK, status, out)
	refresh = out["refresh_token"].(string)

	// refresh rotates; an old refresh token used again ends the connection
	status, out = f.tokenForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientId}})
	require.Equal(t, http.StatusOK, status, out)
	access2 := out["access_token"].(string)
	_, err = connectMCP(t, srv.URL, access2)
	require.NoError(t, err)
	status, out = f.tokenForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {out["refresh_token"].(string)}, "client_id": {"someone-else"}})
	assert.Equal(t, http.StatusBadRequest, status, "bound to its app")
	status, _ = f.tokenForm(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {clientId}})
	assert.Equal(t, http.StatusBadRequest, status, "a refresh token works once")
	_, err = connectMCP(t, srv.URL, access2)
	assert.Error(t, err, "replaying a refresh token cut off the connection")
	code = approve("build")
	status, out = exchange(code, verifier)
	require.Equal(t, http.StatusOK, status, out)
	access2 = out["access_token"].(string)

	// junk grant types are turned away before touching the database
	status, out = f.tokenForm(url.Values{"grant_type": {"password"}})
	assert.Equal(t, http.StatusBadRequest, status)
	assert.Equal(t, "unsupported_grant_type", out["error"])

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
	assert.Error(t, checkRedirectURI("web+evil://claude.ai/cb"), "a web page's scheme")
	assert.Error(t, checkRedirectURI("JavaScript:alert(1)"))

	target, kind := appTarget("cursor://anysphere.cursor-mcp/oauth/callback")
	assert.Equal(t, "cursor://anysphere.cursor-mcp", target)
	assert.Equal(t, "app", kind)
	target, kind = appTarget("http://127.0.0.1:5555/cb")
	assert.Equal(t, "127.0.0.1:5555", target)
	assert.Equal(t, "local", kind)
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "203.0.113.9:4000"
	r.Header.Set("X-Forwarded-For", "1.1.1.1")
	assert.Equal(t, "203.0.113.9", clientIP(r), "straight from the internet: the header is the client's")
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("X-Forwarded-For", "9.9.9.9, 198.51.100.7")
	assert.Equal(t, "198.51.100.7", clientIP(r), "behind the proxy: the entry it added")
}

func TestOAuthRegisterLimit(t *testing.T) {
	f := newMapsFixture(t, "oauth-limit")
	codes := map[int]int{}
	for i := 0; i < rateRegister.Max+5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/oauth/register",
			strings.NewReader(`{"redirect_uris":["https://app.example/cb"]}`))
		req.RemoteAddr = "127.0.0.1:1"
		req.Header.Set("X-Forwarded-For", fmt.Sprintf("10.0.%d.%d, 198.51.100.7", i/256, i%256)) // made-up first entries
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, req)
		codes[rec.Code]++
	}
	assert.Equal(t, rateRegister.Max, codes[http.StatusCreated])
	assert.Equal(t, 5, codes[http.StatusTooManyRequests])
}

func TestOAuthSweep(t *testing.T) {
	f := newMapsFixture(t, "oauth-sweep")
	now := time.Now()
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		require.NoError(t, putJSONTx(tx, KeyOAuthClients, "old", OAuthClient{ID: "old", Created: now.Add(-8 * 24 * time.Hour)}))
		require.NoError(t, putJSONTx(tx, KeyOAuthClients, "new", OAuthClient{ID: "new", Created: now}))
		require.NoError(t, putJSONTx(tx, KeyOAuthClients, "used", OAuthClient{ID: "used", Created: now.Add(-60 * 24 * time.Hour)}))
		require.NoError(t, putGrantTx(tx, OAuthGrant{ID: "g", ClientID: "used", UserID: "u", Created: now, LastUsed: now}))
		require.NoError(t, putJSONTx(tx, KeyOAuthCodes, "c", oauthCode{Expires: now.Add(-time.Minute)}))
		sweepTokensTx(tx, now)
		var c OAuthClient
		var code oauthCode
		assert.False(t, getJSONTx(tx, KeyOAuthClients, "old", &c), "unused for a week")
		assert.True(t, getJSONTx(tx, KeyOAuthClients, "new", &c))
		assert.True(t, getJSONTx(tx, KeyOAuthClients, "used", &c), "someone connected it")
		assert.False(t, getJSONTx(tx, KeyOAuthCodes, "c", &code), "expired code")
		return nil
	}))
}
