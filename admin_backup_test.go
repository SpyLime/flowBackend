package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestAdminBackupRequiresAdmin(t *testing.T) {
	db, teardown := OpenTestDB("-backup")
	defer teardown()

	const secret = "test-secret"
	config := ServerConfig{SecretKey: secret, ServerPort: 8080}
	config.Providers.Google = ProviderConfig{Enabled: true, ClientID: "cid", ClientSecret: "csecret"}
	InitDB(db, &TestClock{})

	putUser := func(id string, role int32) {
		require.NoError(t, db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists([]byte(KeyUsers))
			if err != nil {
				return err
			}
			data, err := json.Marshal(openapi.User{Id: id, Username: id, Role: role})
			if err != nil {
				return err
			}
			return b.Put([]byte(id), data)
		}))
	}
	putUser("google_admin", KeyAdmin)
	putUser("google_member", KeyUser)

	srv := newServer(db, &TestClock{}, config)

	get := func(setup func(r *http.Request)) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/admin/backup", nil)
		if setup != nil {
			setup(req)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}
	withToken := func(id string) func(r *http.Request) {
		jwt, err := createUserToken(token.User{ID: id, Name: id}, secret)
		require.NoError(t, err)
		return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "flow_jwt", Value: jwt}) }
	}

	t.Run("anonymous", func(t *testing.T) {
		rec := get(nil)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Empty(t, rec.Header().Get("Content-Disposition"))
	})
	t.Run("signed-in non-admin", func(t *testing.T) {
		rec := get(withToken("google_member"))
		assert.Equal(t, http.StatusForbidden, rec.Code)
		assert.Empty(t, rec.Header().Get("Content-Disposition"))
	})
	t.Run("unknown user", func(t *testing.T) {
		assert.Equal(t, http.StatusForbidden, get(withToken("google_nobody")).Code)
	})
	t.Run("basic-auth admin is not accepted", func(t *testing.T) {
		for _, pass := range []string{"admin", "anything"} {
			rec := get(func(r *http.Request) { r.SetBasicAuth("admin", pass) })
			assert.Equal(t, http.StatusUnauthorized, rec.Code)
		}
	})
	t.Run("admin", func(t *testing.T) {
		rec := get(withToken("google_admin"))
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, `attachment; filename="my.db"`, rec.Header().Get("Content-Disposition"))
		assert.NotZero(t, rec.Body.Len())
	})
}
