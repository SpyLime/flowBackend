package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestAPITokens(t *testing.T) {
	f := newMapsFixture(t, "tokens")
	var list TokenList
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/tokens", "google_alice", nil, &list))
	assert.False(t, list.Allowed)
	assert.Empty(t, list.Tokens)
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, "/api/v1/me/tokens", "google_alice", map[string]any{"name": "x", "scope": "build"}, nil))

	// only site admins turn AI access on
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPut, "/api/v1/admin/ai-access/alice-smith", "google_bob", nil, nil))
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPut, "/api/v1/admin/ai-access/alice-smith", "google_admin", nil, nil))
	var allowed AIAccess
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/admin/ai-access", "google_admin", nil, &allowed))
	require.Len(t, allowed.People, 1)
	assert.Equal(t, "alice-smith", allowed.People[0].User.Handle)
	assert.False(t, allowed.Open)

	code, e := f.doErr(http.MethodPost, "/api/v1/me/tokens", "google_alice", map[string]any{"name": "x", "scope": "admin"})
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, e["error"], "scope")

	var made NewToken
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/me/tokens", "google_alice", map[string]any{"name": "Claude", "scope": "build"}, &made))
	assert.True(t, strings.HasPrefix(made.Secret, tokenPrefix))
	assert.Equal(t, 90*24.0, made.Token.Expires.Sub(made.Token.Created).Hours())
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/tokens", "google_alice", nil, &list))
	assert.True(t, list.Allowed)
	require.Len(t, list.Tokens, 1)
	assert.Equal(t, "Claude", list.Tokens[0].Name)

	// only the hash is stored
	require.NoError(t, f.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(KeyAPITokens)).ForEach(func(k, v []byte) error {
			assert.NotContains(t, string(k)+string(v), made.Secret)
			return nil
		})
	}))

	assert.Equal(t, http.StatusNotFound, f.do(http.MethodDelete, "/api/v1/me/tokens/"+made.Token.ID, "google_bob", nil, nil), "not bob's")
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/me/tokens/"+made.Token.ID, "google_alice", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/tokens", "google_alice", nil, &list))
	assert.Empty(t, list.Tokens)
}

// bearerTransport adds a token to every request.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

type mcpSession struct {
	t *testing.T
	s *mcp.ClientSession
}

func connectMCP(t *testing.T, url, secret string) (*mcpSession, error) {
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url + "/mcp",
		HTTPClient: &http.Client{Transport: bearerTransport{secret}}}, nil)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { s.Close() })
	return &mcpSession{t, s}, nil
}

// call runs a tool: its structured result, or its error text.
func (m *mcpSession) call(name string, args map[string]any) (map[string]any, string) {
	res, err := m.s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(m.t, err)
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if res.IsError {
		return nil, text
	}
	var out map[string]any
	require.NoError(m.t, json.Unmarshal([]byte(text), &out), text)
	return out, ""
}

func (m *mcpSession) ok(name string, args map[string]any) map[string]any {
	out, e := m.call(name, args)
	require.Empty(m.t, e, name)
	return out
}

func makeToken(t *testing.T, f *mapsFixture, userId, scope string) string {
	var made NewToken
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/me/tokens", userId, map[string]any{"name": "t", "scope": scope}, &made))
	return made.Secret
}

func TestMCP(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "mcp")
	srv := httptest.NewServer(f.srv)
	t.Cleanup(srv.Close)
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPut, "/api/v1/admin/ai-access/alice-smith", "google_admin", nil, nil))

	_, err := connectMCP(t, srv.URL, "")
	assert.Error(t, err, "no token")
	_, err = connectMCP(t, srv.URL, "flw_nonsense")
	assert.Error(t, err, "unknown token")

	// a read token reads but can't build
	reader, err := connectMCP(t, srv.URL, makeToken(t, f, "google_alice", ScopeRead))
	require.NoError(t, err)
	reader.ok("list_maps", nil)
	_, e := reader.call("create_map", map[string]any{"title": "X", "nodes": []any{map[string]any{"key": "a", "title": "A"}}})
	assert.Contains(t, e, "can only read")

	alice, err := connectMCP(t, srv.URL, makeToken(t, f, "google_alice", ScopeBuild))
	require.NoError(t, err)
	made := alice.ok("create_map", map[string]any{"title": "Guard by AI", "tags": []string{"bjj"}, "nodes": []any{
		map[string]any{"key": "g", "title": "Closed guard", "videos": []string{"https://youtu.be/abcdefghijk", "https://youtu.be/missing0001"}},
		map[string]any{"key": "a", "title": "Armbar", "parents": []string{"g"}},
		map[string]any{"key": "t", "title": "Triangle", "parents": []string{"g"}},
	}})
	mapId := made["map_id"].(string)
	ids := made["node_ids"].(map[string]any)
	assert.EqualValues(t, 3, made["nodes_added"])
	assert.EqualValues(t, 1, made["videos"])
	assert.Len(t, made["videos_left_out"], 1)
	assert.True(t, strings.HasSuffix(made["url"].(string), "/alice-smith/guard-by-ai"), made["url"])

	m := alice.ok("get_map", map[string]any{"map_id": mapId})
	assert.Equal(t, "private", m["visibility"])
	assert.Len(t, m["nodes"], 4)

	// add under the armbar, then edit
	more := alice.ok("add_nodes", map[string]any{"map_id": mapId, "under_node_id": ids["a"], "nodes": []any{
		map[string]any{"key": "f", "title": "Finish", "description": "Hips up"}}})
	finish := more["node_ids"].(map[string]any)["f"].(string)
	alice.ok("update_node", map[string]any{"map_id": mapId, "node_id": finish, "title": "Finish the armbar"})
	_, e = alice.call("add_video", map[string]any{"map_id": mapId, "node_id": finish, "link": "https://youtu.be/missing0002"})
	assert.Contains(t, e, "no video")
	alice.ok("add_video", map[string]any{"map_id": mapId, "node_id": finish, "link": "https://www.youtube.com/watch?v=bbbbbbbbbbb&t=30"})
	node := alice.ok("get_node", map[string]any{"map_id": mapId, "node_id": finish})
	assert.Equal(t, "Finish the armbar", node["title"])
	assert.Equal(t, "Hips up", node["description"])
	assert.Len(t, node["videos"], 1)
	alice.ok("remove_video", map[string]any{"map_id": mapId, "node_id": finish, "link": "https://youtu.be/bbbbbbbbbbb?t=30"})

	alice.ok("link_nodes", map[string]any{"map_id": mapId, "from_node_id": ids["t"], "to_node_id": finish})
	_, edges := mapGraph(t, f.db, mapId)
	assert.Contains(t, edges, [2]string{"Triangle", "Finish the armbar"})
	alice.ok("unlink_nodes", map[string]any{"map_id": mapId, "from_node_id": finish, "to_node_id": ids["t"]})
	_, edges = mapGraph(t, f.db, mapId)
	assert.NotContains(t, edges, [2]string{"Triangle", "Finish the armbar"})

	alice.ok("delete_node", map[string]any{"map_id": mapId, "node_id": ids["t"]})
	_, e = alice.call("delete_node", map[string]any{"map_id": mapId, "node_id": m["first_node_id"]})
	assert.Contains(t, e, "first node")

	alice.ok("update_map", map[string]any{"map_id": mapId, "description": "Made by an AI"})
	_, e = alice.call("make_map_public", map[string]any{"map_id": mapId, "confirm": false})
	assert.Contains(t, e, "ask the person")
	alice.ok("make_map_public", map[string]any{"map_id": mapId, "confirm": true})
	m = alice.ok("get_map", map[string]any{"map_id": mapId})
	assert.Equal(t, "public", m["visibility"])
	assert.Equal(t, "Made by an AI", m["description"])

	// someone else's map: read if public, never change
	var bobs MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob's", Visibility: VisibilityPublic}, &bobs))
	alice.ok("get_map", map[string]any{"map_id": bobs.ID})
	_, e = alice.call("add_nodes", map[string]any{"map_id": bobs.ID, "nodes": []any{map[string]any{"key": "x", "title": "X"}}})
	assert.Contains(t, e, "can't change that map")
	var secret MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Secret", Visibility: VisibilityPrivate}, &secret))
	_, e = alice.call("get_map", map[string]any{"map_id": secret.ID})
	assert.Contains(t, e, "no map with that id")

	// a site admin's AI app has no admin power
	admin, err := connectMCP(t, srv.URL, makeToken(t, f, "google_admin", ScopeBuild))
	require.NoError(t, err)
	_, e = admin.call("get_map", map[string]any{"map_id": secret.ID})
	assert.Contains(t, e, "no map with that id")
	_, e = admin.call("update_map", map[string]any{"map_id": bobs.ID, "title": "Mine now"})
	assert.Contains(t, e, "can't change that map")

	// batches are capped
	big := []any{}
	for i := 0; i <= maxMCPBatch; i++ {
		big = append(big, map[string]any{"key": "k" + itoa(i), "title": "N" + itoa(i)})
	}
	_, e = alice.call("add_nodes", map[string]any{"map_id": mapId, "nodes": big})
	assert.Contains(t, e, "at most 50")

	// losing AI access stops the token
	require.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/admin/ai-access/alice-smith", "google_admin", nil, nil))
	_, err = connectMCP(t, srv.URL, makeTokenRaw(t, f))
	assert.Error(t, err)
}

// makeTokenRaw is a token for alice made while she still had access, used after it's gone.
func makeTokenRaw(t *testing.T, f *mapsFixture) string {
	var secret string
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		b, _ := tx.CreateBucketIfNotExists([]byte(KeyAIAccess))
		b.Put([]byte("google_alice"), []byte("x"))
		_, s, err := createTokenTx(tx, f.clock.Now(), "google_alice", "late", ScopeBuild, 0)
		secret = s
		if err != nil {
			return err
		}
		return b.Delete([]byte("google_alice"))
	}))
	return secret
}

func TestAIPhase4(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "ai-phase4")
	srv := httptest.NewServer(f.srv)
	t.Cleanup(srv.Close)

	// open to everyone: bob needs no place on the list
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPut, "/api/v1/admin/ai-open", "google_bob", nil, nil))
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPut, "/api/v1/admin/ai-open", "google_admin", nil, nil))
	var list TokenList
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/tokens", "google_bob", nil, &list))
	assert.True(t, list.Allowed)

	// alice has a public map; bob's AI proposes a change to it
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Alice guard", Visibility: VisibilityPublic}, &m))
	bob, err := connectMCP(t, srv.URL, makeToken(t, f, "google_bob", ScopeBuild))
	require.NoError(t, err)
	_, e := bob.call("open_pull_request", map[string]any{"fork_map_id": m.ID, "title": "x"})
	assert.Contains(t, e, "can't change that map")
	fork := bob.ok("fork_map", map[string]any{"map_id": m.ID})
	forkId := fork["fork_map_id"].(string)
	fm := bob.ok("get_map", map[string]any{"map_id": forkId})
	assert.Equal(t, "private", fm["visibility"])
	_, e = bob.call("open_pull_request", map[string]any{"fork_map_id": forkId, "title": "Nothing yet"})
	assert.Contains(t, e, "no changes")
	bob.ok("add_nodes", map[string]any{"map_id": forkId, "nodes": []any{map[string]any{"key": "s", "title": "Scissor sweep"}}})
	pr := bob.ok("open_pull_request", map[string]any{"fork_map_id": forkId, "title": "Add a sweep", "description": "From my AI"})
	assert.EqualValues(t, 1, pr["number"])
	assert.True(t, strings.HasSuffix(pr["url"].(string), "/alice-smith/alice-guard/pulls/1"), pr["url"])
	var got PullRequest
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/pulls/1", "google_alice", nil, &got), "alice can review it")
	assert.Equal(t, "Add a sweep", got.Title)

	// AI-built maps are marked while private, and counted
	made := bob.ok("create_map", map[string]any{"title": "Bob AI", "nodes": []any{map[string]any{"key": "a", "title": "A"}, map[string]any{"key": "b", "title": "B", "parents": []string{"a"}}}})
	var d MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+made["map_id"].(string), "google_bob", nil, &d))
	assert.True(t, d.AIBuilt)
	bob.ok("make_map_public", map[string]any{"map_id": made["map_id"], "confirm": true})
	var after MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+made["map_id"].(string), "google_bob", nil, &after))
	assert.Equal(t, VisibilityPublic, after.Visibility)
	assert.False(t, after.AIBuilt, "no badge once public")

	var metrics SiteMetrics
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/admin/metrics", "google_admin", nil, &metrics))
	assert.True(t, metrics.AI.Open)
	assert.Equal(t, 1, metrics.AI.Maps)
	assert.Equal(t, 3, metrics.AI.Nodes, "two in the new map, one in the fork")
	assert.Equal(t, 1, metrics.AI.Tokens)
}

// adminTransport sends the site-admin power header with every request.
type adminTransport struct{ secret string }

func (a adminTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+a.secret)
	r.Header.Set(AdminPowerHeader, "use")
	return http.DefaultTransport.RoundTrip(r)
}

func TestMCPNoAdminPower(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "mcp-admin")
	srv := httptest.NewServer(f.srv)
	t.Cleanup(srv.Close)
	require.Equal(t, http.StatusNoContent, f.do(http.MethodPut, "/api/v1/admin/ai-open", "google_admin", nil, nil))

	// bob's private map has a node the admin's AI might guess the name of
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Bob secret", Visibility: VisibilityPrivate}, &m))
	bob, err := connectMCP(t, srv.URL, makeToken(t, f, "google_bob", ScopeBuild))
	require.NoError(t, err)
	bob.ok("add_nodes", map[string]any{"map_id": m.ID, "nodes": []any{map[string]any{"key": "s", "title": "Secret Sweep", "description": "private"},
		map[string]any{"key": "h", "title": "Hidden Pass", "parents": []string{"s"}}}})

	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: adminTransport{makeToken(t, f, "google_admin", ScopeBuild)}}}, nil)
	require.NoError(t, err)
	admin := &mcpSession{t: t, s: cs}

	made := admin.ok("create_map", map[string]any{"title": "Admin AI", "reuse_existing": true,
		"nodes": []any{map[string]any{"key": "s", "title": "Secret Sweep"}}})
	assert.EqualValues(t, 0, made["existing_nodes_used"], "bob's private node isn't reused")
	other := admin.ok("create_map", map[string]any{"title": "Admin AI 2", "nodes": []any{map[string]any{"key": "a", "title": "Start"}}})
	more := admin.ok("add_nodes", map[string]any{"map_id": other["map_id"], "reuse_existing": true,
		"nodes": []any{map[string]any{"key": "h", "title": "Hidden Pass"}}})
	assert.EqualValues(t, 0, more["existing_nodes_used"], "not even with the admin-power header")
	_, e := admin.call("add_nodes", map[string]any{"map_id": m.ID, "nodes": []any{map[string]any{"key": "x", "title": "X"}}})
	assert.Contains(t, e, "no map with that id", "the header gives an AI no admin power over bob's map")
	_, e = admin.call("get_map", map[string]any{"map_id": m.ID})
	assert.Contains(t, e, "no map with that id")

	// one JSON-RPC message a request: a batch can't slip many calls past the rate limit
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(` [{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`))
	req.Header.Set("Authorization", "Bearer "+makeToken(t, f, "google_admin", ScopeRead))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	res.Body.Close()
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
}
