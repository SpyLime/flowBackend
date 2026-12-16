package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// fakeYouTube answers video checks without the network: ids starting "missing"
// don't exist, "offline" can't be checked, anything else is "Video <id>".
func fakeYouTube(t *testing.T) {
	old := videoLookup
	videoLookup = func(stored string) videoCheck {
		id := strings.SplitN(stored, "?", 2)[0]
		switch {
		case strings.HasPrefix(id, "missing"):
			return videoCheck{Found: false}
		case strings.HasPrefix(id, "offline"):
			return videoCheck{Err: errors.New("no network")}
		}
		return videoCheck{Found: true, Title: "Video " + id}
	}
	videoCache.Lock()
	videoCache.m = map[string]cachedCheck{}
	videoCache.Unlock()
	t.Cleanup(func() { videoLookup = old })
}

const guardDoc = "Here's your map!\n```json\n" + `{
  "title": "Closed Guard",
  "description": "Attacks from closed guard",
  "tags": ["BJJ", "guard"],
  "nodes": [
    {"key": "guard", "title": "Closed guard", "description": "Legs locked around them",
     "videos": ["https://www.youtube.com/watch?v=abcdefghijk&t=90", "https://youtu.be/missing0001", "https://vimeo.com/1"]},
    {"key": "armbar", "title": "Armbar", "parents": ["guard"], "videos": ["youtu.be/abcdefghijk?t=1m30s"]},
    {"key": "triangle", "title": "Triangle", "parents": ["guard"]},
    {"key": "finish", "title": "Finishing", "parents": ["armbar", "triangle"], "videos": ["https://youtube.com/shorts/offline0001"]}
  ]
}` + "\n```\nEnjoy."

func TestStoredYouTubeLink(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ":          "dQw4w9WgXcQ",
		"https://youtu.be/dQw4w9WgXcQ?t=90":                    "dQw4w9WgXcQ?start=90",
		"youtu.be/dQw4w9WgXcQ?t=1m30s":                         "dQw4w9WgXcQ?start=90",
		"https://m.youtube.com/shorts/dQw4w9WgXcQ":             "dQw4w9WgXcQ",
		"https://www.youtube.com/embed/dQw4w9WgXcQ?start=5":    "dQw4w9WgXcQ?start=5",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ#t=1h2m3s": "dQw4w9WgXcQ?start=3723",
		"https://youtube.com/clip/UgkxbG8R2t72qb0l7FWcaBW9r":   "https://youtube.com/clip/UgkxbG8R2t72qb0l7FWcaBW9r",
	} {
		got, ok := storedYouTubeLink(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
	for _, bad := range []string{"https://vimeo.com/1", "https://youtube.com/watch?v=short", "not a link", "https://youtube.com/@channel"} {
		_, ok := storedYouTubeLink(bad)
		assert.False(t, ok, bad)
	}
}

func TestImportPreview(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "import-preview")
	path := "/api/v1/import/preview"
	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPost, path, "", ImportRequest{Text: guardDoc}, nil))

	var p ImportPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, path, "google_alice", ImportRequest{Text: guardDoc}, &p))
	assert.Empty(t, p.Errors)
	assert.Equal(t, "Closed Guard", p.Title)
	assert.Equal(t, []string{"bjj", "guard"}, p.Tags)
	require.Len(t, p.Nodes, 4)
	assert.Equal(t, "finish", p.Nodes[3].Key, "parents come first")
	assert.Equal(t, 5, p.Links, "guard under the start, two under guard, two into finish")
	assert.Equal(t, 3, p.Videos, "watch link, armbar's link, and the one that couldn't be checked")
	assert.Equal(t, 2, p.Dropped, "the missing video and the vimeo link")
	g := p.Nodes[0].Videos
	assert.Equal(t, "abcdefghijk?start=90", g[0].Stored)
	assert.Equal(t, "Video abcdefghijk", g[0].Title)
	assert.False(t, g[1].OK)
	assert.Contains(t, g[1].Note, "no video")
	assert.False(t, g[2].OK)
	assert.Contains(t, g[2].Note, "not a YouTube")
	assert.True(t, p.Nodes[3].Videos[0].OK)
	assert.Contains(t, p.Nodes[3].Videos[0].Note, "couldn't reach")
	assert.Len(t, p.Warnings, 2)

	// mistakes come back as errors
	for doc, want := range map[string]string{
		`{"title":"x","nodes":[{"key":"a","title":"A","parents":["b"]}]}`:                                         "isn't a node",
		`{"title":"x","nodes":[{"key":"a","title":"A"},{"key":"a","title":"B"}]}`:                                 "more than one node",
		`{"title":"x","nodes":[{"key":"a","title":"A","parents":["b"]},{"key":"b","title":"B","parents":["a"]}]}`: "loop",
		`{"title":"x","nodes":[{"key":"a"}]}`:                                                                     "no title",
		`{"nodes":[{"key":"a","title":"A"}]}`:                                                                     "needs a title",
		`{"title":"x","nodes":[]}`:                                                                                "no nodes",
	} {
		var bad ImportPreview
		require.Equal(t, http.StatusOK, f.do(http.MethodPost, path, "google_alice", ImportRequest{Text: doc}, &bad), doc)
		require.NotEmpty(t, bad.Errors, doc)
		assert.Contains(t, bad.Errors[0].Message, want, doc)
	}
	code, e := f.doErr(http.MethodPost, path, "google_alice", ImportRequest{Text: "no json here"})
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, e["error"], "couldn't find")
	code, e = f.doErr(http.MethodPost, path, "google_alice", ImportRequest{Text: "{\n\"title\": \"x\",\n\"nodes\": [,]\n}"})
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, e["error"], "line 3")

	// adding to a map doesn't need a title
	var into ImportPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, path+"?into=x", "google_alice",
		ImportRequest{Text: `{"nodes":[{"key":"a","title":"A"}]}`}, &into))
	assert.Empty(t, into.Errors)
}

func mapGraph(t *testing.T, db *bolt.DB, mapId string) (nodes map[string]openapi.NodeData, edges [][2]string) {
	nodes = map[string]openapi.NodeData{}
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		topic := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(mapId))
		topic.Bucket([]byte(KeyNodes)).ForEach(func(k, v []byte) error {
			var n openapi.NodeData
			require.NoError(t, json.Unmarshal(v, &n))
			nodes[string(k)] = n
			return nil
		})
		return topic.Bucket([]byte(KeyEdges)).ForEach(func(k, v []byte) error {
			var e openapi.Edge
			require.NoError(t, json.Unmarshal(v, &e))
			edges = append(edges, [2]string{nodes[e.Source.Format("2006-01-02T15:04:05.999999999Z07:00")].Title,
				nodes[e.Target.Format("2006-01-02T15:04:05.999999999Z07:00")].Title})
			return nil
		})
	}))
	return
}

func TestImportNewMap(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "import-new")

	var res ImportResult
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/import", "google_alice", ImportRequest{Text: guardDoc}, &res))
	assert.Equal(t, "Closed Guard", res.Map.Title)
	assert.Equal(t, VisibilityPrivate, res.Map.Visibility, "AI-built maps start private")
	assert.Equal(t, 4, res.Nodes)
	assert.Equal(t, 5, res.Links)
	assert.Equal(t, 3, res.Videos)
	assert.Len(t, res.Dropped, 2)

	nodes, edges := mapGraph(t, f.db, res.Map.ID)
	assert.Len(t, nodes, 5, "the starting node plus four")
	assert.ElementsMatch(t, [][2]string{
		{"Closed Guard", "Closed guard"}, {"Closed guard", "Armbar"}, {"Closed guard", "Triangle"},
		{"Armbar", "Finishing"}, {"Triangle", "Finishing"},
	}, edges)
	for key, n := range nodes {
		if n.Title == "Closed guard" {
			assert.Equal(t, "Legs locked around them", n.Description)
			require.Len(t, n.YoutubeLinks, 1)
			assert.Equal(t, "abcdefghijk?start=90", n.YoutubeLinks[0].Link)
			assert.Equal(t, "google_alice", n.YoutubeLinks[0].AddedBy.Id)
			require.NoError(t, f.db.View(func(tx *bolt.Tx) error {
				vs, err := nodeVersionsTx(tx, key)
				require.NoError(t, err)
				require.Len(t, vs, 1)
				assert.Equal(t, VersionAI, vs[0].Kind)
				assert.Equal(t, []string{"abcdefghijk?start=90"}, vs[0].Links)
				return nil
			}))
		}
	}

	// only the owner sees it
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/"+res.Map.ID, "google_bob", nil, nil))

	// a document with errors saves nothing
	code, bad := f.doErr(http.MethodPost, "/api/v1/import", "google_alice",
		ImportRequest{Text: `{"title":"x","nodes":[{"key":"a","title":"A","parents":["zz"]}]}`})
	assert.Equal(t, http.StatusBadRequest, code)
	assert.NotNil(t, bad["preview"])
}

func TestImportIntoMap(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "import-into")
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Guard"}, &m))
	nodes, _ := mapGraph(t, f.db, m.ID)
	require.Len(t, nodes, 1)
	var start string
	for k := range nodes {
		start = k
	}
	doc := ImportRequest{Text: `{"nodes":[{"key":"a","title":"Sweep"},{"key":"b","title":"Hip bump","parents":["a"]}]}`}
	path := "/api/v1/maps/" + m.ID + "/import"

	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPost, path, "", doc, nil))
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPost, path, "google_bob", doc, nil), "bob can't edit alice's map")

	var res ImportResult
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, path, "google_alice", doc, &res))
	assert.Equal(t, 2, res.Nodes)
	_, edges := mapGraph(t, f.db, m.ID)
	assert.ElementsMatch(t, [][2]string{{"Guard", "Sweep"}, {"Sweep", "Hip bump"}}, edges)

	// under a chosen node
	var sweep string
	nodes, _ = mapGraph(t, f.db, m.ID)
	for k, n := range nodes {
		if n.Title == "Sweep" {
			sweep = k
		}
	}
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, path, "google_alice",
		ImportRequest{Under: sweep, Text: `{"nodes":[{"key":"s","title":"Scissor sweep"}]}`}, &res))
	_, edges = mapGraph(t, f.db, m.ID)
	assert.Contains(t, edges, [2]string{"Sweep", "Scissor sweep"})

	code, e := f.doErr(http.MethodPost, path, "google_alice",
		ImportRequest{Under: "2001-01-01T00:00:00Z", Text: `{"nodes":[{"key":"s","title":"X"}]}`})
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, e["error"], "isn't on this map")
	_ = start
}

func TestImportLimits(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "import-limits")
	var big strings.Builder
	big.WriteString(`{"title":"Big","nodes":[`)
	for i := 0; i <= maxImportNodes; i++ {
		if i > 0 {
			big.WriteString(",")
		}
		big.WriteString(`{"key":"k` + strings.Repeat("x", i%5) + string(rune('a'+i%26)) + `-` + itoa(i) + `","title":"N"}`)
	}
	big.WriteString(`]}`)
	var p ImportPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/import/preview", "google_alice", ImportRequest{Text: big.String()}, &p))
	require.NotEmpty(t, p.Errors)
	assert.Contains(t, p.Errors[0].Message, "at most")

	small := ImportRequest{Text: `{"title":"Small","nodes":[{"key":"a","title":"A"}]}`}
	for i := 0; i < rateAIMap.Max; i++ {
		require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/import", "google_bob", small, nil))
	}
	assert.Equal(t, http.StatusTooManyRequests, f.do(http.MethodPost, "/api/v1/import", "google_bob", small, nil))
}

// doErr is do for a request expected to fail: it returns the error body too.
func (f *mapsFixture) doErr(method, path, userId string, body interface{}) (int, map[string]interface{}) {
	var buf bytes.Buffer
	require.NoError(f.t, json.NewEncoder(&buf).Encode(body))
	f.clock.Tick()
	req := httptest.NewRequest(method, path, &buf)
	jwt, err := createUserToken(token.User{ID: userId, Name: userId}, f.secret)
	require.NoError(f.t, err)
	req.AddCookie(&http.Cookie{Name: "flow_jwt", Value: jwt})
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	out := map[string]interface{}{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

func TestImportReuse(t *testing.T) {
	fakeYouTube(t)
	f := newMapsFixture(t, "import-reuse")
	titled := func(mapId, title string) []string {
		nodes, _ := mapGraph(t, f.db, mapId)
		var ids []string
		for k, n := range nodes {
			if n.Title == title {
				ids = append(ids, k)
			}
		}
		return ids
	}

	// bob has a public armbar, and a private triangle alice can't see
	var pub, priv MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob",
		NewMapRequest{Title: "Bob BJJ", Visibility: VisibilityPublic}, &pub))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+pub.ID+"/import", "google_bob",
		ImportRequest{Text: `{"nodes":[{"key":"a","title":"Armbar","description":"Bob's armbar"}]}`}, nil))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_bob", NewMapRequest{Title: "Secret", Visibility: VisibilityPrivate}, &priv))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+priv.ID+"/import", "google_bob",
		ImportRequest{Text: `{"nodes":[{"key":"t","title":"Triangle"}]}`}, nil))
	bobArmbar := titled(pub.ID, "Armbar")
	require.Len(t, bobArmbar, 1)

	doc := `{"title":"Alice guard","nodes":[{"key":"g","title":"Closed guard"},
		{"key":"a","title":"  ARMBAR ","description":"AI words","videos":["https://youtu.be/abcdefghijk"],"parents":["g"]},
		{"key":"t","title":"Triangle","parents":["g"]},{"key":"f","title":"Finish","parents":["a"]}]}`

	var p ImportPreview
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/import/preview", "google_alice", ImportRequest{Text: doc}, &p))
	assert.Equal(t, 1, p.Shared)
	for _, n := range p.Nodes {
		if n.Key == "a" {
			require.NotNil(t, n.Shared)
			assert.Equal(t, bobArmbar[0], n.Shared.NodeID)
			assert.Equal(t, pub.ID, n.Shared.From.ID)
			assert.False(t, n.Shared.Here)
		} else {
			assert.Nil(t, n.Shared, n.Key)
		}
	}

	// reuse: bob's armbar comes in shared and synced, the AI's version of it is dropped
	var res ImportResult
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/import", "google_alice",
		ImportRequest{Text: doc, Reuse: true}, &res))
	assert.Equal(t, 3, res.Nodes)
	assert.Equal(t, 1, res.Shared)
	assert.Equal(t, 0, res.Videos)
	mine := res.Map.ID
	nodes, edges := mapGraph(t, f.db, mine)
	assert.Equal(t, "Bob's armbar", nodes[bobArmbar[0]].Description)
	assert.ElementsMatch(t, [][2]string{{"Alice guard", "Closed guard"}, {"Closed guard", "Armbar"},
		{"Closed guard", "Triangle"}, {"Armbar", "Finish"}}, edges)
	require.NoError(t, f.db.View(func(tx *bolt.Tx) error {
		e, ok := forkEntryTx(tx, mine, bobArmbar[0])
		assert.True(t, ok)
		assert.True(t, e.Follow, "kept in sync until edited")
		assert.Equal(t, pub.ID, e.Upstream)
		return nil
	}))

	// adding to that map: the armbar already there is used, not a second one
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+mine+"/import", "google_alice",
		ImportRequest{Reuse: true, Text: `{"nodes":[{"key":"a","title":"armbar"},{"key":"w","title":"Wrist grip","parents":["a"]}]}`}, &res))
	assert.Equal(t, 1, res.Nodes)
	assert.Equal(t, 1, res.Shared)
	assert.Len(t, titled(mine, "Armbar"), 1)
	_, edges = mapGraph(t, f.db, mine)
	assert.Contains(t, edges, [2]string{"Armbar", "Wrist grip"})
	assert.Len(t, edges, 5)

	// all new: nothing shared
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/import", "google_alice", ImportRequest{Text: doc}, &res))
	assert.Equal(t, 4, res.Nodes)
	assert.Equal(t, 0, res.Shared)
	ids := titled(res.Map.ID, "ARMBAR")
	require.Len(t, ids, 1)
	assert.NotEqual(t, bobArmbar[0], ids[0])
}
