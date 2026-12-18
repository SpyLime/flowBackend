package main

// OAuth 2.1 for AI chat apps (claude.ai, ChatGPT and other MCP clients), so
// people connect them by signing in and approving, without copying a token.
//
//	/.well-known/oauth-protected-resource   which server authorizes /mcp (RFC 9728)
//	/.well-known/oauth-authorization-server  this server's endpoints (RFC 8414)
//	/oauth/register   apps register themselves (RFC 7591), public clients only
//	/oauth/authorize  checks the request, then sends the person to /connect to approve
//	/oauth/token      codes (with PKCE S256) and refresh tokens for tokens
//
// An approval is a grant: one per person and app, listed on their profile as a
// connected app they can revoke. Access tokens last an hour; refresh tokens
// rotate, and a connection lapses after 30 days without use. Tokens carry the
// same scopes as personal tokens (read, build) and the same AI-access rule.

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

const (
	KeyOAuthClients = "oauthClients" // client id → OAuthClient
	KeyOAuthCodes   = "oauthCodes"   // sha256(code) → oauthCode
	KeyOAuthGrants  = "oauthGrants"  // grant id → OAuthGrant
	KeyOAuthTokens  = "oauthTokens"  // sha256(token) → oauthToken

	accessPrefix  = "flo_"
	refreshPrefix = "flr_"
	codeLife      = 10 * time.Minute
	accessLife    = time.Hour
	grantLapse    = 30 * 24 * time.Hour // unused this long, a connection stops working
	maxRedirects  = 10
	maxClientName = 100
)

var (
	// connectors like claude.ai register from a vendor's few shared IPs, so the
	// per-IP cap is loose; rateRegisterAll is the real bound
	rateRegister    = rateRule{Name: "oauth-register", Max: 200, Window: time.Hour, What: "app registrations"}
	rateRegisterAll = rateRule{Name: "oauth-register-all", Max: 300, Window: time.Hour, What: "app registrations"} // site-wide
	rateTokenIP     = rateRule{Name: "oauth-token", Max: 60, Window: time.Minute, What: "token requests"}
	rateApprove     = rateRule{Name: "oauth-approve", Max: 30, Window: time.Hour, What: "app approvals"}
)

const unusedClientLife = 7 * 24 * time.Hour // a registered app nobody connected is forgotten after this

// Problem codes /connect shows a fixed message for.
const (
	problemUnknownApp = "unknown_app"
	problemBadReturn  = "bad_redirect"
	problemBadRequest = "bad_request"
)

// oauthProblem is a request /connect can't go on with; Code says which.
type oauthProblem struct{ Code, Msg string }

func (p *oauthProblem) Error() string { return p.Msg }

type OAuthClient struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	RedirectURIs []string  `json:"redirectUris"`
	Created      time.Time `json:"created"`
}

type oauthCode struct {
	Used        bool      `json:"used,omitempty"`  // exchanged already; kept to spot replays
	GrantID     string    `json:"grant,omitempty"` // what it was exchanged for
	ClientID    string    `json:"client"`
	UserID      string    `json:"user"`
	Scope       string    `json:"scope"`
	RedirectURI string    `json:"redirect"`
	Challenge   string    `json:"challenge"`
	Expires     time.Time `json:"expires"`
}

// OAuthGrant is a connected app: someone allowed an app to use their maps.
type OAuthGrant struct {
	ID         string    `json:"id"`
	UserID     string    `json:"-"`
	ClientID   string    `json:"-"`
	ClientName string    `json:"app"`
	Scope      string    `json:"scope"`
	Created    time.Time `json:"created"`
	LastUsed   time.Time `json:"lastUsed"`
}

type oauthGrantRecord struct {
	OAuthGrant
	User   string `json:"user"`
	Client string `json:"client"`
}

type oauthToken struct {
	GrantID string    `json:"grant"`
	Refresh bool      `json:"refresh,omitempty"`
	Spent   bool      `json:"spent,omitempty"` // a refresh token already swapped; kept to spot replays
	Expires time.Time `json:"expires"`
}

func site() string { return strings.TrimRight(siteURL, "/") }

// ---------- storage ----------

func getJSONTx(tx *bolt.Tx, bucket, key string, v interface{}) bool {
	b := tx.Bucket([]byte(bucket))
	if b == nil {
		return false
	}
	data := b.Get([]byte(key))
	return data != nil && json.Unmarshal(data, v) == nil
}

func putJSONTx(tx *bolt.Tx, bucket, key string, v interface{}) error {
	b, err := tx.CreateBucketIfNotExists([]byte(bucket))
	if err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return b.Put([]byte(key), data)
}

func deleteKeyTx(tx *bolt.Tx, bucket, key string) error {
	if b := tx.Bucket([]byte(bucket)); b != nil {
		return b.Delete([]byte(key))
	}
	return nil
}

func readGrantTx(tx *bolt.Tx, id string) (OAuthGrant, bool) {
	var r oauthGrantRecord
	if !getJSONTx(tx, KeyOAuthGrants, id, &r) {
		return OAuthGrant{}, false
	}
	r.OAuthGrant.UserID, r.OAuthGrant.ClientID = r.User, r.Client
	return r.OAuthGrant, true
}

func putGrantTx(tx *bolt.Tx, g OAuthGrant) error {
	return putJSONTx(tx, KeyOAuthGrants, g.ID, oauthGrantRecord{OAuthGrant: g, User: g.UserID, Client: g.ClientID})
}

// dropGrantTx removes a grant and every token made under it.
func dropGrantTx(tx *bolt.Tx, id string) error {
	if b := tx.Bucket([]byte(KeyOAuthTokens)); b != nil {
		var dead [][]byte
		b.ForEach(func(k, v []byte) error {
			var t oauthToken
			if json.Unmarshal(v, &t) == nil && t.GrantID == id {
				dead = append(dead, append([]byte(nil), k...))
			}
			return nil
		})
		for _, k := range dead {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
	}
	return deleteKeyTx(tx, KeyOAuthGrants, id)
}

// userGrantsTx lists userId's connected apps, most recently used first.
func userGrantsTx(tx *bolt.Tx, userId string) []OAuthGrant {
	out := []OAuthGrant{}
	if b := tx.Bucket([]byte(KeyOAuthGrants)); b != nil {
		b.ForEach(func(k, _ []byte) error {
			if g, ok := readGrantTx(tx, string(k)); ok && g.UserID == userId {
				out = append(out, g)
			}
			return nil
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastUsed.After(out[j].LastUsed) })
	return out
}

// sweepTokensTx drops expired tokens and codes, lapsed grants, and registered
// apps nobody connected.
func sweepTokensTx(tx *bolt.Tx, now time.Time) {
	if b := tx.Bucket([]byte(KeyOAuthCodes)); b != nil {
		var dead [][]byte
		b.ForEach(func(k, v []byte) error {
			var c oauthCode
			if json.Unmarshal(v, &c) != nil || !now.Before(c.Expires) {
				dead = append(dead, append([]byte(nil), k...))
			}
			return nil
		})
		for _, k := range dead {
			b.Delete(k)
		}
	}
	defer func() {
		b := tx.Bucket([]byte(KeyOAuthClients))
		if b == nil {
			return
		}
		inUse := map[string]bool{}
		if g := tx.Bucket([]byte(KeyOAuthGrants)); g != nil {
			g.ForEach(func(k, _ []byte) error {
				if gr, ok := readGrantTx(tx, string(k)); ok {
					inUse[gr.ClientID] = true
				}
				return nil
			})
		}
		var dead [][]byte
		b.ForEach(func(k, v []byte) error {
			var c OAuthClient
			if json.Unmarshal(v, &c) != nil || (!inUse[c.ID] && now.Sub(c.Created) > unusedClientLife) {
				dead = append(dead, append([]byte(nil), k...))
			}
			return nil
		})
		for _, k := range dead {
			b.Delete(k)
		}
	}()
	if b := tx.Bucket([]byte(KeyOAuthTokens)); b != nil {
		var dead [][]byte
		b.ForEach(func(k, v []byte) error {
			var t oauthToken
			if json.Unmarshal(v, &t) != nil || !now.Before(t.Expires) {
				dead = append(dead, append([]byte(nil), k...))
			}
			return nil
		})
		for _, k := range dead {
			b.Delete(k)
		}
	}
	if b := tx.Bucket([]byte(KeyOAuthGrants)); b != nil {
		var lapsed []string
		b.ForEach(func(k, _ []byte) error {
			if g, ok := readGrantTx(tx, string(k)); ok && now.Sub(g.LastUsed) > grantLapse {
				lapsed = append(lapsed, g.ID)
			}
			return nil
		})
		for _, id := range lapsed {
			dropGrantTx(tx, id)
		}
	}
}

// issueTokensTx makes an access token and a refresh token under a grant.
func issueTokensTx(tx *bolt.Tx, now time.Time, g OAuthGrant) (access, refresh string, err error) {
	access, refresh = accessPrefix+randomString(32), refreshPrefix+randomString(32)
	if err = putJSONTx(tx, KeyOAuthTokens, hashToken(access), oauthToken{GrantID: g.ID, Expires: now.Add(accessLife)}); err != nil {
		return
	}
	err = putJSONTx(tx, KeyOAuthTokens, hashToken(refresh), oauthToken{GrantID: g.ID, Refresh: true, Expires: now.Add(grantLapse)})
	return
}

// oauthAccessTx checks an access token: its grant, if it is live and its
// person still has AI access.
func oauthAccessTx(tx *bolt.Tx, now time.Time, secret string) (OAuthGrant, error) {
	var t oauthToken
	if !getJSONTx(tx, KeyOAuthTokens, hashToken(secret), &t) || t.Refresh || t.Spent {
		return OAuthGrant{}, errors.New("unknown or revoked token")
	}
	if !now.Before(t.Expires) {
		return OAuthGrant{}, errors.New("this token has expired")
	}
	g, ok := readGrantTx(tx, t.GrantID)
	switch {
	case !ok:
		return g, errors.New("this app's connection was removed")
	case now.Sub(g.LastUsed) > grantLapse:
		return g, errors.New("this connection lapsed after 30 days unused: connect again")
	case !hasAIAccessTx(tx, g.UserID):
		return g, errors.New("AI access is no longer turned on for this account")
	}
	return g, nil
}

// noteGrantUsed records when a connection was last used, at most every few minutes.
func noteGrantUsed(db *bolt.DB, now time.Time, g OAuthGrant) {
	if now.Sub(g.LastUsed) < tokenLastUsedEach {
		return
	}
	_ = db.Update(func(tx *bolt.Tx) error {
		cur, ok := readGrantTx(tx, g.ID)
		if !ok {
			return nil
		}
		cur.LastUsed = now
		return putGrantTx(tx, cur)
	})
}

// ---------- checks ----------

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkRedirectURI: https anywhere, http only to this computer (an app on
// your own machine), or an app's own scheme (like cursor://).
func checkRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Fragment != "" {
		return fmt.Errorf("%q isn't a usable redirect address", raw)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		if u.Host == "" {
			return fmt.Errorf("%q has no host", raw)
		}
	case "http":
		if !isLoopback(u.Hostname()) {
			return fmt.Errorf("%q: http is only allowed to this computer (localhost); use https", raw)
		}
	case "javascript", "data", "file", "vbscript", "blob", "about", "view-source", "filesystem", "intent", "mailto", "tel", "sms", "ftp", "ws", "wss":
		return fmt.Errorf("%q isn't a usable redirect address", raw)
	default:
		// an app's own scheme (cursor://, vscode://); web+ schemes are a web
		// page's, so a site could pose as an app with one
		if strings.HasPrefix(strings.ToLower(u.Scheme), "web+") {
			return fmt.Errorf("%q: web+ addresses can't be used to return to an app", raw)
		}
	}
	return nil
}

// appTarget says where an approval goes, for the person to check: the host
// of a web address, or the app scheme of one that opens an app.
func appTarget(raw string) (target, kind string) {
	u, err := url.Parse(raw)
	if err != nil {
		return raw, "app"
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u.Host, "web"
	case "http":
		return u.Host, "local"
	}
	if u.Host != "" {
		return u.Scheme + "://" + u.Host, "app"
	}
	return u.Scheme + ":", "app"
}

// redirectMatches: exactly as registered, except an app on this computer may
// listen on any port (RFC 8252 §7.3).
func redirectMatches(registered []string, raw string) bool {
	got, err := url.Parse(raw)
	if err != nil {
		return false
	}
	for _, r := range registered {
		if r == raw {
			return true
		}
		want, err := url.Parse(r)
		if err == nil && want.Scheme == "http" && got.Scheme == "http" && isLoopback(want.Hostname()) &&
			want.Hostname() == got.Hostname() && want.Path == got.Path && want.RawQuery == got.RawQuery {
			return true
		}
	}
	return false
}

// normalizeScope is "build" if build was asked for or nothing was, else "read".
func normalizeScope(s string) string {
	if strings.TrimSpace(s) == "" {
		return ScopeBuild
	}
	for _, f := range strings.Fields(s) {
		if f == ScopeBuild {
			return ScopeBuild
		}
	}
	return ScopeRead
}

func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// AuthorizeRequest is what an app asked for at /oauth/authorize.
type AuthorizeRequest struct {
	ClientID      string `json:"client_id"`
	RedirectURI   string `json:"redirect_uri"`
	ResponseType  string `json:"response_type"`
	Scope         string `json:"scope"`
	State         string `json:"state"`
	CodeChallenge string `json:"code_challenge"`
	Method        string `json:"code_challenge_method"`
	Resource      string `json:"resource"`
}

func authorizeRequestFrom(q url.Values) AuthorizeRequest {
	return AuthorizeRequest{ClientID: q.Get("client_id"), RedirectURI: q.Get("redirect_uri"), ResponseType: q.Get("response_type"),
		Scope: q.Get("scope"), State: q.Get("state"), CodeChallenge: q.Get("code_challenge"), Method: q.Get("code_challenge_method"),
		Resource: q.Get("resource")}
}

// checkAuthorizeTx checks a request. A bad client or redirect can't be sent
// back to the app (badApp); other problems go back as an OAuth error code.
func checkAuthorizeTx(tx *bolt.Tx, a AuthorizeRequest) (client OAuthClient, badApp error, oauthErr string) {
	if !getJSONTx(tx, KeyOAuthClients, a.ClientID, &client) {
		return client, &oauthProblem{problemUnknownApp, "this app isn't registered with Flow Learning: try connecting it again"}, ""
	}
	if !redirectMatches(client.RedirectURIs, a.RedirectURI) {
		return client, &oauthProblem{problemBadReturn, "this app asked to return to an address it didn't register"}, ""
	}
	switch {
	case a.ResponseType != "code":
		return client, nil, "unsupported_response_type"
	case a.Method != "S256" || len(a.CodeChallenge) != 43: // base64url of a sha256
		return client, nil, "invalid_request"
	case a.Resource != "" && strings.TrimRight(a.Resource, "/") != site()+"/mcp":
		return client, nil, "invalid_target"
	}
	return client, nil, ""
}

func withQuery(raw string, v url.Values) string {
	u, _ := url.Parse(raw)
	q := u.Query()
	for k, vs := range v {
		for _, s := range vs {
			q.Add(k, s)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// ---------- endpoints for apps ----------

func oauthJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, v)
}

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	oauthJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

// GET /.well-known/oauth-protected-resource[/mcp]
func protectedResourceMeta(w http.ResponseWriter, _ *http.Request) {
	oauthJSON(w, http.StatusOK, map[string]interface{}{
		"resource":                 site() + "/mcp",
		"authorization_servers":    []string{site()},
		"scopes_supported":         []string{ScopeRead, ScopeBuild},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            "Flow Learning",
	})
}

// GET /.well-known/oauth-authorization-server
func authServerMeta(w http.ResponseWriter, _ *http.Request) {
	oauthJSON(w, http.StatusOK, map[string]interface{}{
		"issuer":                                site(),
		"authorization_endpoint":                site() + "/oauth/authorize",
		"token_endpoint":                        site() + "/oauth/token",
		"registration_endpoint":                 site() + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{ScopeRead, ScopeBuild},
		"service_documentation":                 site() + "/import",
	})
}

// POST /oauth/register: an app registers itself.
func (h mapHandlers) oauthRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST a client registration")
		return
	}
	if h.limits != nil {
		now := h.clock.Now()
		if h.limits.full(rateRegisterAll, "site", now) {
			oauthError(w, http.StatusTooManyRequests, "invalid_request", "too many app registrations right now; try later")
			return
		}
		if ok, _ := h.limits.take(rateRegister, "ip:"+clientIP(r), now); !ok {
			oauthError(w, http.StatusTooManyRequests, "invalid_request", "too many registrations from here; try later")
			return
		}
		h.limits.take(rateRegisterAll, "site", now)
	}
	var body struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "couldn't read the registration")
		return
	}
	if len(body.RedirectURIs) == 0 || len(body.RedirectURIs) > maxRedirects {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("give 1 to %d redirect_uris", maxRedirects))
		return
	}
	for _, u := range body.RedirectURIs {
		if err := checkRedirectURI(u); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}
	if body.AuthMethod != "" && body.AuthMethod != "none" {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "only public clients (token_endpoint_auth_method none) with PKCE")
		return
	}
	name := strings.TrimSpace(body.ClientName)
	if name == "" {
		if u, err := url.Parse(body.RedirectURIs[0]); err == nil && u.Host != "" {
			name = u.Hostname()
		} else {
			name = "An AI app"
		}
	}
	if r := []rune(name); len(r) > maxClientName {
		name = string(r[:maxClientName])
	}
	c := OAuthClient{ID: randomString(18), Name: name, RedirectURIs: body.RedirectURIs, Created: h.clock.Now()}
	if err := h.db.Update(func(tx *bolt.Tx) error { return putJSONTx(tx, KeyOAuthClients, c.ID, c) }); err != nil {
		log.Printf("oauth register: %v", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "couldn't save the registration")
		return
	}
	oauthJSON(w, http.StatusCreated, map[string]interface{}{
		"client_id": c.ID, "client_id_issued_at": c.Created.Unix(), "client_name": c.Name, "redirect_uris": c.RedirectURIs,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// GET /oauth/authorize: checks what the app asks, then hands the person to
// /connect to sign in and approve.
func (h mapHandlers) oauthAuthorize(w http.ResponseWriter, r *http.Request) {
	a := authorizeRequestFrom(r.URL.Query())
	var badApp error
	var oauthErr string
	h.db.View(func(tx *bolt.Tx) error {
		_, badApp, oauthErr = checkAuthorizeTx(tx, a)
		return nil
	})
	// problems are shown on /connect, never bounced straight to the app's
	// address: anyone can register an app, so that would let this site
	// forward visitors anywhere without a click
	if badApp != nil {
		code := problemBadRequest
		var p *oauthProblem
		if errors.As(badApp, &p) {
			code = p.Code
		}
		http.Redirect(w, r, site()+"/connect?problem="+code, http.StatusFound)
		return
	}
	if oauthErr != "" {
		http.Redirect(w, r, site()+"/connect?problem="+problemBadRequest, http.StatusFound)
		return
	}
	http.Redirect(w, r, site()+"/connect?"+r.URL.RawQuery, http.StatusFound)
}

// POST /oauth/token
func (h mapHandlers) oauthTokenEndpoint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		oauthError(w, http.StatusMethodNotAllowed, "invalid_request", "POST to get tokens")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "couldn't read the form")
		return
	}
	f := r.PostForm
	now := h.clock.Now()
	if gt := f.Get("grant_type"); gt != "authorization_code" && gt != "refresh_token" {
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "use authorization_code or refresh_token")
		return
	}
	if h.limits != nil {
		// keyed by app as well as IP: a vendor's connectors share egress IPs,
		// and someone who learns an app's client_id can't use up its budget
		// from elsewhere
		key := "ip:" + clientIP(r)
		if id := f.Get("client_id"); id != "" {
			if len(id) > 128 {
				id = id[:128]
			}
			key = "client:" + id + "|" + key
		}
		if ok, _ := h.limits.take(rateTokenIP, key, now); !ok {
			oauthError(w, http.StatusTooManyRequests, "invalid_request", "too many token requests for this app; try again in a minute")
			return
		}
	}
	type answer struct {
		Access, Refresh, Scope string
	}
	var out answer
	var code, desc string
	err := h.db.Update(func(tx *bolt.Tx) error {
		switch f.Get("grant_type") {
		case "authorization_code":
			var c oauthCode
			key := hashToken(f.Get("code"))
			if !getJSONTx(tx, KeyOAuthCodes, key, &c) {
				code, desc = "invalid_grant", "unknown or used code"
				return nil
			}
			if c.Used {
				// a code used twice was copied: cut off what it was exchanged for
				code, desc = "invalid_grant", "unknown or used code"
				if c.GrantID != "" {
					return dropGrantTx(tx, c.GrantID)
				}
				return nil
			}
			c.Used = true // one use only
			if err := putJSONTx(tx, KeyOAuthCodes, key, c); err != nil {
				return err
			}
			switch {
			case !now.Before(c.Expires):
				code, desc = "invalid_grant", "the code expired"
			case c.ClientID != f.Get("client_id"):
				code, desc = "invalid_grant", "the code was given to another app"
			case c.RedirectURI != f.Get("redirect_uri"):
				code, desc = "invalid_grant", "redirect_uri doesn't match"
			case !pkceMatches(f.Get("code_verifier"), c.Challenge):
				code, desc = "invalid_grant", "code_verifier doesn't match"
			case !hasAIAccessTx(tx, c.UserID):
				code, desc = "access_denied", "AI access isn't turned on for this account"
			}
			if code != "" {
				return nil
			}
			var client OAuthClient
			getJSONTx(tx, KeyOAuthClients, c.ClientID, &client)
			// one connection per person and app: a new approval replaces the old
			for _, g := range userGrantsTx(tx, c.UserID) {
				if g.ClientID == c.ClientID {
					if err := dropGrantTx(tx, g.ID); err != nil {
						return err
					}
				}
			}
			g := OAuthGrant{ID: randomString(12), UserID: c.UserID, ClientID: c.ClientID, ClientName: client.Name,
				Scope: c.Scope, Created: now, LastUsed: now}
			if err := putGrantTx(tx, g); err != nil {
				return err
			}
			c.GrantID = g.ID
			if err := putJSONTx(tx, KeyOAuthCodes, key, c); err != nil {
				return err
			}
			a, rf, err := issueTokensTx(tx, now, g)
			out = answer{a, rf, g.Scope}
			return err
		case "refresh_token":
			var t oauthToken
			key := hashToken(f.Get("refresh_token"))
			if !getJSONTx(tx, KeyOAuthTokens, key, &t) || !t.Refresh || !now.Before(t.Expires) {
				code, desc = "invalid_grant", "unknown, used or expired refresh token"
				return nil
			}
			if t.Spent {
				// a refresh token used twice was copied: whoever has it, the
				// connection ends and the person connects again
				code, desc = "invalid_grant", "unknown, used or expired refresh token"
				return dropGrantTx(tx, t.GrantID)
			}
			g, ok := readGrantTx(tx, t.GrantID)
			switch {
			case !ok:
				code, desc = "invalid_grant", "this app's connection was removed"
			case g.ClientID != f.Get("client_id"):
				code, desc = "invalid_grant", "the token belongs to another app"
			case now.Sub(g.LastUsed) > grantLapse:
				code, desc = "invalid_grant", "the connection lapsed after 30 days unused"
			case !hasAIAccessTx(tx, g.UserID):
				code, desc = "invalid_grant", "AI access is no longer turned on for this account"
			}
			if code != "" {
				return nil
			}
			t.Spent = true // refresh tokens rotate; the old one is kept to spot replays
			if err := putJSONTx(tx, KeyOAuthTokens, key, t); err != nil {
				return err
			}
			g.LastUsed = now
			if err := putGrantTx(tx, g); err != nil {
				return err
			}
			a, rf, err := issueTokensTx(tx, now, g)
			out = answer{a, rf, g.Scope}
			return err
		default:
			code, desc = "unsupported_grant_type", "use authorization_code or refresh_token"
			return nil
		}
	})
	switch {
	case err != nil:
		log.Printf("oauth token: %v", err)
		oauthError(w, http.StatusInternalServerError, "server_error", "something went wrong; try again")
	case code != "":
		oauthError(w, http.StatusBadRequest, code, desc)
	default:
		oauthJSON(w, http.StatusOK, map[string]interface{}{"access_token": out.Access, "token_type": "Bearer",
			"expires_in": int(accessLife.Seconds()), "refresh_token": out.Refresh, "scope": out.Scope})
	}
}

// ---------- the person's side (signed in on the site) ----------

// ConnectRequest is what /connect shows before the person approves.
type ConnectRequest struct {
	App       string `json:"app"`
	AppHost   string `json:"appHost"` // where it will send the approval
	AppKind   string `json:"appKind"` // web (https), local (this computer) or app (opens an app)
	Scope     string `json:"scope"`   // what it asked for: read or build
	Allowed   bool   `json:"allowed"` // AI access is on for this person
	Connected bool   `json:"connected"`
	You       string `json:"you"` // the handle you're signed in as
}

// GET /api/v1/oauth/request?<the app's authorize parameters>
func (h mapHandlers) oauthRequestInfo(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	a := authorizeRequestFrom(r.URL.Query())
	var out ConnectRequest
	var problem error
	h.db.View(func(tx *bolt.Tx) error {
		client, badApp, oauthErr := checkAuthorizeTx(tx, a)
		switch {
		case badApp != nil:
			problem = badApp
		case oauthErr != "":
			problem = fmt.Errorf("this app's request isn't valid (%s)", oauthErr)
		default:
			target, kind := appTarget(a.RedirectURI)
			out = ConnectRequest{App: client.Name, AppHost: target, AppKind: kind, Scope: normalizeScope(a.Scope),
				Allowed: hasAIAccessTx(tx, userId), You: handleOfTx(tx, userId)}
			for _, g := range userGrantsTx(tx, userId) {
				out.Connected = out.Connected || g.ClientID == client.ID
			}
		}
		return nil
	})
	if problem != nil {
		writeError(w, http.StatusBadRequest, problem)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// POST /api/v1/oauth/approve {request, scope, approve}: the redirect back to the app.
func (h mapHandlers) oauthApprove(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var body struct {
		Request AuthorizeRequest `json:"request"`
		Scope   string           `json:"scope"`
		Approve bool             `json:"approve"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	if body.Approve && !h.allowEveryone(w, r, rateApprove) {
		return
	}
	a := body.Request
	var redirect string
	err := h.db.Update(func(tx *bolt.Tx) error {
		_, badApp, oauthErr := checkAuthorizeTx(tx, a)
		switch {
		case badApp != nil:
			return badApp
		case oauthErr != "":
			redirect = withQuery(a.RedirectURI, url.Values{"error": {oauthErr}, "state": {a.State}, "iss": {site()}})
			return nil
		case !body.Approve:
			redirect = withQuery(a.RedirectURI, url.Values{"error": {"access_denied"}, "state": {a.State}, "iss": {site()}})
			return nil
		case !hasAIAccessTx(tx, userId):
			return &mapAccessError{http.StatusForbidden, "AI access isn't turned on for your account yet: ask a site admin"}
		}
		// the person may give less than the app asked for, never more
		scope := normalizeScope(body.Scope)
		if normalizeScope(a.Scope) == ScopeRead {
			scope = ScopeRead
		}
		code := randomString(32)
		c := oauthCode{ClientID: a.ClientID, UserID: userId, Scope: scope, RedirectURI: a.RedirectURI,
			Challenge: a.CodeChallenge, Expires: h.clock.Now().Add(codeLife)}
		if err := putJSONTx(tx, KeyOAuthCodes, hashToken(code), c); err != nil {
			return err
		}
		redirect = withQuery(a.RedirectURI, url.Values{"code": {code}, "state": {a.State}, "iss": {site()}})
		return nil
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"redirect": redirect})
}

// GET /api/v1/me/connections: your connected apps.
func (h mapHandlers) myConnections(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var out []OAuthGrant
	h.db.View(func(tx *bolt.Tx) error {
		out = userGrantsTx(tx, userId)
		return nil
	})
	writeJSON(w, http.StatusOK, out)
}

// DELETE /api/v1/me/connections/{gid}: disconnect an app.
func (h mapHandlers) dropConnection(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	found := false
	err := h.db.Update(func(tx *bolt.Tx) error {
		g, ok := readGrantTx(tx, mux.Vars(r)["gid"])
		if !ok || g.UserID != userId {
			return nil
		}
		found = true
		return dropGrantTx(tx, g.ID)
	})
	switch {
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	case !found:
		writeError(w, http.StatusNotFound, errors.New("no such connected app"))
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// isOpenOAuthPath: endpoints apps call from anywhere, without cookies.
func isOpenOAuthPath(p string) bool {
	return strings.HasPrefix(p, "/.well-known/") || p == "/oauth/register" || p == "/oauth/token" || p == "/mcp"
}

// sweepOAuthLoop clears out old OAuth records and rate-limit counts every
// hour, instead of on requests anyone can send.
func (h mapHandlers) sweepOAuthLoop() {
	for range time.Tick(time.Hour) {
		now := h.clock.Now()
		if err := h.db.Update(func(tx *bolt.Tx) error { sweepTokensTx(tx, now); return nil }); err != nil {
			return // the database closed
		}
		if h.limits != nil {
			h.limits.prune(now)
		}
	}
}
