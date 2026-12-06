package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-pkgz/auth/token"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserAuthHandlerVerifiesToken(t *testing.T) {
	db, teardown := OpenTestDB("-userauth")
	defer teardown()

	const secret = "test-secret"
	config := ServerConfig{SecretKey: secret, ServerPort: 8080}
	config.Providers.Discord = ProviderConfig{Enabled: true, ClientID: "cid", ClientSecret: "csecret"}
	authService := initAuth(db, &TestClock{}, config)
	handler := newUserAuthHandler(db, authService.Middleware(), "http://localhost:3000")

	victim := token.User{ID: "discord_victim", Name: "victim", Email: "victim@example.com"}

	validToken, err := createUserToken(victim, secret)
	require.NoError(t, err)
	forgedToken, err := createUserToken(victim, "attacker-secret")
	require.NoError(t, err)
	// header {"alg":"none"} + real-looking payload, no signature
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"user":{"id":"discord_victim","name":"victim"},"exp":9999999999,"iss":"FL"}`))
	unsignedToken := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`)) + "." + payload + "."

	call := func(t *testing.T, setup func(r *http.Request)) userAuthResponse {
		req := httptest.NewRequest(http.MethodGet, "/users/auth", nil)
		if setup != nil {
			setup(req)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)
		var resp userAuthResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		return resp
	}
	withCookie := func(name, value string) func(r *http.Request) {
		return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: name, Value: value}) }
	}

	t.Run("no token", func(t *testing.T) {
		assert.False(t, call(t, nil).IsAuth)
	})
	t.Run("valid flow_jwt cookie", func(t *testing.T) {
		resp := call(t, withCookie("flow_jwt", validToken))
		assert.True(t, resp.IsAuth)
		assert.Equal(t, victim.ID, resp.ID)
	})
	t.Run("token signed with wrong secret", func(t *testing.T) {
		assert.False(t, call(t, withCookie("flow_jwt", forgedToken)).IsAuth)
	})
	t.Run("unsigned token", func(t *testing.T) {
		assert.False(t, call(t, withCookie("flow_jwt", unsignedToken)).IsAuth)
	})
	t.Run("legacy JWT cookie is ignored", func(t *testing.T) {
		assert.False(t, call(t, withCookie("JWT", forgedToken)).IsAuth)
	})
	t.Run("bogus bearer header", func(t *testing.T) {
		resp := call(t, func(r *http.Request) { r.Header.Set("Authorization", "Bearer garbage") })
		assert.False(t, resp.IsAuth)
	})
}
