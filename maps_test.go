package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// mapsFixture is a server with three users: a site admin, alice and bob.
type mapsFixture struct {
	t      *testing.T
	db     *bolt.DB
	clock  *TestClock
	secret string
	srv    http.Handler
}

func newMapsFixture(t *testing.T, name string) *mapsFixture {
	db, teardown := OpenTestDB("-maps-" + name)
	t.Cleanup(teardown)
	InitDB(db, &TestClock{})
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(KeyUsers))
		for _, u := range []openapi.User{
			{Id: "google_admin", Username: "Site Admin", Role: KeyAdmin},
			{Id: "google_alice", Username: "Alice Smith"},
			{Id: "google_bob", Username: "Bob"},
		} {
			data, _ := json.Marshal(u)
			if err := b.Put([]byte(u.Id), data); err != nil {
				return err
			}
		}
		return nil
	}))
	require.NoError(t, migrateToMaps(db))

	config := ServerConfig{SecretKey: "test-secret", ServerPort: 8080}
	config.Providers.Google = ProviderConfig{Enabled: true, ClientID: "cid", ClientSecret: "csecret"}
	clock := &TestClock{}
	return &mapsFixture{t: t, db: db, clock: clock, secret: config.SecretKey, srv: newServer(db, clock, config)}
}

// do sends a request as userId ("" for anonymous) and decodes a JSON reply into out.
func (f *mapsFixture) do(method, path, userId string, body interface{}, out interface{}) int {
	var buf bytes.Buffer
	if body != nil {
		require.NoError(f.t, json.NewEncoder(&buf).Encode(body))
	}
	f.clock.Tick() // node ids are timestamps, so keep them apart
	req := httptest.NewRequest(method, path, &buf)
	if userId != "" {
		jwt, err := createUserToken(token.User{ID: userId, Name: userId}, f.secret)
		require.NoError(f.t, err)
		req.AddCookie(&http.Cookie{Name: "flow_jwt", Value: jwt})
	}
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if out != nil && rec.Code < 300 {
		require.NoError(f.t, json.Unmarshal(rec.Body.Bytes(), out), rec.Body.String())
	}
	return rec.Code
}

func TestHandles(t *testing.T) {
	f := newMapsFixture(t, "handles")
	_ = f.db.View(func(tx *bolt.Tx) error {
		assert.Equal(t, "user-2", handleOfTx(tx, "google_admin"), "site-admin is reserved for the metrics page")
		assert.Equal(t, "alice-smith", handleOfTx(tx, "google_alice"))
		assert.Equal(t, "bob", handleOfTx(tx, "google_bob"))
		return nil
	})

	var me UserRef
	assert.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/me/handle", "google_alice", map[string]string{"handle": "Alice"}, &me))
	assert.Equal(t, "alice", me.Handle)
	assert.Equal(t, http.StatusConflict, f.do(http.MethodPut, "/api/v1/me/handle", "google_bob", map[string]string{"handle": "alice"}, nil))
	for _, bad := range []string{"a", "explore", "-bob", "bob--x", "has space", "trailing-"} {
		assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, "/api/v1/me/handle", "google_bob", map[string]string{"handle": bad}, nil), bad)
	}
	// old links follow the change, through more than one
	var moved map[string]string
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/alice-smith/moved", "", nil, &moved))
	assert.Equal(t, "alice", moved["handle"])
	assert.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/me/handle", "google_alice", map[string]string{"handle": "alice-s"}, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/Alice-Smith/moved", "", nil, &moved))
	assert.Equal(t, "alice-s", moved["handle"])
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/handles/alice-s/moved", "", nil, nil), "current handles haven't moved")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/handles/nobody-ever/moved", "", nil, nil))
	// the old handle is free again
	assert.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/me/handle", "google_bob", map[string]string{"handle": "alice-smith"}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/handles/alice-smith/moved", "", nil, nil), "taken again: it's bob's now")
	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPut, "/api/v1/me/handle", "", map[string]string{"handle": "nobody"}, nil))
}

func TestCreateFindAndSearchMaps(t *testing.T) {
	f := newMapsFixture(t, "create")

	var guard MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice",
		NewMapRequest{Title: "Closed Guard", Description: "Sweeps and subs", Tags: []string{"BJJ", "Guard", "bjj"}}, &guard))
	assert.Equal(t, "closed-guard", guard.Slug)
	assert.Equal(t, []string{"bjj", "guard"}, guard.Tags)
	_ = f.db.View(func(tx *bolt.Tx) error {
		first, err := firstNodeDataTx(tx, guard.ID)
		require.NoError(t, err)
		assert.Equal(t, "Closed Guard", first.Title, "the first node is named after the map")
		return nil
	})
	assert.Equal(t, VisibilityPublic, guard.Visibility)
	assert.Equal(t, "alice-smith", guard.Owner.Handle)
	assert.Equal(t, RoleOwner, guard.MyRole)
	assert.Equal(t, 1, guard.NodeCount, "a new map starts with one node")
	require.Len(t, guard.Members, 1)

	// same title again gets the next free URL name
	var again MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Closed guard"}, &again))
	assert.Equal(t, "closed-guard-2", again.Slug)
	// asking for a taken URL name explicitly is a conflict
	assert.Equal(t, http.StatusConflict, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "X", Slug: "closed-guard"}, nil))

	var secret MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob",
		NewMapRequest{Title: "Secret Leg Locks", Tags: []string{"bjj"}, Visibility: VisibilityPrivate}, &secret))

	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPost, "/api/v1/maps", "", NewMapRequest{Title: "Anon"}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: " "}, nil))

	// resolve by URL
	var found MapDetail
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/alice-smith/maps/closed-guard", "", nil, &found))
	assert.Equal(t, guard.ID, found.ID)
	assert.Equal(t, RoleNone, found.MyRole)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/handles/bob/maps/secret-leg-locks", "", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/handles/bob/maps/secret-leg-locks", "google_alice", nil, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/bob/maps/secret-leg-locks", "google_bob", nil, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/bob/maps/secret-leg-locks", "google_admin", nil, nil))

	titles := func(userId, query string) []string {
		var list []MapSummary
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps"+query, userId, nil, &list))
		out := []string{}
		for _, m := range list {
			out = append(out, m.Title)
		}
		return out
	}
	assert.ElementsMatch(t, []string{"Closed Guard", "Closed guard"}, titles("", ""), "anonymous sees public maps only")
	assert.ElementsMatch(t, []string{"Closed Guard", "Closed guard", "Secret Leg Locks"}, titles("google_bob", ""))
	assert.ElementsMatch(t, []string{"Closed Guard"}, titles("", "?q=sweeps"))
	assert.ElementsMatch(t, []string{"Closed Guard"}, titles("", "?tag=guard"))
	assert.ElementsMatch(t, []string{"Secret Leg Locks"}, titles("google_bob", "?tag=bjj&owner=bob"))
	assert.ElementsMatch(t, []string{"Secret Leg Locks"}, titles("google_bob", "?member=me"))
	assert.Empty(t, titles("", "?owner=nobody"))

	var profile struct {
		User UserRef      `json:"user"`
		Maps []MapSummary `json:"maps"`
	}
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/bob", "", nil, &profile))
	assert.Equal(t, "google_bob", profile.User.ID)
	assert.Empty(t, profile.Maps, "a private map isn't listed for strangers")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/handles/nobody", "", nil, nil))
}

func TestMapSettingsAndMembers(t *testing.T) {
	f := newMapsFixture(t, "members")
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Half Guard"}, &m))
	path := "/api/v1/maps/" + m.ID

	// only owners change settings
	newTitle, private := "Deep Half", VisibilityPrivate
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPatch, path, "google_bob", MapUpdate{Title: &newTitle}, nil))
	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPatch, path, "", MapUpdate{Title: &newTitle}, nil))
	slug := "deep-half"
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, path, "google_alice", MapUpdate{Title: &newTitle, Slug: &slug, Visibility: &private}, &m))
	assert.Equal(t, "Deep Half", m.Title)
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/alice-smith/maps/deep-half", "google_alice", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/handles/alice-smith/maps/half-guard", "google_alice", nil, nil), "old URL name is released")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, path, "google_bob", nil, nil), "now private")

	// add bob as a viewer, then an editor
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPut, path+"/members/bob", "google_bob", map[string]int{"role": RoleEditor}, nil), "a private map stays hidden")
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, path+"/members/bob", "google_alice", map[string]int{"role": RoleViewer}, &m))
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, path, "google_bob", nil, nil), "viewers can see a private map")
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, path+"/members/bob", "google_alice", map[string]int{"role": 9}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, path+"/members/bob", "google_alice", map[string]int{"role": RoleOwner}, nil), "a map has one owner")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPut, path+"/members/nobody", "google_alice", map[string]int{"role": RoleEditor}, nil))

	// the owner of record can't be demoted or removed
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, path+"/members/alice-smith", "google_alice", map[string]int{"role": RoleEditor}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodDelete, path+"/members/alice-smith", "google_alice", nil, nil))

	// members can leave; non-owners can't remove others
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodDelete, path+"/members/alice-smith", "google_bob", nil, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodDelete, path+"/members/bob", "google_bob", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, path, "google_bob", nil, nil))

	// delete
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodDelete, path, "google_bob", nil, nil))
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, path, "google_alice", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, path, "google_alice", nil, nil))
	_ = f.db.View(func(tx *bolt.Tx) error {
		assert.Nil(t, tx.Bucket([]byte(KeyTopics)).Bucket([]byte(m.ID)), "nodes are gone")
		return nil
	})
	// the URL name can be used again
	assert.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "x", Slug: "deep-half"}, nil))
}

func TestMapRolesGateContent(t *testing.T) {
	f := newMapsFixture(t, "gate")
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Mount"}, &m))
	var mapData openapi.MapData
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/map/"+m.ID, "", nil, &mapData))
	root := mapData.Nodes[0].Id

	addNode := func(userId string) int {
		return f.do(http.MethodPost, "/api/v1/node", userId, openapi.NodeData{Id: root, Topic: m.ID, Title: "Armbar"}, nil)
	}
	assert.Equal(t, http.StatusUnauthorized, addNode(""))
	assert.Equal(t, http.StatusForbidden, addNode("google_bob"), "strangers can't edit a public map")

	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+m.ID+"/members/bob", "google_alice", map[string]int{"role": RoleEditor}, nil))
	var added, other openapi.ResponsePostNode
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/node", "google_bob", openapi.NodeData{Id: root, Topic: m.ID, Title: "Armbar"}, &added))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/node", "google_bob", openapi.NodeData{Id: root, Topic: m.ID, Title: "Triangle"}, &other))

	a, b := added.TargetId, other.TargetId
	edge := openapi.Edge{Id: a.Format(time.RFC3339Nano) + "-" + b.Format(time.RFC3339Nano), Source: a, Target: b}
	assert.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/map/"+m.ID+"/edge", "google_bob", edge, nil))

	nodePath := "/api/v1/node?nodeId=" + a.Format(time.RFC3339Nano) + "&tid=" + m.ID
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodDelete, nodePath, "google_bob", nil, nil), "editors can't delete nodes")
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+m.ID+"/members/bob", "google_alice", map[string]int{"role": RoleMaintainer}, nil))
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, nodePath, "google_bob", nil, nil))

	// private maps hide their content from strangers but not members or site admins
	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+m.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/map/"+m.ID, "", nil, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/map/"+m.ID, "google_bob", nil, nil))
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/map/"+m.ID, "google_admin", nil, nil))
	rootPath := "/api/v1/node?nodeId=" + root.Format(time.RFC3339Nano) + "&tid=" + m.ID
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, rootPath, "", nil, nil))
	var topics []openapi.GetTopics200ResponseInner
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/topic", "", nil, &topics))
	assert.Empty(t, topics, "the legacy topic list hides private maps")
}

func TestMigrateTopicsToMaps(t *testing.T) {
	db, teardown := OpenTestDB("-migrate")
	defer teardown()
	clock := &TestClock{}
	InitDB(db, clock)
	users, topics, _, err := CreateTestData(db, clock, 2, 2, 1)
	require.NoError(t, err)
	// make data that looks like it predates maps: drop the map records CreateTestData made
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		for _, name := range []string{KeyMaps, KeyMapSlugs, KeyHandles, KeyUserHandles} {
			_ = tx.DeleteBucket([]byte(name))
		}
		return nil
	}))
	// test users are all site admins; make users[1] the only one
	require.NoError(t, UpdateUserRoleAndReputation(db, users[0], false, 0))

	require.NoError(t, migrateToMaps(db))
	require.NoError(t, migrateToMaps(db), "running twice is harmless")

	_ = db.View(func(tx *bolt.Tx) error {
		for _, topic := range topics {
			meta, err := getMapMetaTx(tx, topic)
			require.NoError(t, err, topic)
			assert.Equal(t, topic, meta.Title)
			assert.Equal(t, VisibilityPublic, meta.Visibility)
			assert.Equal(t, users[1], meta.Namespace, "the site admin owns migrated maps")
			assert.Equal(t, RoleOwner, meta.Roles[users[1]])
			assert.NotEmpty(t, meta.Slug)
			assert.Empty(t, meta.Tags, "no made-up tags; owners add real topics")
		}
		for _, u := range users {
			assert.NotEmpty(t, handleOfTx(tx, u), "every user gets a handle")
		}
		return nil
	})
}

func TestMigrationGivesMapsToTheAdminWhoStartedThem(t *testing.T) {
	db, teardown := OpenTestDB("-migrate-creator")
	defer teardown()
	clock := &TestClock{}
	InitDB(db, clock)
	_, topics, _, err := CreateTestData(db, clock, 2, 2, 1)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		for _, name := range []string{KeyMaps, KeyMapSlugs, KeyHandles, KeyUserHandles} {
			_ = tx.DeleteBucket([]byte(name))
		}
		return nil
	}))
	require.NoError(t, migrateToMaps(db))

	_ = db.View(func(tx *bolt.Tx) error {
		for _, topic := range topics {
			_, creator := firstNodeTx(tx.Bucket([]byte(KeyTopics)).Bucket([]byte(topic)))
			require.NotEmpty(t, creator)
			meta, err := getMapMetaTx(tx, topic)
			require.NoError(t, err)
			assert.Equal(t, creator, meta.Namespace, "every test user is an admin, so the one who made the first node owns it")
			assert.Len(t, meta.Roles, 1, "other admins get no explicit role; their site role covers them")
		}
		return nil
	})
}

func TestTransferMap(t *testing.T) {
	f := newMapsFixture(t, "transfer")
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Half Guard"}, &m))
	path := "/api/v1/maps/" + m.ID + "/transfer"

	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, path, "google_bob", map[string]string{"handle": "bob"}, nil), "only owners transfer")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPost, path, "google_alice", map[string]string{"handle": "nobody"}, nil))

	require.Equal(t, http.StatusOK, f.do(http.MethodPost, path, "google_alice", map[string]string{"handle": "bob"}, &m))
	assert.Equal(t, "bob", m.Owner.Handle)
	assert.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/handles/bob/maps/half-guard", "", nil, nil), "new URL works")
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/handles/alice-smith/maps/half-guard", "", nil, nil), "old URL is released")
	assert.Equal(t, RoleMaintainer, m.MyRole, "the previous owner becomes a maintainer")
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPatch, "/api/v1/maps/"+m.ID, "google_alice", MapUpdate{}, nil), "and can't change settings any more")

	// bob can't take a second map with the same URL name
	var other MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Half Guard"}, &other))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/maps/"+other.ID+"/transfer", "google_alice", map[string]string{"handle": "bob"}, nil))
}

func TestMigrationLeavesOneOwnerPerMap(t *testing.T) {
	f := newMapsFixture(t, "one-owner")
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Half Guard"}, &m))
	// a map from before single ownership: bob is an owner too
	require.NoError(t, f.db.Update(func(tx *bolt.Tx) error {
		meta, err := getMapMetaTx(tx, m.ID)
		if err != nil {
			return err
		}
		meta.Roles["google_bob"] = RoleOwner
		return putMapMetaTx(tx, meta)
	}))
	require.NoError(t, migrateToMaps(f.db))
	_ = f.db.View(func(tx *bolt.Tx) error {
		meta, err := getMapMetaTx(tx, m.ID)
		require.NoError(t, err)
		assert.Equal(t, RoleOwner, meta.Roles["google_alice"])
		assert.Equal(t, RoleMaintainer, meta.Roles["google_bob"])
		return nil
	})
}
