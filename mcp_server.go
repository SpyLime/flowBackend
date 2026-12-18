package main

// The MCP endpoint, /mcp: AI apps (Claude, ChatGPT, Cursor, ...) connect here
// with a personal access token and read and build maps as that person.
//
// Every tool runs the same code the site does, as the token's owner with the
// role they really have on each map: never site-admin power. Tools can build
// and edit maps you can edit, but never delete a map, change who is on it, or
// transfer it; making a map public needs the person to have asked for it.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	"github.com/gorilla/mux"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	bolt "go.etcd.io/bbolt"
)

const (
	maxMCPBatch      = 50  // nodes in one create_map or add_nodes call
	maxAIMapNodes    = 500 // an AI can't grow a map past this
	maxMCPBody       = 256 << 10
	mcpDescPreview   = 300
	mcpServerVersion = "1"
)

var rateMCP = rateRule{Name: "mcp", Max: 120, Window: time.Minute, What: "AI app requests"}

// siteURL is the site's address, for links in tool results; set by newServer.
var siteURL = ""

const mcpInstructions = `Flow Learning is a site of learning maps: each map is a graph of techniques or ideas
(nodes) joined by links from one to the next, and each node can have a description and YouTube videos.

- Start with list_maps or get_map to see what's there. Node ids look like timestamps; use them as given.
- Build a new map with create_map, or add to one with add_nodes, up to 50 nodes a call. Nodes refer to
  their parents by the "key" you give them in the same call; nodes without parents go under the map's
  first node (create_map) or under under_node_id (add_nodes). Each call returns the id of every key.
- reuse_existing: a node named exactly like one already on the site uses that shared node instead of a
  new copy. Ask the person which they want if it matters.
- Videos: only real YouTube links you are sure of. Never invent or guess one; every link is checked and
  missing videos are left out.
- New maps are private. Only use make_map_public when the person has clearly asked for it.
- To change a map you can't edit, propose it: fork_map makes your own copy (same node ids), change the
  copy with the usual tools, then open_pull_request asks the map's maintainers to merge your changes.`

// mcpTools holds what the tools need.
type mcpTools struct {
	h     mapHandlers
	nodes openapi.NodeAPIServicer
	maps  openapi.MapAPIServicer
}

// newMCPHandler is /mcp: bearer-token auth, a rate limit, then the MCP server.
func newMCPHandler(h mapHandlers) http.Handler {
	t := &mcpTools{h: h, nodes: NewNodeAPIServiceImpl(h.db, h.clock), maps: NewMapAPIServiceImpl(h.db, h.clock)}
	server := mcp.NewServer(&mcp.Implementation{Name: "flow-learning", Title: "Flow Learning", Version: mcpServerVersion},
		&mcp.ServerOptions{Instructions: mcpInstructions})
	t.register(server)
	streams := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

	verify := func(_ context.Context, secret string, _ *http.Request) (*auth.TokenInfo, error) {
		now := h.clock.Now()
		if strings.HasPrefix(secret, accessPrefix) { // from an app connected with OAuth
			var g OAuthGrant
			err := h.db.View(func(tx *bolt.Tx) error {
				var err error
				g, err = oauthAccessTx(tx, now, secret)
				return err
			})
			if err != nil {
				return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
			}
			noteGrantUsed(h.db, now, g)
			scopes := []string{ScopeRead}
			if g.Scope == ScopeBuild {
				scopes = append(scopes, ScopeBuild)
			}
			return &auth.TokenInfo{UserID: g.UserID, Scopes: scopes}, nil
		}
		var tok APIToken
		err := h.db.View(func(tx *bolt.Tx) error {
			var err error
			tok, err = tokenUserTx(tx, now, secret)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
		}
		noteTokenUsed(h.db, now, secret, tok)
		scopes := []string{ScopeRead}
		if tok.Scope == ScopeBuild {
			scopes = append(scopes, ScopeBuild)
		}
		// expiry is checked above, by the site's clock
		return &auth.TokenInfo{UserID: tok.UserID, Scopes: scopes}, nil
	}
	limited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := auth.TokenInfoFromContext(r.Context())
		r = r.WithContext(context.WithValue(r.Context(), userInfoKey, token.User{ID: info.UserID}))
		if !h.allowEveryone(w, r, rateMCP) {
			return
		}
		streams.ServeHTTP(w, r)
	})
	// a 401 tells apps where to find how to sign in (RFC 9728)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// AI apps never use site-admin power, whatever they send
		r.Header.Del(AdminPowerHeader)
		r = r.WithContext(aiContext(r.Context()))
		if r.Method == http.MethodPost {
			// one message a request, so the rate limit counts every tool call
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMCPBody))
			if err != nil {
				http.Error(w, "the request is too big", http.StatusRequestEntityTooLarge)
				return
			}
			if trimmed := bytes.TrimLeft(body, " \t\r\n"); len(trimmed) > 0 && trimmed[0] == '[' {
				http.Error(w, "send one JSON-RPC message a request, not a batch", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true,
			ResourceMetadataURL: site() + "/.well-known/oauth-protected-resource/mcp"})(limited).ServeHTTP(w, r)
	})
}

// ---------- plumbing ----------

// caller is who a tool call is from; build: whether it may change things.
func (t *mcpTools) caller(req *mcp.CallToolRequest, build bool) (openapi.User, error) {
	if req.Extra == nil || req.Extra.TokenInfo == nil || req.Extra.TokenInfo.UserID == "" {
		return openapi.User{}, errors.New("not signed in")
	}
	info := req.Extra.TokenInfo
	if build {
		ok := false
		for _, s := range info.Scopes {
			ok = ok || s == ScopeBuild
		}
		if !ok {
			return openapi.User{}, errors.New("this token can only read: make a token with the build scope to change maps")
		}
	}
	return getUser(t.h.db, info.UserID)
}

// userCtx is a context the site's own handlers read the caller from.
func userCtx(ctx context.Context, u openapi.User) context.Context {
	return context.WithValue(aiContext(ctx), userInfoKey, token.User{ID: u.Id, Name: u.Username})
}

type aiRequestKeyT struct{}
type aiNodeCapKeyT struct{}

// aiContext marks a request as coming from an AI app: no site-admin power,
// and no site admin's pass on rate limits.
func aiContext(ctx context.Context) context.Context {
	return context.WithValue(context.WithValue(ctx, adminPowerKey, false), aiRequestKeyT{}, true)
}

func isAIRequest(ctx context.Context) bool {
	v, _ := ctx.Value(aiRequestKeyT{}).(bool)
	return v
}

// aiNodeCap is the most nodes an import may take a map to (0: no cap).
func aiNodeCap(ctx context.Context) int {
	v, _ := ctx.Value(aiNodeCapKeyT{}).(int)
	return v
}

// access checks the caller's own role on a map (site admins get no more than that).
func (t *mcpTools) access(u openapi.User, mapId string, minRole int) (meta MapMeta, role int, err error) {
	err = t.h.db.View(func(tx *bolt.Tx) error {
		defer lowerTx(tx)() // the caller's own role, never site-admin power
		if isSiteAdminTx(tx, u.Id) {
			defer lowerTx(tx)()
		}
		meta, role, err = checkMapAccessTx(tx, mapId, u.Id, minRole)
		return err
	})
	if err != nil {
		var ae *mapAccessError
		switch {
		case errors.Is(err, errMapNotFound) || statusFor(err) == http.StatusNotFound:
			err = errors.New("no map with that id that you can see")
		case errors.As(err, &ae) && ae.Status == http.StatusForbidden && minRole >= RoleEditor:
			err = errors.New("you can't change that map: you need to be its " + mcpRole(minRole) + " or above")
		}
	}
	return
}

func mcpRole(r int) string {
	if n := roleName(r); n != "" {
		return n
	}
	return "viewer"
}

// call runs one of the site's HTTP handlers in-process as u.
func (t *mcpTools) call(ctx context.Context, u openapi.User, hf http.HandlerFunc, method, path string, vars map[string]string, body interface{}) (int, []byte) {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	r := httptest.NewRequest(method, path, &buf).WithContext(userCtx(ctx, u))
	r.Header.Set("Content-Type", "application/json")
	if vars != nil {
		r = mux.SetURLVars(r, vars)
	}
	w := httptest.NewRecorder()
	hf(w, r)
	return w.Code, w.Body.Bytes()
}

// failure is the error message in a handler's reply.
func failure(code int, raw []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		return errors.New(e.Error)
	}
	if s := strings.TrimSpace(string(raw)); s != "" && len(s) < 300 {
		return errors.New(s)
	}
	return fmt.Errorf("the site answered %d %s", code, http.StatusText(code))
}

// implErr turns a generated handler's answer into an error, or nil.
func implErr(resp openapi.ImplResponse, err error) error {
	if resp.Code >= 200 && resp.Code < 300 && err == nil {
		return nil
	}
	if b, ok := resp.Body.(map[string]string); ok && b["error"] != "" {
		return errors.New(b["error"])
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("the site answered %d %s", resp.Code, http.StatusText(resp.Code))
}

func mapURL(s MapSummary) string {
	return strings.TrimRight(siteURL, "/") + "/" + s.Owner.Handle + "/" + s.Slug
}

func parseNodeId(id string) (time.Time, error) {
	var t time.Time
	if err := t.UnmarshalText([]byte(id)); err != nil {
		return t, fmt.Errorf("%q isn't a node id: use the ids get_map gives", id)
	}
	return t, nil
}

func clipText(s string, n int) (string, bool) {
	r := []rune(s)
	if len(r) <= n {
		return s, false
	}
	return string(r[:n]) + "…", true
}

// ---------- tool inputs and outputs ----------

type mcpNoInput struct{}

type mcpMapInput struct {
	MapID string `json:"map_id" jsonschema:"the map's id, from list_maps"`
}

type mcpNodeInput struct {
	MapID  string `json:"map_id" jsonschema:"the map's id"`
	NodeID string `json:"node_id" jsonschema:"the node's id, from get_map"`
}

type mcpSearchInput struct {
	MapID string `json:"map_id" jsonschema:"the map you would add the node to"`
	Query string `json:"query" jsonschema:"words from the node's name"`
}

type mcpImportNode struct {
	Key         string   `json:"key" jsonschema:"a short id you choose, unique in this call, for parents to refer to"`
	Title       string   `json:"title" jsonschema:"the node's name, at most 200 characters"`
	Description string   `json:"description,omitempty" jsonschema:"what to know or do; plain text, up to 5000 characters"`
	Videos      []string `json:"videos,omitempty" jsonschema:"real YouTube links only (never invented), at most 10"`
	Parents     []string `json:"parents,omitempty" jsonschema:"keys of nodes in this call that lead to this one; none: it goes under the start"`
}

type mcpCreateMapInput struct {
	Title         string          `json:"title" jsonschema:"the map's name"`
	Description   string          `json:"description,omitempty" jsonschema:"what the map is about"`
	Tags          []string        `json:"tags,omitempty" jsonschema:"a few lowercase tags"`
	Nodes         []mcpImportNode `json:"nodes" jsonschema:"at most 50 nodes; add more with add_nodes"`
	ReuseExisting bool            `json:"reuse_existing,omitempty" jsonschema:"use nodes already on the site with the same name, shared, instead of new ones"`
}

type mcpAddNodesInput struct {
	MapID         string          `json:"map_id" jsonschema:"the map to add to"`
	UnderNodeID   string          `json:"under_node_id,omitempty" jsonschema:"the existing node the new ones hang under; empty: the map's first node"`
	Nodes         []mcpImportNode `json:"nodes" jsonschema:"at most 50 nodes"`
	ReuseExisting bool            `json:"reuse_existing,omitempty" jsonschema:"use nodes already on the site (or on this map) with the same name instead of new ones"`
}

type mcpUpdateNodeInput struct {
	MapID       string `json:"map_id" jsonschema:"the map's id"`
	NodeID      string `json:"node_id" jsonschema:"the node's id"`
	Title       string `json:"title,omitempty" jsonschema:"a new name; empty keeps it"`
	Description string `json:"description,omitempty" jsonschema:"a new description, replacing the old one; empty keeps it"`
}

type mcpVideoInput struct {
	MapID  string `json:"map_id" jsonschema:"the map's id"`
	NodeID string `json:"node_id" jsonschema:"the node's id"`
	Link   string `json:"link" jsonschema:"a YouTube link"`
}

type mcpLinkInput struct {
	MapID      string `json:"map_id" jsonschema:"the map's id"`
	FromNodeID string `json:"from_node_id" jsonschema:"the node the link starts at"`
	ToNodeID   string `json:"to_node_id" jsonschema:"the node it leads to"`
}

type mcpUpdateMapInput struct {
	MapID       string    `json:"map_id" jsonschema:"the map's id"`
	Title       string    `json:"title,omitempty" jsonschema:"a new name; empty keeps it"`
	Description *string   `json:"description,omitempty" jsonschema:"a new description"`
	Tags        *[]string `json:"tags,omitempty" jsonschema:"the new tags, replacing the old ones"`
}

type mcpForkInput struct {
	MapID string `json:"map_id" jsonschema:"the map to copy"`
	Title string `json:"title,omitempty" jsonschema:"a name for your copy; empty keeps the original's"`
}

type mcpPullInput struct {
	ForkMapID   string `json:"fork_map_id" jsonschema:"your fork, from fork_map"`
	Title       string `json:"title" jsonschema:"what the change is, in a few words"`
	Description string `json:"description,omitempty" jsonschema:"why, for the maintainers who review it"`
}

type mcpPublishInput struct {
	MapID   string `json:"map_id" jsonschema:"the map's id"`
	Confirm bool   `json:"confirm" jsonschema:"true only when the person explicitly asked to make this map public"`
}

type mcpMapItem struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	URL        string   `json:"url"`
	Visibility string   `json:"visibility"`
	Role       string   `json:"your_role"`
	Nodes      int      `json:"nodes"`
	Tags       []string `json:"tags,omitempty"`
}

type mcpNodeItem struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Clipped     bool     `json:"description_clipped,omitempty"`
	Videos      []string `json:"videos,omitempty"`
	Parents     []string `json:"parents,omitempty"`
	Shared      string   `json:"shared_from,omitempty"` // in sync with this map's node
}

type mcpMap struct {
	mcpMapItem
	Description string        `json:"description,omitempty"`
	First       string        `json:"first_node_id"`
	Nodes       []mcpNodeItem `json:"nodes"`
}

type mcpImportOut struct {
	MapID   string            `json:"map_id"`
	URL     string            `json:"url"`
	Added   int               `json:"nodes_added"`
	Shared  int               `json:"existing_nodes_used"`
	Links   int               `json:"links"`
	Videos  int               `json:"videos"`
	Dropped []ImportVideo     `json:"videos_left_out,omitempty"`
	IDs     map[string]string `json:"node_ids"` // your key → node id
}

type mcpDone struct {
	OK      bool   `json:"ok"`
	Message string `json:"message"`
}

// ---------- tools ----------

func (t *mcpTools) register(s *mcp.Server) {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	notDestructive := false
	adds := &mcp.ToolAnnotations{DestructiveHint: &notDestructive}

	mcp.AddTool(s, &mcp.Tool{Name: "list_maps", Description: "The maps you own or are a member of, most recently changed first.", Annotations: readOnly}, t.listMaps)
	mcp.AddTool(s, &mcp.Tool{Name: "get_map", Description: "A map's nodes, with their ids, parents, videos and (shortened) descriptions.", Annotations: readOnly}, t.getMap)
	mcp.AddTool(s, &mcp.Tool{Name: "get_node", Description: "One node in full: its whole description and its videos.", Annotations: readOnly}, t.getNode)
	mcp.AddTool(s, &mcp.Tool{Name: "search_nodes", Description: "Nodes anywhere on the site (that you can see) named like the query, to reuse instead of making another copy.", Annotations: readOnly}, t.searchNodes)

	mcp.AddTool(s, &mcp.Tool{Name: "create_map", Description: "Make a new private map from nodes (at most 50; add more with add_nodes). Limit: 10 new AI-built maps a day.", Annotations: adds}, t.createMap)
	mcp.AddTool(s, &mcp.Tool{Name: "add_nodes", Description: "Add nodes (at most 50) to a map you can edit, under one of its nodes.", Annotations: adds}, t.addNodes)
	mcp.AddTool(s, &mcp.Tool{Name: "update_node", Description: "Rename a node or replace its description.", Annotations: adds}, t.updateNode)
	mcp.AddTool(s, &mcp.Tool{Name: "add_video", Description: "Add a YouTube video to a node. The link is checked; one that doesn't exist is refused.", Annotations: adds}, t.addVideo)
	mcp.AddTool(s, &mcp.Tool{Name: "remove_video", Description: "Take a video off a node."}, t.removeVideo)
	mcp.AddTool(s, &mcp.Tool{Name: "link_nodes", Description: "Connect two nodes on a map: from one to the next.", Annotations: adds}, t.linkNodes)
	mcp.AddTool(s, &mcp.Tool{Name: "unlink_nodes", Description: "Remove the connection between two nodes."}, t.unlinkNodes)
	mcp.AddTool(s, &mcp.Tool{Name: "delete_node", Description: "Delete a node from a map (needs maintainer or owner). Its history stays."}, t.deleteNode)
	mcp.AddTool(s, &mcp.Tool{Name: "update_map", Description: "Change a map's title, description or tags (owner only).", Annotations: adds}, t.updateMap)
	mcp.AddTool(s, &mcp.Tool{Name: "fork_map", Description: "Make your own private copy of a map you can see but can't edit, to change and then propose with open_pull_request. Node ids stay the same.", Annotations: adds}, t.forkMap)
	mcp.AddTool(s, &mcp.Tool{Name: "open_pull_request", Description: "Ask the maintainers of the map your fork came from to merge your fork's changes. They review it on the site.", Annotations: adds}, t.openPullRequest)
	mcp.AddTool(s, &mcp.Tool{Name: "make_map_public", Description: "Make a private map public so anyone can see it. Only when the person explicitly asked for it; pass confirm: true."}, t.makePublic)
}

func (t *mcpTools) listMaps(ctx context.Context, req *mcp.CallToolRequest, _ mcpNoInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, false)
	if err != nil {
		return nil, nil, err
	}
	maps, err := listMaps(t.h.db, u.Id, MapQuery{Member: true, Sort: "updated", Limit: 200})
	if err != nil {
		return nil, nil, err
	}
	out := []mcpMapItem{}
	for _, m := range maps {
		role := m.RealRole
		out = append(out, mcpMapItem{ID: m.ID, Title: m.Title, URL: mapURL(m), Visibility: m.Visibility,
			Role: mcpRole(role), Nodes: m.NodeCount, Tags: m.Tags})
	}
	return nil, map[string]any{"maps": out}, nil
}

func (t *mcpTools) getMap(ctx context.Context, req *mcp.CallToolRequest, in mcpMapInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, false)
	if err != nil {
		return nil, nil, err
	}
	meta, role, err := t.access(u, in.MapID, RoleNone)
	if err != nil {
		return nil, nil, err
	}
	out := mcpMap{Nodes: []mcpNodeItem{}}
	err = t.h.db.View(func(tx *bolt.Tx) error {
		defer lowerTx(tx)() // the caller's own role, never site-admin power
		s := summaryTx(tx, meta, role)
		out.mcpMapItem = mcpMapItem{ID: meta.ID, Title: meta.Title, URL: mapURL(s), Visibility: meta.Visibility,
			Role: mcpRole(role), Tags: meta.Tags}
		out.Description = meta.Description
		out.First = firstNodeKeyTx(tx, meta.ID)
		topic, nodes, ok := readNodesBucketTx(tx, meta.ID)
		if !ok {
			return errMapNotFound
		}
		parents := map[string][]string{}
		if edges := topic.Bucket([]byte(KeyEdges)); edges != nil {
			edges.ForEach(func(_, v []byte) error {
				var e openapi.Edge
				if json.Unmarshal(v, &e) == nil {
					tgt := e.Target.Format(time.RFC3339Nano)
					parents[tgt] = append(parents[tgt], e.Source.Format(time.RFC3339Nano))
				}
				return nil
			})
		}
		entries := forkEntriesTx(tx, meta.ID)
		return nodes.ForEach(func(k, v []byte) error {
			var n openapi.NodeData
			if json.Unmarshal(v, &n) != nil {
				return nil
			}
			id := string(k)
			item := mcpNodeItem{ID: id, Title: n.Title, Parents: parents[id]}
			item.Description, item.Clipped = clipText(n.Description, mcpDescPreview)
			for _, l := range n.YoutubeLinks {
				item.Videos = append(item.Videos, watchURLOf(l.Link))
			}
			if e, ok := entries[id]; ok && e.Follow {
				if p := mapPointerTx(tx, e.Upstream, u.Id); p != nil && !p.Gone {
					item.Shared = p.Title
				}
			}
			out.Nodes = append(out.Nodes, item)
			return nil
		})
	})
	if err != nil {
		return nil, nil, err
	}
	out.mcpMapItem.Nodes = len(out.Nodes)
	return nil, out, nil
}

func (t *mcpTools) getNode(ctx context.Context, req *mcp.CallToolRequest, in mcpNodeInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, false)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err = t.access(u, in.MapID, RoleNone); err != nil {
		return nil, nil, err
	}
	n, err := getNode(t.h.db, in.NodeID, in.MapID)
	if err != nil {
		return nil, nil, errors.New("no node with that id on this map")
	}
	type video struct {
		Link  string `json:"link"`
		Votes int32  `json:"votes"`
	}
	vs := []video{}
	for _, l := range n.YoutubeLinks {
		vs = append(vs, video{watchURLOf(l.Link), l.Votes})
	}
	return nil, map[string]any{"id": in.NodeID, "title": n.Title, "description": n.Description, "videos": vs}, nil
}

func (t *mcpTools) searchNodes(ctx context.Context, req *mcp.CallToolRequest, in mcpSearchInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, false)
	if err != nil {
		return nil, nil, err
	}
	meta, _, err := t.access(u, in.MapID, RoleNone)
	if err != nil {
		return nil, nil, err
	}
	type hit struct {
		NodeID  string `json:"node_id"`
		Title   string `json:"title"`
		Snippet string `json:"description,omitempty"`
		From    string `json:"from_map"`
		UsedIn  int    `json:"used_in_maps"`
		Here    bool   `json:"already_on_this_map"`
	}
	out := []hit{}
	t.h.db.View(func(tx *bolt.Tx) error {
		defer lowerTx(tx)() // the caller's own role, never site-admin power
		if isSiteAdminTx(tx, u.Id) {
			defer lowerTx(tx)()
		}
		for _, m := range searchNodesTx(tx, meta, u.Id, in.Query, 20) {
			out = append(out, hit{m.NodeID, m.Title, m.Description, m.From.Owner.Handle + "/" + m.From.Slug, m.UsedIn, m.Here})
		}
		return nil
	})
	return nil, map[string]any{"nodes": out}, nil
}

func toDoc(title, description string, tags []string, nodes []mcpImportNode) *ImportDoc {
	doc := &ImportDoc{Title: title, Description: description, Tags: tags}
	for _, n := range nodes {
		doc.Nodes = append(doc.Nodes, ImportNode{Key: n.Key, Title: n.Title, Description: n.Description, Videos: n.Videos, Parents: n.Parents})
	}
	return doc
}

// importOut reads an import handler's reply.
func importOut(code int, raw []byte) (mcpImportOut, error) {
	if code >= 300 {
		var bad struct {
			Error   string         `json:"error"`
			Preview *ImportPreview `json:"preview"`
		}
		if json.Unmarshal(raw, &bad) == nil && bad.Preview != nil && len(bad.Preview.Errors) > 0 {
			var lines []string
			for _, p := range bad.Preview.Errors {
				if p.Where != "" {
					lines = append(lines, p.Where+": "+p.Message)
				} else {
					lines = append(lines, p.Message)
				}
			}
			return mcpImportOut{}, errors.New("nothing was saved; fix these and try again:\n- " + strings.Join(lines, "\n- "))
		}
		return mcpImportOut{}, failure(code, raw)
	}
	var res ImportResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return mcpImportOut{}, err
	}
	return mcpImportOut{MapID: res.Map.ID, URL: mapURL(res.Map.MapSummary), Added: res.Nodes, Shared: res.Shared,
		Links: res.Links, Videos: res.Videos, Dropped: res.Dropped, IDs: res.IDs}, nil
}

func (t *mcpTools) createMap(ctx context.Context, req *mcp.CallToolRequest, in mcpCreateMapInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, true)
	if err != nil {
		return nil, nil, err
	}
	if len(in.Nodes) > maxMCPBatch {
		return nil, nil, fmt.Errorf("at most %d nodes a call: make the map with the first %d, then use add_nodes", maxMCPBatch, maxMCPBatch)
	}
	code, raw := t.call(ctx, u, t.h.importNewMap, http.MethodPost, "/api/v1/import", nil,
		ImportRequest{Doc: toDoc(in.Title, in.Description, in.Tags, in.Nodes), Reuse: in.ReuseExisting})
	out, err := importOut(code, raw)
	if err != nil {
		return nil, nil, err
	}
	return nil, out, nil
}

func (t *mcpTools) addNodes(ctx context.Context, req *mcp.CallToolRequest, in mcpAddNodesInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, true)
	if err != nil {
		return nil, nil, err
	}
	if len(in.Nodes) > maxMCPBatch {
		return nil, nil, fmt.Errorf("at most %d nodes a call: send them in smaller batches", maxMCPBatch)
	}
	meta, _, err := t.access(u, in.MapID, RoleEditor)
	if err != nil {
		return nil, nil, err
	}
	count := 0
	t.h.db.View(func(tx *bolt.Tx) error {
		defer lowerTx(tx)() // the caller's own role, never site-admin power
		if _, nodes, ok := readNodesBucketTx(tx, meta.ID); ok {
			count = nodes.Stats().KeyN
		}
		return nil
	})
	if count+len(in.Nodes) > maxAIMapNodes {
		return nil, nil, fmt.Errorf("the map has %d nodes; an AI app can't take a map past %d", count, maxAIMapNodes)
	}
	ctx = context.WithValue(ctx, aiNodeCapKeyT{}, maxAIMapNodes) // checked again as the nodes are saved
	code, raw := t.call(ctx, u, t.h.importIntoMap, http.MethodPost, "/api/v1/maps/"+url.PathEscape(meta.ID)+"/import",
		map[string]string{"id": meta.ID}, ImportRequest{Doc: toDoc("", "", nil, in.Nodes), Under: in.UnderNodeID, Reuse: in.ReuseExisting})
	out, err := importOut(code, raw)
	if err != nil {
		return nil, nil, err
	}
	return nil, out, nil
}

// nodeRequest checks the caller may edit the map and that the node is on it.
func (t *mcpTools) nodeRequest(req *mcp.CallToolRequest, mapId, nodeId string, minRole int) (openapi.User, time.Time, error) {
	u, err := t.caller(req, true)
	if err != nil {
		return u, time.Time{}, err
	}
	if _, _, err = t.access(u, mapId, minRole); err != nil {
		return u, time.Time{}, err
	}
	id, err := parseNodeId(nodeId)
	if err != nil {
		return u, id, err
	}
	if _, err = getNode(t.h.db, nodeId, mapId); err != nil {
		return u, id, errors.New("no node with that id on this map")
	}
	return u, id, nil
}

func (t *mcpTools) updateNode(ctx context.Context, req *mcp.CallToolRequest, in mcpUpdateNodeInput) (*mcp.CallToolResult, any, error) {
	u, id, err := t.nodeRequest(req, in.MapID, in.NodeID, RoleEditor)
	if err != nil {
		return nil, nil, err
	}
	title, desc := strings.TrimSpace(in.Title), strings.TrimSpace(in.Description)
	switch {
	case title == "" && desc == "":
		return nil, nil, errors.New("give a new title or description")
	case len([]rune(title)) > maxImportTitle:
		return nil, nil, fmt.Errorf("the title is longer than %d characters", maxImportTitle)
	case len([]rune(desc)) > maxImportDescription:
		return nil, nil, fmt.Errorf("the description is longer than %d characters", maxImportDescription)
	}
	err = implErr(t.nodes.UpdateNodeTitle(userCtx(ctx, u), openapi.NodeData{Id: id, Topic: in.MapID, Title: title, Description: desc}))
	if err != nil {
		return nil, nil, err
	}
	return nil, mcpDone{true, "updated"}, nil
}

func (t *mcpTools) addVideo(ctx context.Context, req *mcp.CallToolRequest, in mcpVideoInput) (*mcp.CallToolResult, any, error) {
	u, id, err := t.nodeRequest(req, in.MapID, in.NodeID, RoleEditor)
	if err != nil {
		return nil, nil, err
	}
	stored, ok := storedYouTubeLink(strings.TrimSpace(in.Link))
	if !ok {
		return nil, nil, errors.New("that isn't a YouTube video link")
	}
	if n, err := getNode(t.h.db, in.NodeID, in.MapID); err == nil && nodeVideoLink(n, stored) != "" {
		return nil, nil, errors.New("that node already has this video")
	}
	r := checkVideos([]string{stored})[0]
	if r.Err == nil && !r.Found {
		return nil, nil, errors.New("YouTube has no video at that link: don't guess links")
	}
	err = implErr(t.nodes.UpdateNodeVideoEdit(userCtx(ctx, u), openapi.NodeData{Id: id, Topic: in.MapID,
		YoutubeLinks: []openapi.LinkData{{Link: stored, Votes: 1}}}))
	if err != nil {
		return nil, nil, err
	}
	msg := "added"
	if r.Title != "" {
		msg = fmt.Sprintf("added %q", r.Title)
	}
	return nil, mcpDone{true, msg}, nil
}

func (t *mcpTools) removeVideo(ctx context.Context, req *mcp.CallToolRequest, in mcpVideoInput) (*mcp.CallToolResult, any, error) {
	u, id, err := t.nodeRequest(req, in.MapID, in.NodeID, RoleEditor)
	if err != nil {
		return nil, nil, err
	}
	n, _ := getNode(t.h.db, in.NodeID, in.MapID)
	stored, _ := storedYouTubeLink(strings.TrimSpace(in.Link))
	have := nodeVideoLink(n, stored)
	for _, l := range n.YoutubeLinks {
		if have == "" && l.Link == in.Link { // a link stored as given, not one we'd store today
			have = l.Link
		}
	}
	if have == "" {
		return nil, nil, errors.New("that node has no such video")
	}
	err = implErr(t.nodes.UpdateNodeVideoEdit(userCtx(ctx, u), openapi.NodeData{Id: id, Topic: in.MapID,
		YoutubeLinks: []openapi.LinkData{{Link: have, Votes: -1}}}))
	if err != nil {
		return nil, nil, err
	}
	return nil, mcpDone{true, "removed"}, nil
}

// nodeVideoLink is the link, exactly as n stores it, of the video that link
// names, or "". Videos match by their id, ignoring any start time, since
// get_map and get_node report links without one.
func nodeVideoLink(n openapi.NodeData, link string) string {
	if link == "" {
		return ""
	}
	want := strings.SplitN(link, "?", 2)[0]
	for _, l := range n.YoutubeLinks {
		if l.Link == link || strings.SplitN(l.Link, "?", 2)[0] == want {
			return l.Link
		}
	}
	return ""
}

// edgeBetween is the id of the edge joining two nodes either way, or "".
func (t *mcpTools) edgeBetween(mapId, a, b string) string {
	found := ""
	t.h.db.View(func(tx *bolt.Tx) error {
		defer lowerTx(tx)() // the caller's own role, never site-admin power
		topic, _, ok := readNodesBucketTx(tx, mapId)
		if !ok || topic.Bucket([]byte(KeyEdges)) == nil {
			return nil
		}
		edges := topic.Bucket([]byte(KeyEdges))
		for _, id := range []string{a + "-" + b, b + "-" + a} {
			if edges.Get([]byte(id)) != nil {
				found = id
			}
		}
		return nil
	})
	return found
}

func (t *mcpTools) linkNodes(ctx context.Context, req *mcp.CallToolRequest, in mcpLinkInput) (*mcp.CallToolResult, any, error) {
	u, from, err := t.nodeRequest(req, in.MapID, in.FromNodeID, RoleEditor)
	if err != nil {
		return nil, nil, err
	}
	_, to, err := t.nodeRequest(req, in.MapID, in.ToNodeID, RoleEditor)
	if err != nil {
		return nil, nil, err
	}
	if in.FromNodeID == in.ToNodeID {
		return nil, nil, errors.New("a node can't link to itself")
	}
	if t.edgeBetween(in.MapID, in.FromNodeID, in.ToNodeID) != "" {
		return nil, mcpDone{true, "they were already linked"}, nil
	}
	err = implErr(t.maps.AddEdge(userCtx(ctx, u), in.MapID, openapi.Edge{Id: in.FromNodeID + "-" + in.ToNodeID, Source: from, Target: to}))
	if err != nil {
		return nil, nil, err
	}
	return nil, mcpDone{true, "linked"}, nil
}

func (t *mcpTools) unlinkNodes(ctx context.Context, req *mcp.CallToolRequest, in mcpLinkInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, true)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err = t.access(u, in.MapID, RoleEditor); err != nil {
		return nil, nil, err
	}
	edge := t.edgeBetween(in.MapID, in.FromNodeID, in.ToNodeID)
	if edge == "" {
		return nil, nil, errors.New("those nodes aren't linked")
	}
	if err = implErr(t.maps.DeleteEdge(userCtx(ctx, u), in.MapID, edge)); err != nil {
		return nil, nil, err
	}
	return nil, mcpDone{true, "unlinked"}, nil
}

func (t *mcpTools) deleteNode(ctx context.Context, req *mcp.CallToolRequest, in mcpNodeInput) (*mcp.CallToolResult, any, error) {
	u, _, err := t.nodeRequest(req, in.MapID, in.NodeID, RoleMaintainer)
	if err != nil {
		return nil, nil, err
	}
	first := ""
	t.h.db.View(func(tx *bolt.Tx) error { first = firstNodeKeyTx(tx, in.MapID); return nil })
	if in.NodeID == first {
		return nil, nil, errors.New("that's the map's first node, which can't be deleted")
	}
	if err = implErr(t.nodes.DeleteNode(userCtx(ctx, u), in.NodeID, in.MapID)); err != nil {
		return nil, nil, err
	}
	return nil, mcpDone{true, "deleted"}, nil
}

func (t *mcpTools) patchMap(ctx context.Context, u openapi.User, mapId string, body MapUpdate) error {
	code, raw := t.call(ctx, u, t.h.update, http.MethodPatch, "/api/v1/maps/"+url.PathEscape(mapId), map[string]string{"id": mapId}, body)
	if code >= 300 {
		return failure(code, raw)
	}
	return nil
}

func (t *mcpTools) updateMap(ctx context.Context, req *mcp.CallToolRequest, in mcpUpdateMapInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, true)
	if err != nil {
		return nil, nil, err
	}
	if _, _, err = t.access(u, in.MapID, RoleOwner); err != nil {
		return nil, nil, err
	}
	var body MapUpdate
	if s := strings.TrimSpace(in.Title); s != "" {
		body.Title = &s
	}
	body.Description, body.Tags = in.Description, in.Tags
	if body.Title == nil && body.Description == nil && body.Tags == nil {
		return nil, nil, errors.New("give a new title, description or tags")
	}
	if err = t.patchMap(ctx, u, in.MapID, body); err != nil {
		return nil, nil, err
	}
	return nil, mcpDone{true, "updated"}, nil
}

func (t *mcpTools) makePublic(ctx context.Context, req *mcp.CallToolRequest, in mcpPublishInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, true)
	if err != nil {
		return nil, nil, err
	}
	if !in.Confirm {
		return nil, nil, errors.New("ask the person first; call again with confirm: true only if they said yes")
	}
	meta, _, err := t.access(u, in.MapID, RoleOwner)
	if err != nil {
		return nil, nil, err
	}
	if meta.Visibility == VisibilityPublic {
		return nil, mcpDone{true, "it was already public"}, nil
	}
	pub := VisibilityPublic
	if err = t.patchMap(ctx, u, in.MapID, MapUpdate{Visibility: &pub}); err != nil {
		return nil, nil, err
	}
	return nil, mcpDone{true, "the map is public now"}, nil
}

func (t *mcpTools) forkMap(ctx context.Context, req *mcp.CallToolRequest, in mcpForkInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, true)
	if err != nil {
		return nil, nil, err
	}
	src, _, err := t.access(u, in.MapID, RoleNone)
	if err != nil {
		return nil, nil, err
	}
	if t.h.limits != nil { // a fork is a new map: it counts toward the AI's maps a day
		if ok, _ := t.h.limits.take(rateAIMap, u.Id, t.h.clock.Now()); !ok {
			return nil, nil, fmt.Errorf("that's the limit of %d new maps a day from AI apps", rateAIMap.Max)
		}
	}
	body := ForkRequest{NewMapRequest: NewMapRequest{Title: strings.TrimSpace(in.Title), Visibility: VisibilityPrivate}}
	code, raw := t.call(ctx, u, t.h.fork, http.MethodPost, "/api/v1/maps/"+url.PathEscape(src.ID)+"/forks", map[string]string{"id": src.ID}, body)
	if code >= 300 {
		return nil, nil, failure(code, raw)
	}
	var d MapDetail
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, nil, err
	}
	return nil, map[string]any{"fork_map_id": d.ID, "url": mapURL(d.MapSummary), "forked_from": src.ID,
		"note": "Your private copy keeps the original's node ids: change it, then call open_pull_request."}, nil
}

func (t *mcpTools) openPullRequest(ctx context.Context, req *mcp.CallToolRequest, in mcpPullInput) (*mcp.CallToolResult, any, error) {
	u, err := t.caller(req, true)
	if err != nil {
		return nil, nil, err
	}
	fork, _, err := t.access(u, in.ForkMapID, RoleEditor)
	if err != nil {
		return nil, nil, err
	}
	if fork.ForkedFrom == "" {
		return nil, nil, errors.New("that map isn't a fork: make one with fork_map first")
	}
	to, _, err := t.access(u, fork.ForkedFrom, RoleNone)
	if err != nil {
		return nil, nil, errors.New("you can't see the map this fork came from any more")
	}
	code, raw := t.call(ctx, u, t.h.openPull, http.MethodPost, "/api/v1/maps/"+url.PathEscape(to.ID)+"/pulls", map[string]string{"id": to.ID},
		OpenPullRequest{From: fork.ID, Title: in.Title, Body: in.Description})
	if code >= 300 {
		return nil, nil, failure(code, raw)
	}
	var pr PullRequest
	if err := json.Unmarshal(raw, &pr); err != nil {
		return nil, nil, err
	}
	var s MapSummary
	t.h.db.View(func(tx *bolt.Tx) error { s = summaryTx(tx, to, RoleNone); return nil })
	return nil, map[string]any{"number": pr.Number, "url": fmt.Sprintf("%s/pulls/%d", mapURL(s), pr.Number),
		"note": "The map's maintainers will review it; you'll get a notification when they do."}, nil
}
