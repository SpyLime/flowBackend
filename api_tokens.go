package main

// Personal access tokens, for AI apps that connect to the site's MCP endpoint
// (/mcp) as you. A token is shown once; only its SHA-256 is stored. It works
// only on /mcp, acts with your own role on each map (never site-admin power),
// and stops working when it expires, is revoked, or you lose AI access.
//
// AI access is for site admins and the people they allow (the aiAccess bucket).

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

const (
	KeyAPITokens = "apiTokens" // sha256(token) hex → APIToken
	KeyAIAccess  = "aiAccess"  // user id → when they were allowed
	KeySiteFlags = "siteFlags" // site-wide switches
	FlagAIOpen   = "aiOpen"    // AI apps are open to everyone signed in

	ScopeRead  = "read"  // look at maps you can see
	ScopeBuild = "build" // also build and edit maps you can edit

	tokenPrefix       = "flw_"
	maxTokensPerUser  = 10
	defaultTokenDays  = 90
	maxTokenDays      = 365
	maxTokenName      = 60
	tokenLastUsedEach = 5 * time.Minute
)

type APIToken struct {
	ID       string     `json:"id"`
	UserID   string     `json:"-"`
	Name     string     `json:"name"`
	Scope    string     `json:"scope"`
	Created  time.Time  `json:"created"`
	Expires  time.Time  `json:"expires"`
	LastUsed *time.Time `json:"lastUsed,omitempty"`
}

// apiTokenRecord is how a token is stored: APIToken hides the user id from JSON.
type apiTokenRecord struct {
	APIToken
	User string `json:"user"`
}

func hashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func hasAIAccessTx(tx *bolt.Tx, userId string) bool {
	if userId == "" {
		return false
	}
	if isSiteAdminTx(tx, userId) || aiOpenTx(tx) {
		return true
	}
	b := tx.Bucket([]byte(KeyAIAccess))
	return b != nil && b.Get([]byte(userId)) != nil
}

func aiOpenTx(tx *bolt.Tx) bool {
	b := tx.Bucket([]byte(KeySiteFlags))
	return b != nil && b.Get([]byte(FlagAIOpen)) != nil
}

// aiCountsTx fills in the access list, live tokens and live connections.
func aiCountsTx(tx *bolt.Tx, now time.Time, m *MetricAI) {
	m.Open = aiOpenTx(tx)
	if b := tx.Bucket([]byte(KeyAIAccess)); b != nil {
		m.Allowed = b.Stats().KeyN
	}
	if b := tx.Bucket([]byte(KeyAPITokens)); b != nil {
		b.ForEach(func(k, _ []byte) error {
			if t, ok := readTokenTx(tx, string(k)); ok && now.Before(t.Expires) {
				m.Tokens++
			}
			return nil
		})
	}
	if b := tx.Bucket([]byte(KeyOAuthGrants)); b != nil {
		b.ForEach(func(k, _ []byte) error {
			if g, ok := readGrantTx(tx, string(k)); ok && now.Sub(g.LastUsed) <= grantLapse {
				m.Connections++
			}
			return nil
		})
	}
}

func readTokenTx(tx *bolt.Tx, hash string) (APIToken, bool) {
	b := tx.Bucket([]byte(KeyAPITokens))
	if b == nil {
		return APIToken{}, false
	}
	v := b.Get([]byte(hash))
	if v == nil {
		return APIToken{}, false
	}
	var r apiTokenRecord
	if json.Unmarshal(v, &r) != nil {
		return APIToken{}, false
	}
	r.APIToken.UserID = r.User
	return r.APIToken, true
}

func putTokenTx(tx *bolt.Tx, hash string, t APIToken) error {
	b, err := tx.CreateBucketIfNotExists([]byte(KeyAPITokens))
	if err != nil {
		return err
	}
	data, err := json.Marshal(apiTokenRecord{APIToken: t, User: t.UserID})
	if err != nil {
		return err
	}
	return b.Put([]byte(hash), data)
}

// userTokensTx lists userId's tokens (hash → token), newest first.
func userTokensTx(tx *bolt.Tx, userId string) ([]string, []APIToken) {
	var hashes []string
	var out []APIToken
	if b := tx.Bucket([]byte(KeyAPITokens)); b != nil {
		b.ForEach(func(k, _ []byte) error {
			if t, ok := readTokenTx(tx, string(k)); ok && t.UserID == userId {
				hashes = append(hashes, string(k))
				out = append(out, t)
			}
			return nil
		})
	}
	idx := make([]int, len(out))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(a, b int) bool { return out[idx[a]].Created.After(out[idx[b]].Created) })
	h2, o2 := make([]string, len(out)), make([]APIToken, len(out))
	for i, j := range idx {
		h2[i], o2[i] = hashes[j], out[j]
	}
	return h2, o2
}

// createTokenTx makes a token for userId and returns it with its secret, the
// only time the secret is known.
func createTokenTx(tx *bolt.Tx, now time.Time, userId, name, scope string, days int) (APIToken, string, error) {
	name = strings.TrimSpace(name)
	switch {
	case !hasAIAccessTx(tx, userId):
		return APIToken{}, "", &mapAccessError{http.StatusForbidden, "AI access isn't turned on for your account yet: ask a site admin"}
	case name == "":
		return APIToken{}, "", errors.New("give the token a name, like the app you'll use it in")
	case len([]rune(name)) > maxTokenName:
		return APIToken{}, "", fmt.Errorf("the name is longer than %d characters", maxTokenName)
	case scope != ScopeRead && scope != ScopeBuild:
		return APIToken{}, "", errors.New(`scope must be "read" or "build"`)
	}
	if days == 0 {
		days = defaultTokenDays
	}
	if days < 1 || days > maxTokenDays {
		return APIToken{}, "", fmt.Errorf("a token lasts 1 to %d days", maxTokenDays)
	}
	if _, mine := userTokensTx(tx, userId); len(mine) >= maxTokensPerUser {
		return APIToken{}, "", fmt.Errorf("you have %d tokens, the most allowed: revoke one first", maxTokensPerUser)
	}
	secret := tokenPrefix + randomString(32)
	t := APIToken{ID: randomString(9), UserID: userId, Name: name, Scope: scope, Created: now,
		Expires: now.Add(time.Duration(days) * 24 * time.Hour)}
	return t, secret, putTokenTx(tx, hashToken(secret), t)
}

// tokenUserTx checks a secret: the token, if it is live and its owner still has AI access.
func tokenUserTx(tx *bolt.Tx, now time.Time, secret string) (APIToken, error) {
	if !strings.HasPrefix(secret, tokenPrefix) {
		return APIToken{}, errors.New("not a Flow Learning token")
	}
	t, ok := readTokenTx(tx, hashToken(secret))
	switch {
	case !ok:
		return t, errors.New("unknown or revoked token")
	case !now.Before(t.Expires):
		return t, errors.New("this token has expired: make a new one on your profile")
	case !hasAIAccessTx(tx, t.UserID):
		return t, errors.New("AI access is no longer turned on for this account")
	}
	return t, nil
}

// noteTokenUsed records when a token was last used, at most every few minutes.
func noteTokenUsed(db *bolt.DB, now time.Time, secret string, t APIToken) {
	if t.LastUsed != nil && now.Sub(*t.LastUsed) < tokenLastUsedEach {
		return
	}
	_ = db.Update(func(tx *bolt.Tx) error {
		hash := hashToken(secret)
		cur, ok := readTokenTx(tx, hash)
		if !ok {
			return nil
		}
		cur.LastUsed = &now
		return putTokenTx(tx, hash, cur)
	})
}

// ---------- handlers ----------

type TokenList struct {
	Allowed bool       `json:"allowed"` // AI access is on for you
	Tokens  []APIToken `json:"tokens"`
}

type NewToken struct {
	Token  APIToken `json:"token"`
	Secret string   `json:"secret"` // shown only now
}

// GET /api/v1/me/tokens
func (h mapHandlers) myTokens(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	out := TokenList{Tokens: []APIToken{}}
	h.db.View(func(tx *bolt.Tx) error {
		out.Allowed = hasAIAccessTx(tx, userId)
		if _, ts := userTokensTx(tx, userId); ts != nil {
			out.Tokens = ts
		}
		return nil
	})
	writeJSON(w, http.StatusOK, out)
}

// POST /api/v1/me/tokens {name, scope, days}
func (h mapHandlers) createToken(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var body struct {
		Name  string `json:"name"`
		Scope string `json:"scope"`
		Days  int    `json:"days"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	var out NewToken
	err := h.db.Update(func(tx *bolt.Tx) error {
		var err error
		out.Token, out.Secret, err = createTokenTx(tx, h.clock.Now(), userId, body.Name, body.Scope, body.Days)
		return err
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// DELETE /api/v1/me/tokens/{tid}
func (h mapHandlers) revokeToken(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	tid := mux.Vars(r)["tid"]
	found := false
	err := h.db.Update(func(tx *bolt.Tx) error {
		hashes, ts := userTokensTx(tx, userId)
		for i, t := range ts {
			if t.ID == tid {
				found = true
				return tx.Bucket([]byte(KeyAPITokens)).Delete([]byte(hashes[i]))
			}
		}
		return nil
	})
	switch {
	case err != nil:
		writeError(w, http.StatusInternalServerError, err)
	case !found:
		writeError(w, http.StatusNotFound, errors.New("no such token"))
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// AIAccessEntry is someone allowed to connect AI apps.
type AIAccessEntry struct {
	User    UserRef   `json:"user"`
	Granted time.Time `json:"granted"`
}

// AIAccess is who may connect AI apps.
type AIAccess struct {
	Open   bool            `json:"open"` // everyone signed in may
	People []AIAccessEntry `json:"people"`
}

// GET /api/v1/admin/ai-access: who may connect AI apps (site admins always may).
func (h mapHandlers) aiAccessList(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	out := AIAccess{People: []AIAccessEntry{}}
	err := h.db.View(func(tx *bolt.Tx) error {
		if !isSiteAdminTx(tx, userId) {
			return &mapAccessError{http.StatusForbidden, "only site admins can see this"}
		}
		out.Open = aiOpenTx(tx)
		if b := tx.Bucket([]byte(KeyAIAccess)); b != nil {
			b.ForEach(func(k, v []byte) error {
				var at time.Time
				_ = at.UnmarshalText(v)
				out.People = append(out.People, AIAccessEntry{User: userRefTx(tx, string(k)), Granted: at})
				return nil
			})
		}
		return nil
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// PUT or DELETE /api/v1/admin/ai-access/{handle}: allow someone, or stop allowing them.
func (h mapHandlers) setAIAccess(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	err := h.db.Update(func(tx *bolt.Tx) error {
		if !isSiteAdminTx(tx, userId) {
			return &mapAccessError{http.StatusForbidden, "only site admins can change who has AI access"}
		}
		who, ok := userIdForHandleTx(tx, mux.Vars(r)["handle"])
		if !ok {
			return &mapAccessError{http.StatusNotFound, "no one has that handle"}
		}
		b, err := tx.CreateBucketIfNotExists([]byte(KeyAIAccess))
		if err != nil {
			return err
		}
		if r.Method == http.MethodDelete {
			return b.Delete([]byte(who))
		}
		at, _ := h.clock.Now().MarshalText()
		return b.Put([]byte(who), at)
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// PUT or DELETE /api/v1/admin/ai-open: open AI apps to everyone signed in, or
// back to site admins and the access list.
func (h mapHandlers) setAIOpen(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	err := h.db.Update(func(tx *bolt.Tx) error {
		if !isSiteAdminTx(tx, userId) {
			return &mapAccessError{http.StatusForbidden, "only site admins can change this"}
		}
		b, err := tx.CreateBucketIfNotExists([]byte(KeySiteFlags))
		if err != nil {
			return err
		}
		if r.Method == http.MethodDelete {
			return b.Delete([]byte(FlagAIOpen))
		}
		return b.Put([]byte(FlagAIOpen), []byte("1"))
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
