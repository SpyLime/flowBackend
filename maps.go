package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

// A map works like a GitHub repo: it has a namespace (the user whose handle
// prefixes its URL), members with roles, and public or private visibility.
// Its nodes and edges live in topics/<map id>, as they always have; the map
// id of a map that existed before maps were introduced is its old topic title.

// Map roles, lowest to highest. Site admins (User.Role == KeyAdmin) act as owners.
const (
	RoleNone       = 0
	RoleViewer     = 1
	RoleEditor     = 2
	RoleMaintainer = 3
	RoleOwner      = 4
)

const (
	KeyMaps        = "maps"        // map id -> MapMeta
	KeyMapSlugs    = "mapslugs"    // "<namespace user id>/<slug>" -> map id
	KeyHandles     = "handles"     // handle -> user id
	KeyUserHandles = "userhandles" // user id -> handle
	KeyOldHandles  = "oldhandles"  // a handle someone used to have -> their user id, so old links still work

	VisibilityPublic  = "public"
	VisibilityPrivate = "private"

	maxTags = 10
)

var (
	errMapNotFound    = errors.New("map not found")
	errSlugTaken      = errors.New("you already have a map with that name")
	errHandleTaken    = errors.New("that handle is taken")
	errHandleReserved = errors.New("that handle is reserved for the site; pick another")
	errHandleFormat   = errors.New("handles are 2-39 characters: lowercase letters, numbers and single dashes")
)

// MapMeta is everything about a map except its nodes and edges.
type MapMeta struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Slug        string         `json:"slug"`
	Namespace   string         `json:"namespace"`
	Description string         `json:"description,omitempty"`
	Tags        []string       `json:"tags"`
	Visibility  string         `json:"visibility"`
	Roles       map[string]int `json:"roles"`
	CreatedAt   time.Time      `json:"createdAt"`
	UpdatedAt   time.Time      `json:"updatedAt"`
	ForkedFrom  string         `json:"forkedFrom,omitempty"`
	BuiltBy     string         `json:"builtBy,omitempty"`  // "ai": made by an AI import or app
	RootNode    string         `json:"rootNode,omitempty"` // key of the map's start node; empty on older maps
}

const (
	maxMapTitle       = 200
	maxMapDescription = 5000
)

// UserRef identifies a user in API responses.
type UserRef struct {
	ID     string `json:"id"`
	Handle string `json:"handle"`
	Name   string `json:"name"`
	Org    bool   `json:"org,omitempty"` // an organization, not a person
}

// MapSummary is a map as it appears in lists and search results.
type MapSummary struct {
	ID          string    `json:"id"`
	Title       string    `json:"title"`
	Slug        string    `json:"slug"`
	Description string    `json:"description,omitempty"`
	Tags        []string  `json:"tags"`
	Visibility  string    `json:"visibility"`
	Owner       UserRef   `json:"owner"`
	UpdatedAt   time.Time `json:"updatedAt"`
	NodeCount   int       `json:"nodeCount"`
	MyRole      int       `json:"myRole"`
	RealRole    int       `json:"realRole"`          // MyRole leaving site-admin power aside
	AIBuilt     bool      `json:"aiBuilt,omitempty"` // an AI built it and it's still private
	Stars       int       `json:"stars"`
	Forks       int       `json:"forks"` // public forks
}

// MapMember is one person with a role on a map.
type MapMember struct {
	UserRef
	Role int `json:"role"`
}

// MapDetail is a single map with its members.
type MapDetail struct {
	MapSummary
	Members         []MapMember    `json:"members"`
	ForkedFrom      *MapPointer    `json:"forkedFrom,omitempty"`
	ForkCount       int            `json:"forkCount"`
	OpenPulls       int            `json:"openPulls"`       // open pull requests to this map
	OpenMerges      int            `json:"openMerges"`      // open requests to merge one of its nodes into another
	OpenDiscussions int            `json:"openDiscussions"` // not counting requests
	OpenRequests    int            `json:"openRequests"`
	RequestNodes    map[string]int `json:"requestNodes,omitempty"` // open requests on each node
	FromPull        int            `json:"fromPull,omitempty"`     // for a fork: its open pull request's number upstream
	Starred         bool           `json:"starred"`                // by the caller
	Behind          int            `json:"behind"`                 // for a fork: upstream nodes and connections a default sync would bring in
	BehindAll       int            `json:"behindAll"`              // ... and syncing the whole map
	Updates         int            `json:"updates"`                // ... of which: nodes it edited that upstream changed since
	Releases        int            `json:"releases"`
	Watch           WatchState     `json:"watch"` // the caller's
}

// ---------- handles ----------

var (
	handleRe    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	nonSlugRune = regexp.MustCompile(`[^a-z0-9]+`)
	// first path segments the frontend or backend already uses
	reservedHandles = map[string]bool{
		"admin": true, "api": true, "auth": true, "avatar": true, "explore": true, "issues": true,
		"login": true, "logout": true, "maps": true, "new": true, "orgs": true, "privacy-policy": true,
		"settings": true, "static": true, "terms-of-service": true, "topics": true,
		"user-page": true, "users": true, "user": true, "site-admin": true,
	}
)

// slugify turns free text into lowercase words joined by single dashes.
func slugify(s string, max int) string {
	s = nonSlugRune.ReplaceAllString(strings.ToLower(s), "-")
	s = strings.Trim(s, "-")
	if len(s) > max {
		s = strings.Trim(s[:max], "-")
	}
	return s
}

func validHandle(h string) bool {
	return len(h) >= 2 && len(h) <= 39 && handleRe.MatchString(h) && !reservedHandles[h]
}

func handleOfTx(tx *bolt.Tx, userId string) string {
	b := tx.Bucket([]byte(KeyUserHandles))
	if b == nil {
		return ""
	}
	return string(b.Get([]byte(userId)))
}

// movedHandleTx is the current handle of whoever used to have handle, if it's
// not someone's handle now (then it's theirs) and its old owner still has one.
func movedHandleTx(tx *bolt.Tx, handle string) (string, bool) {
	handle = strings.ToLower(handle)
	if _, taken := userIdForHandleTx(tx, handle); taken {
		return "", false
	}
	b := tx.Bucket([]byte(KeyOldHandles))
	if b == nil {
		return "", false
	}
	id := b.Get([]byte(handle))
	if id == nil {
		return "", false
	}
	now := handleOfTx(tx, string(id))
	return now, now != "" && now != handle
}

func userIdForHandleTx(tx *bolt.Tx, handle string) (string, bool) {
	b := tx.Bucket([]byte(KeyHandles))
	if b == nil {
		return "", false
	}
	id := b.Get([]byte(strings.ToLower(handle)))
	return string(id), id != nil
}

// ensureHandleTx gives a user a handle derived from preferred if they have none yet.
func ensureHandleTx(tx *bolt.Tx, userId, preferred string) (string, error) {
	if h := handleOfTx(tx, userId); h != "" {
		return h, nil
	}
	base := slugify(preferred, 34)
	if len(base) < 2 || !validHandle(base) {
		base = "user"
	}
	handles, err := tx.CreateBucketIfNotExists([]byte(KeyHandles))
	if err != nil {
		return "", err
	}
	for i := 1; i < 10000; i++ {
		h := base
		if i > 1 {
			h = fmt.Sprintf("%s-%d", base, i)
		}
		if handles.Get([]byte(h)) == nil && validHandle(h) {
			return h, setHandleTx(tx, userId, h)
		}
	}
	return "", fmt.Errorf("could not find a free handle for %s", userId)
}

var (
	handleWords1 = strings.Fields("quiet swift calm bold brave steady sly nimble patient sharp loose heavy tight smooth sneaky gentle stubborn clever fresh tough")
	handleWords2 = strings.Fields("otter badger mantis falcon heron python tiger bison crane gecko marten lynx wolf orca raven panda moose ferret cobra octopus")
)

func randomPick(words []string) string {
	n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(words))))
	return words[n.Int64()]
}

// ensureRandomHandleTx gives a new user a random handle such as quiet-otter-482, so
// their sign-in name (often a real name) isn't shown; they're nudged to pick their own.
func ensureRandomHandleTx(tx *bolt.Tx, userId string) (string, error) {
	if h := handleOfTx(tx, userId); h != "" {
		return h, nil
	}
	handles, err := tx.CreateBucketIfNotExists([]byte(KeyHandles))
	if err != nil {
		return "", err
	}
	for i := 0; i < 50; i++ {
		h := fmt.Sprintf("%s-%s-%s", randomPick(handleWords1), randomPick(handleWords2), RandomString(3))
		if handles.Get([]byte(h)) == nil && validHandle(h) {
			return h, setHandleTx(tx, userId, h)
		}
	}
	return ensureHandleTx(tx, userId, "user") // user-2, user-3, ...
}

// isRandomHandle: one ensureRandomHandleTx made (word-word-123), so the person hasn't picked their own yet.
func isRandomHandle(h string) bool {
	parts := strings.Split(h, "-")
	if len(parts) != 3 || len(parts[2]) != 3 || strings.Trim(parts[2], "0123456789") != "" {
		return false
	}
	has := func(words []string, w string) bool {
		for _, x := range words {
			if x == w {
				return true
			}
		}
		return false
	}
	return has(handleWords1, parts[0]) && has(handleWords2, parts[1])
}

// setHandleTx changes a user's handle, freeing the old one.
func setHandleTx(tx *bolt.Tx, userId, handle string) error {
	handle = strings.ToLower(handle)
	if reservedHandles[handle] {
		return errHandleReserved
	}
	if !validHandle(handle) {
		return errHandleFormat
	}
	handles, err := tx.CreateBucketIfNotExists([]byte(KeyHandles))
	if err != nil {
		return err
	}
	userHandles, err := tx.CreateBucketIfNotExists([]byte(KeyUserHandles))
	if err != nil {
		return err
	}
	if owner := handles.Get([]byte(handle)); owner != nil {
		if string(owner) == userId {
			return nil
		}
		return errHandleTaken
	}
	if old := userHandles.Get([]byte(userId)); old != nil {
		old = append([]byte{}, old...)
		if err := handles.Delete(old); err != nil {
			return err
		}
		oldHandles, err := tx.CreateBucketIfNotExists([]byte(KeyOldHandles))
		if err != nil {
			return err
		}
		if err := oldHandles.Put(old, []byte(userId)); err != nil {
			return err
		}
	}
	if err := handles.Put([]byte(handle), []byte(userId)); err != nil {
		return err
	}
	return userHandles.Put([]byte(userId), []byte(handle))
}

func userRefTx(tx *bolt.Tx, userId string) UserRef {
	ref := UserRef{ID: userId, Handle: handleOfTx(tx, userId)}
	if o, ok := getOrgTx(tx, userId); ok { // an org's name is its public name; a person's account name stays private
		ref.Name, ref.Org = o.Name, true
	}
	return ref
}

// ---------- map records ----------

func getMapMetaTx(tx *bolt.Tx, mapId string) (meta MapMeta, err error) {
	b := tx.Bucket([]byte(KeyMaps))
	if b == nil {
		return meta, errMapNotFound
	}
	data := b.Get([]byte(mapId))
	if data == nil {
		return meta, errMapNotFound
	}
	err = json.Unmarshal(data, &meta)
	if meta.Roles == nil {
		meta.Roles = map[string]int{}
	}
	return
}

func putMapMetaTx(tx *bolt.Tx, meta MapMeta) error {
	b, err := tx.CreateBucketIfNotExists([]byte(KeyMaps))
	if err != nil {
		return err
	}
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	return b.Put([]byte(meta.ID), data)
}

func slugKey(namespace, slug string) []byte { return []byte(namespace + "/" + slug) }

// claimSlugTx reserves slug in the namespace for mapId. With unique, it
// appends -2, -3... until free; otherwise a taken slug is an error.
func claimSlugTx(tx *bolt.Tx, namespace, slug, mapId string, unique bool) (string, error) {
	b, err := tx.CreateBucketIfNotExists([]byte(KeyMapSlugs))
	if err != nil {
		return "", err
	}
	if slug == "" {
		slug = "map"
	}
	for i := 1; i < 10000; i++ {
		s := slug
		if i > 1 {
			s = fmt.Sprintf("%s-%d", slug, i)
		}
		existing := b.Get(slugKey(namespace, s))
		if existing == nil || string(existing) == mapId {
			return s, b.Put(slugKey(namespace, s), []byte(mapId))
		}
		if !unique {
			return "", errSlugTaken
		}
	}
	return "", fmt.Errorf("no free slug for %s", slug)
}

func releaseSlugTx(tx *bolt.Tx, namespace, slug string) error {
	if b := tx.Bucket([]byte(KeyMapSlugs)); b != nil {
		return b.Delete(slugKey(namespace, slug))
	}
	return nil
}

func normalizeTags(tags []string) []string {
	out := make([]string, 0, len(tags))
	seen := map[string]bool{}
	for _, t := range tags {
		t = slugify(t, 30)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
		if len(out) == maxTags {
			break
		}
	}
	return out
}

func newMapId() string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 12)
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		b[i] = letters[n.Int64()]
	}
	return "m" + string(b)
}

// NewMapRequest is the body of POST /api/v1/maps.
type NewMapRequest struct {
	Title       string   `json:"title"`
	Slug        string   `json:"slug"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
	Visibility  string   `json:"visibility"`
	Owner       string   `json:"owner,omitempty"` // handle of an organization to own it; empty: you
}

// createMapTx makes a map owned by user, with the usual empty starting node.
// mapId may be given (legacy topics use their title); otherwise one is generated.
func createMapTx(tx *bolt.Tx, clock Clock, mapId string, req NewMapRequest, user openapi.User) (meta MapMeta, err error) {
	if meta, err = newMapRecordTx(tx, clock, mapId, req, user); err != nil {
		return
	}
	if meta.RootNode, err = createMapContentTx(tx, clock, meta.ID, meta.Title, user); err != nil {
		return
	}
	err = putMapMetaTx(tx, meta)
	return
}

// newMapRecordTx validates req and stores the map record and its URL name, without content.
func newMapRecordTx(tx *bolt.Tx, clock Clock, mapId string, req NewMapRequest, user openapi.User) (meta MapMeta, err error) {
	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		return meta, errors.New("a map needs a title")
	}
	if len([]rune(req.Title)) > maxMapTitle || len([]rune(req.Description)) > maxMapDescription {
		return meta, fmt.Errorf("a map's title can be at most %d characters and its description %d", maxMapTitle, maxMapDescription)
	}
	if req.Visibility == "" {
		req.Visibility = VisibilityPublic
	}
	if req.Visibility != VisibilityPublic && req.Visibility != VisibilityPrivate {
		return meta, errors.New("visibility must be public or private")
	}
	if mapId == "" {
		mapId = newMapId()
	}
	slug := slugify(req.Slug, 60)
	unique := slug == ""
	if unique {
		slug = slugify(req.Title, 60)
	}
	slug, err = claimSlugTx(tx, user.Id, slug, mapId, unique)
	if err != nil {
		return meta, err
	}
	now := clock.Now()
	meta = MapMeta{
		ID:          mapId,
		Title:       req.Title,
		Slug:        slug,
		Namespace:   user.Id,
		Description: strings.TrimSpace(req.Description),
		Tags:        normalizeTags(req.Tags),
		Visibility:  req.Visibility,
		Roles:       map[string]int{user.Id: RoleOwner},
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err = putMapMetaTx(tx, meta); err != nil {
		return
	}
	_, err = ensureHandleTx(tx, user.Id, user.Username)
	return
}

// createMapBucketsTx makes topics/<mapId> with empty nodes and edges buckets.
func createMapBucketsTx(tx *bolt.Tx, mapId string) (*bolt.Bucket, error) {
	topicsBucket, err := tx.CreateBucketIfNotExists([]byte(KeyTopics))
	if err != nil {
		return nil, err
	}
	topicBucket, err := topicsBucket.CreateBucket([]byte(mapId))
	if err != nil {
		return nil, err
	}
	if _, err = topicBucket.CreateBucket([]byte(KeyNodes)); err != nil {
		return nil, err
	}
	if _, err = topicBucket.CreateBucket([]byte(KeyEdges)); err != nil {
		return nil, err
	}
	return topicBucket, nil
}

// createMapContentTx makes the map's node and edge buckets and a first node
// named after the map, so a new map has somewhere to start from. It returns
// that node's key.
func createMapContentTx(tx *bolt.Tx, clock Clock, mapId, title string, user openapi.User) (string, error) {
	topicBucket, err := createMapBucketsTx(tx, mapId)
	if err != nil {
		return "", err
	}
	nodesBucket := topicBucket.Bucket([]byte(KeyNodes))
	id := clock.Now()
	first := openapi.NodeData{
		Id:        id,
		Title:     title,
		Topic:     mapId,
		CreatedBy: openapi.UserIdentifier{Id: user.Id, Username: user.Username},
	}
	data, err := json.Marshal(first)
	if err != nil {
		return "", err
	}
	key, err := id.MarshalText()
	if err != nil {
		return "", err
	}
	if err = nodesBucket.Put(key, data); err != nil {
		return "", err
	}
	if _, err = recordVersionTx(tx, id, mapId, string(key), first,
		openapi.UserIdentifier{Id: user.Id, Username: user.Username}, VersionCreated, ""); err != nil {
		return "", err
	}
	return string(key), userNodeCreatedTx(tx, user.Id, first)
}

// ---------- access ----------

// roleOnMapTx is userId's role on the map. Site admins act as owners.
func roleOnMapTx(tx *bolt.Tx, meta MapMeta, userId string) int {
	if userId == "" {
		return RoleNone
	}
	if !isLoweredTx(tx) && isSiteAdminTx(tx, userId) {
		return RoleOwner
	}
	return memberRoleTx(tx, meta, userId)
}

func canViewMap(meta MapMeta, role int) bool {
	return meta.Visibility == VisibilityPublic || role >= RoleViewer
}

// mapAccessError carries the HTTP status for a refused map request.
type mapAccessError struct {
	Status int
	Msg    string
}

func (e *mapAccessError) Error() string { return e.Msg }

// checkMapAccessTx allows the request when userId can see the map and has at
// least minRole (RoleNone means seeing it is enough). A map the user can't see
// is reported as not found, so private maps don't reveal that they exist.
func checkMapAccessTx(tx *bolt.Tx, mapId, userId string, minRole int) (MapMeta, int, error) {
	meta, err := getMapMetaTx(tx, mapId)
	if err != nil {
		return meta, RoleNone, &mapAccessError{404, "map not found"}
	}
	role := roleOnMapTx(tx, meta, userId)
	if !canViewMap(meta, role) {
		return meta, role, &mapAccessError{404, "map not found"}
	}
	if role < minRole {
		if userId == "" {
			return meta, role, &mapAccessError{401, "sign in to change this map"}
		}
		return meta, role, &mapAccessError{403, "you don't have permission to change this map"}
	}
	return meta, role, nil
}

// checkMapAccess is checkMapAccessTx for the older node and map API. A site
// admin changing a map uses admin power only when the request asks for it
// (see admin_power.go); the map's owner is told when they do.
func checkMapAccess(ctx context.Context, db *bolt.DB, clock Clock, mapId, userId string, minRole int) (err error) {
	var used *MapMeta
	_ = db.View(func(tx *bolt.Tx) error {
		admin := minRole > RoleNone && isSiteAdminTx(tx, userId)
		lowered := admin && !wantsAdminPower(ctx)
		if lowered {
			lowerTx(tx)
		}
		var meta MapMeta
		meta, _, err = checkMapAccessTx(tx, mapId, userId, minRole)
		if lowered {
			loweredTxs.Delete(tx)
			if err != nil {
				if _, _, e := checkMapAccessTx(tx, mapId, userId, minRole); e == nil {
					err = errAdminPower // they could, with admin power
				}
			}
		}
		if err == nil && admin && !lowered && realRoleTx(tx, meta, userId) < minRole {
			used = &meta
		}
		return nil
	})
	if used != nil {
		_ = db.Update(func(tx *bolt.Tx) error {
			return notifyAdminActionTx(tx, clock, *used, userId, "edited")
		})
	}
	return
}

// accessBody is the response body for an error from checkMapAccess.
func accessBody(err error) interface{} {
	if errors.Is(err, errAdminPower) {
		return map[string]string{"error": err.Error(), "code": "admin_power"}
	}
	return nil
}

// accessStatus is the HTTP status for an error from checkMapAccess.
func accessStatus(err error) int {
	if errors.Is(err, errAdminPower) {
		return http.StatusForbidden
	}
	var ae *mapAccessError
	if errors.As(err, &ae) {
		return ae.Status
	}
	return 500
}

// touchMap records that a map's content changed.
// Watchers hear about it (see notifyMapUpdatedTx).
func touchMap(db *bolt.DB, clock Clock, mapId, actor string) {
	_ = db.Update(func(tx *bolt.Tx) error {
		meta, err := getMapMetaTx(tx, mapId)
		if err != nil {
			return err
		}
		meta.UpdatedAt = clock.Now()
		if err := putMapMetaTx(tx, meta); err != nil {
			return err
		}
		return notifyMapUpdatedTx(tx, clock, meta, actor)
	})
}

// ---------- listing ----------

func nodeCountTx(tx *bolt.Tx, mapId string) int {
	topics := tx.Bucket([]byte(KeyTopics))
	if topics == nil {
		return 0
	}
	t := topics.Bucket([]byte(mapId))
	if t == nil || t.Bucket([]byte(KeyNodes)) == nil {
		return 0
	}
	// Stats() misses writes not yet committed, so count keys directly
	n := 0
	c := t.Bucket([]byte(KeyNodes)).Cursor()
	for k, _ := c.First(); k != nil; k, _ = c.Next() {
		n++
	}
	return n
}

func summaryTx(tx *bolt.Tx, meta MapMeta, role int) MapSummary {
	tags := meta.Tags
	if tags == nil {
		tags = []string{}
	}
	return MapSummary{
		ID:          meta.ID,
		Title:       meta.Title,
		Slug:        meta.Slug,
		Description: meta.Description,
		Tags:        tags,
		Visibility:  meta.Visibility,
		Owner:       userRefTx(tx, meta.Namespace),
		UpdatedAt:   meta.UpdatedAt,
		NodeCount:   nodeCountTx(tx, meta.ID),
		Stars:       starCountTx(tx, meta.ID),
		Forks:       publicForkCountTx(tx, meta.ID),
		MyRole:      role,
		RealRole:    role,
		AIBuilt:     meta.BuiltBy == VersionAI && meta.Visibility == VisibilityPrivate,
	}
}

// withRealRole sets s.RealRole to userId's own role on meta, apart from site-admin power.
func withRealRole(tx *bolt.Tx, s MapSummary, meta MapMeta, userId string) MapSummary {
	s.RealRole = realRoleTx(tx, meta, userId)
	return s
}

func detailTx(tx *bolt.Tx, meta MapMeta, role int, userId string) MapDetail {
	d := MapDetail{MapSummary: withRealRole(tx, summaryTx(tx, meta, role), meta, userId), Members: []MapMember{}}
	d.ForkedFrom = mapPointerTx(tx, meta.ForkedFrom, userId)
	d.ForkCount = len(forkListTx(tx, meta.ID, userId))
	d.Starred = hasStarredTx(tx, meta.ID, userId)
	d.Releases = releaseCountTx(tx, meta.ID)
	d.Watch = watchStateTx(tx, meta, userId)
	d.OpenRequests, d.RequestNodes = openRequestsByNodeTx(tx, meta.ID)
	for _, x := range listThreadsTx(tx, meta.ID, "", "") {
		if x.Status == DiscussionOpen {
			d.OpenDiscussions++
		}
	}
	for _, pr := range listPullsTx(tx, meta.ID) {
		if pr.Status == PullOpen {
			d.OpenPulls++
		}
	}
	for _, m := range listMergesTx(tx, meta.ID) {
		if m.Status == MergeOpen {
			d.OpenMerges++
		}
	}
	if meta.ForkedFrom != "" {
		if pr, ok := openPullFromTx(tx, meta.ForkedFrom, meta.ID); ok {
			d.FromPull = pr.Number
		}
		if p, err := syncPreviewTx(tx, meta, SyncBranch); err == nil {
			d.Behind = len(p.Nodes) + len(p.Edges) + len(p.Updates)
			d.BehindAll = p.AllNodes + p.AllEdges + len(p.Updates)
			d.Updates = len(p.Updates)
		}
	}
	for id, r := range meta.Roles {
		d.Members = append(d.Members, MapMember{UserRef: userRefTx(tx, id), Role: r})
	}
	sort.Slice(d.Members, func(i, j int) bool {
		if d.Members[i].Role != d.Members[j].Role {
			return d.Members[i].Role > d.Members[j].Role
		}
		return d.Members[i].Handle < d.Members[j].Handle
	})
	return d
}

// MapQuery filters a map listing. Empty fields don't filter.
type MapQuery struct {
	Text    string // matches title, description, tags and owner handle
	Tag     string
	Owner   string // handle
	Member  bool   // only maps the caller has a role on
	Starred bool   // only maps the caller starred
	Sort    string // "updated" (default), "title", "stars" or "popular" (stars, then forks, then nodes)
	Limit   int
}

func listMaps(db *bolt.DB, userId string, q MapQuery) (out []MapSummary, err error) {
	out = []MapSummary{}
	text := strings.ToLower(strings.TrimSpace(q.Text))
	tag := slugify(q.Tag, 30)
	err = db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(KeyMaps))
		if b == nil {
			return nil
		}
		starred := starredByTx(tx, userId)
		ownerId := ""
		if q.Owner != "" {
			id, ok := userIdForHandleTx(tx, q.Owner)
			if !ok {
				return nil
			}
			ownerId = id
		}
		return b.ForEach(func(_, v []byte) error {
			var meta MapMeta
			if err := json.Unmarshal(v, &meta); err != nil {
				return nil
			}
			role := roleOnMapTx(tx, meta, userId)
			if !canViewMap(meta, role) {
				return nil
			}
			if q.Member && memberRoleTx(tx, meta, userId) == RoleNone {
				return nil
			}
			if q.Starred && !starred[meta.ID] {
				return nil
			}
			if ownerId != "" && meta.Namespace != ownerId {
				return nil
			}
			if tag != "" && !containsString(meta.Tags, tag) {
				return nil
			}
			s := withRealRole(tx, summaryTx(tx, meta, role), meta, userId)
			if text != "" {
				hay := strings.ToLower(strings.Join(append([]string{s.Title, s.Description, s.Owner.Handle, s.Owner.Name}, s.Tags...), " "))
				if !strings.Contains(hay, text) {
					return nil
				}
			}
			out = append(out, s)
			return nil
		})
	})
	sort.SliceStable(out, func(i, j int) bool {
		if q.Sort == "title" {
			return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title)
		}
		if q.Sort == "stars" && out[i].Stars != out[j].Stars {
			return out[i].Stars > out[j].Stars
		}
		if q.Sort == "popular" {
			a, b := out[i], out[j]
			if a.Stars != b.Stars {
				return a.Stars > b.Stars
			}
			if a.Forks != b.Forks {
				return a.Forks > b.Forks
			}
			if a.NodeCount != b.NodeCount {
				return a.NodeCount > b.NodeCount
			}
		}
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	if q.Limit > 0 && len(out) > q.Limit {
		out = out[:q.Limit]
	}
	return
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ---------- changing maps ----------

// MapUpdate is the body of PATCH /api/v1/maps/{id}. Nil fields are left alone.
type MapUpdate struct {
	Title       *string   `json:"title"`
	Slug        *string   `json:"slug"`
	Description *string   `json:"description"`
	Tags        *[]string `json:"tags"`
	Visibility  *string   `json:"visibility"`
}

func updateMapTx(tx *bolt.Tx, clock Clock, meta MapMeta, u MapUpdate) (MapMeta, error) {
	if u.Title != nil {
		t := strings.TrimSpace(*u.Title)
		if t == "" {
			return meta, errors.New("a map needs a title")
		}
		if len([]rune(t)) > maxMapTitle {
			return meta, fmt.Errorf("a map's title can be at most %d characters", maxMapTitle)
		}
		meta.Title = t
	}
	if u.Description != nil {
		d := strings.TrimSpace(*u.Description)
		if len([]rune(d)) > maxMapDescription {
			return meta, fmt.Errorf("a map's description can be at most %d characters", maxMapDescription)
		}
		meta.Description = d
	}
	if u.Tags != nil {
		meta.Tags = normalizeTags(*u.Tags)
	}
	if u.Visibility != nil {
		if *u.Visibility != VisibilityPublic && *u.Visibility != VisibilityPrivate {
			return meta, errors.New("visibility must be public or private")
		}
		if *u.Visibility == VisibilityPrivate && meta.Visibility != VisibilityPrivate {
			if err := pinForksTx(tx, meta.ID); err != nil {
				return meta, err
			}
		}
		if *u.Visibility == VisibilityPublic && meta.Visibility != VisibilityPublic {
			if err := pinFollowingPrivateTx(tx, meta.ID); err != nil {
				return meta, err
			}
		}
		meta.Visibility = *u.Visibility
	}
	if u.Slug != nil {
		slug := slugify(*u.Slug, 60)
		if slug == "" {
			return meta, errors.New("the URL name can't be empty")
		}
		if slug != meta.Slug {
			if _, err := claimSlugTx(tx, meta.Namespace, slug, meta.ID, false); err != nil {
				return meta, err
			}
			if err := releaseSlugTx(tx, meta.Namespace, meta.Slug); err != nil {
				return meta, err
			}
			meta.Slug = slug
		}
	}
	meta.UpdatedAt = clock.Now()
	return meta, putMapMetaTx(tx, meta)
}

// setMemberRoleTx gives userId a role (RoleNone removes them). A map has one
// owner, its owner of record: nobody else can be made an owner (transfer the
// map instead), and the owner can't be demoted or removed.
func setMemberRoleTx(tx *bolt.Tx, meta MapMeta, userId string, role int) (MapMeta, error) {
	if role < RoleNone || role > RoleOwner {
		return meta, errors.New("unknown role")
	}
	if userId == meta.Namespace && role != RoleOwner {
		return meta, errors.New("the map's owner can't be removed or demoted; transfer the map instead")
	}
	if userId != meta.Namespace && role == RoleOwner {
		return meta, errors.New("a map has one owner; transfer the map to make someone else its owner")
	}
	if _, err := getUserRx(tx, userId); err != nil {
		return meta, errors.New("no such user")
	}
	if role == RoleNone {
		delete(meta.Roles, userId)
	} else {
		meta.Roles[userId] = role
	}
	return meta, putMapMetaTx(tx, meta)
}

// transferMapTx makes newOwner the map's owner: the map moves to
// /<their handle>/<slug>. The previous owner becomes a maintainer.
func transferMapTx(tx *bolt.Tx, clock Clock, meta MapMeta, newOwner string) (MapMeta, error) {
	if newOwner == meta.Namespace {
		return meta, nil
	}
	if _, isOrg := getOrgTx(tx, newOwner); !isOrg {
		if _, err := getUserRx(tx, newOwner); err != nil {
			return meta, errors.New("no such user")
		}
	}
	if _, err := claimSlugTx(tx, newOwner, meta.Slug, meta.ID, false); err != nil {
		if errors.Is(err, errSlugTaken) {
			return meta, errors.New("they already have a map with this URL name; rename one first")
		}
		return meta, err
	}
	if err := releaseSlugTx(tx, meta.Namespace, meta.Slug); err != nil {
		return meta, err
	}
	if meta.Namespace != "" {
		if isOrgId(meta.Namespace) {
			delete(meta.Roles, meta.Namespace)
		} else {
			meta.Roles[meta.Namespace] = RoleMaintainer
		}
	}
	meta.Namespace = newOwner
	meta.Roles[newOwner] = RoleOwner
	meta.UpdatedAt = clock.Now()
	return meta, putMapMetaTx(tx, meta)
}

func deleteMapTx(tx *bolt.Tx, meta MapMeta) error {
	if err := forgetNotSameTx(tx, meta.ID); err != nil {
		return err
	}
	if err := forgetMergesTx(tx, meta.ID); err != nil {
		return err
	}
	if err := forgetDiscussionsTx(tx, meta.ID); err != nil {
		return err
	}
	if err := forgetStarsTx(tx, meta.ID); err != nil {
		return err
	}
	if err := forgetReleasesTx(tx, meta.ID); err != nil {
		return err
	}
	if err := forgetWatchesTx(tx, meta.ID); err != nil {
		return err
	}
	if err := forgetProgressTx(tx, meta.ID); err != nil {
		return err
	}
	if err := forgetMapForksTx(tx, meta); err != nil {
		return err
	}
	if err := releaseSlugTx(tx, meta.Namespace, meta.Slug); err != nil {
		return err
	}
	if topics := tx.Bucket([]byte(KeyTopics)); topics != nil && topics.Bucket([]byte(meta.ID)) != nil {
		if err := deleteTopicTx(tx, meta.ID); err != nil {
			return err
		}
	}
	return tx.Bucket([]byte(KeyMaps)).Delete([]byte(meta.ID))
}

// ---------- migration ----------

// migrateToMaps brings an existing database up to the maps model. It is safe
// to run on every start: users without a handle get one, and every topic
// without a map record becomes a public map owned by an admin.
func migrateToMaps(db *bolt.DB) error {
	return db.Update(func(tx *bolt.Tx) error {
		for _, name := range []string{KeyMaps, KeyMapSlugs, KeyHandles, KeyUserHandles} {
			if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
				return err
			}
		}

		var admins []openapi.User
		if users := tx.Bucket([]byte(KeyUsers)); users != nil {
			var all []openapi.User
			if err := users.ForEach(func(_, v []byte) error {
				var u openapi.User
				if json.Unmarshal(v, &u) == nil && u.Id != "" {
					all = append(all, u)
				}
				return nil
			}); err != nil {
				return err
			}
			sort.Slice(all, func(i, j int) bool {
				if !all[i].CreatedAt.Equal(all[j].CreatedAt) {
					return all[i].CreatedAt.Before(all[j].CreatedAt)
				}
				return all[i].Id < all[j].Id
			})
			for _, u := range all {
				name := u.Username
				if name == "" {
					name = strings.TrimSpace(u.FirstName + " " + u.LastName)
				}
				if _, err := ensureHandleTx(tx, u.Id, name); err != nil {
					return err
				}
				if u.Role == KeyAdmin {
					admins = append(admins, u)
				}
			}
		}

		topics := tx.Bucket([]byte(KeyTopics))
		if topics == nil {
			return nil
		}
		maps := tx.Bucket([]byte(KeyMaps))
		var missing []string
		if err := topics.ForEachBucket(func(k []byte) error {
			if maps.Get(k) == nil {
				missing = append(missing, string(k))
			}
			return nil
		}); err != nil {
			return err
		}
		if err := singleOwnerTx(tx); err != nil {
			return err
		}
		if err := migrateVersionsTx(tx); err != nil {
			return err
		}
		for _, mapId := range missing {
			created, creator := firstNodeTx(topics.Bucket([]byte(mapId)))
			meta := MapMeta{
				ID:         mapId,
				Title:      mapId,
				Visibility: VisibilityPublic,
				Roles:      map[string]int{},
				CreatedAt:  created,
				UpdatedAt:  created,
			}
			creatorIsAdmin := false
			for _, a := range admins {
				if a.Id == creator {
					creatorIsAdmin = true
				}
			}
			switch {
			case creatorIsAdmin:
				// the admin who started the map owns it
				meta.Namespace = creator
			case len(admins) > 0:
				meta.Namespace = admins[0].Id
			case creator != "":
				meta.Namespace = creator
			}
			// Only the owner of record gets an explicit role. Other site admins
			// already act as owners, and an explicit role would outlive their
			// admin status.
			if meta.Namespace != "" {
				meta.Roles[meta.Namespace] = RoleOwner
			}
			slug, err := claimSlugTx(tx, meta.Namespace, slugify(mapId, 60), mapId, true)
			if err != nil {
				return err
			}
			meta.Slug = slug
			if err := putMapMetaTx(tx, meta); err != nil {
				return err
			}
		}
		return nil
	})
}

// singleOwnerTx brings maps made when a map could have several owners down to
// one: every owner other than the owner of record becomes a maintainer.
func singleOwnerTx(tx *bolt.Tx) error {
	maps := tx.Bucket([]byte(KeyMaps))
	var fixed []MapMeta
	if err := maps.ForEach(func(k, v []byte) error {
		var meta MapMeta
		if err := json.Unmarshal(v, &meta); err != nil {
			return err
		}
		changed := false
		for id, role := range meta.Roles {
			if role == RoleOwner && id != meta.Namespace {
				meta.Roles[id] = RoleMaintainer
				changed = true
			}
		}
		if changed {
			fixed = append(fixed, meta)
		}
		return nil
	}); err != nil {
		return err
	}
	for _, meta := range fixed {
		if err := putMapMetaTx(tx, meta); err != nil {
			return err
		}
	}
	return nil
}

// firstNodeTx returns when a topic's earliest node was made, and by whom.
func firstNodeTx(topic *bolt.Bucket) (time.Time, string) {
	if topic == nil || topic.Bucket([]byte(KeyNodes)) == nil {
		return time.Time{}, ""
	}
	k, v := topic.Bucket([]byte(KeyNodes)).Cursor().First()
	var t time.Time
	if k == nil || t.UnmarshalText(k) != nil {
		return time.Time{}, ""
	}
	var n openapi.NodeData
	_ = json.Unmarshal(v, &n)
	return t, n.CreatedBy.Id
}

// deleteMap removes a map: its record, URL name, nodes and edges.
func deleteMap(db *bolt.DB, mapId string) error {
	return db.Update(func(tx *bolt.Tx) error {
		meta, err := getMapMetaTx(tx, mapId)
		if err != nil {
			return err
		}
		return deleteMapTx(tx, meta)
	})
}

// publicForkCountTx counts mapId's forks that anyone can see.
func publicForkCountTx(tx *bolt.Tx, mapId string) int {
	n := 0
	for _, id := range forksOfTx(tx, mapId) {
		if meta, err := getMapMetaTx(tx, id); err == nil && meta.Visibility == VisibilityPublic {
			n++
		}
	}
	return n
}
