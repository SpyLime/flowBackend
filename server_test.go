package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfigURLs(t *testing.T) {
	tests := []struct {
		name              string
		cfg               ServerConfig
		backend, frontend string
	}{
		{"local", ServerConfig{ServerPort: 8080}, "http://localhost:8080", "http://localhost:3000"},
		{"test", ServerConfig{Server: true}, "https://flow-test.ubuck.org", "https://flow-test.ubuck.org"},
		{"prod", ServerConfig{Server: true, Production: true}, "https://flow.ubuck.org", "https://flow.ubuck.org"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.backend, tt.cfg.BackendURL())
			assert.Equal(t, tt.frontend, tt.cfg.FrontendURL())
		})
	}
}

func TestConfigValidate(t *testing.T) {
	assert.NoError(t, ServerConfig{SecretKey: defaultSecretKey}.Validate(), "local runs may use the default")
	assert.Error(t, ServerConfig{Server: true, SecretKey: defaultSecretKey}.Validate())
	assert.Error(t, ServerConfig{Server: true}.Validate())
	assert.NoError(t, ServerConfig{Server: true, SecretKey: "a-real-secret"}.Validate())
}

func TestNewServerRoutes(t *testing.T) {
	db, teardown := OpenTestDB("-server")
	defer teardown()

	config := ServerConfig{SecretKey: "test-secret", ServerPort: 8080, Server: true}
	config.Providers.Google = ProviderConfig{Enabled: true, ClientID: "cid", ClientSecret: "csecret"}
	InitDB(db, &TestClock{})
	srv := newServer(db, &TestClock{}, config)

	do := func(method, target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
		return rec
	}

	t.Run("version", func(t *testing.T) {
		build_date = "abc123"
		rec := do(http.MethodGet, "/admin/version")
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "abc123", rec.Body.String())
	})

	t.Run("build info", func(t *testing.T) {
		build_date, build_time = "abc123", "2026-12-06T21:00:00Z"
		rec := do(http.MethodGet, "/admin/build")
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.JSONEq(t, `{"commit":"abc123","time":"2026-12-06T21:00:00Z"}`, rec.Body.String())
	})

	t.Run("CORS origin follows config", func(t *testing.T) {
		rec := do(http.MethodGet, "/users/auth")
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "https://flow-test.ubuck.org", rec.Header().Get("Access-Control-Allow-Origin"))
		assert.Equal(t, "true", rec.Header().Get("Access-Control-Allow-Credentials"))
		assert.JSONEq(t, `{"isAuth":false,"role":0}`, rec.Body.String())
	})

	t.Run("public GET API", func(t *testing.T) {
		assert.Equal(t, http.StatusOK, do(http.MethodGet, "/api/v1/topic").Code)
	})

	t.Run("writes need sign-in", func(t *testing.T) {
		assert.Equal(t, http.StatusUnauthorized, do(http.MethodPost, "/api/v1/topic").Code)
	})

	t.Run("logout clears session cookies", func(t *testing.T) {
		rec := do(http.MethodGet, "/auth/logout")
		require.Equal(t, http.StatusOK, rec.Code)
		cleared := map[string]bool{}
		for _, c := range rec.Result().Cookies() {
			if c.MaxAge < 0 {
				cleared[c.Name] = true
			}
		}
		assert.True(t, cleared["flow_jwt"])
		assert.True(t, cleared["XSRF-TOKEN"])
	})

	callbackOf := func(t *testing.T, rec *httptest.ResponseRecorder) string {
		require.Equal(t, http.StatusFound, rec.Code)
		loc, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err)
		return loc.Query().Get("redirect_uri")
	}

	t.Run("google login uses backend callback", func(t *testing.T) {
		rec := do(http.MethodGet, "/auth/google/login?from=https://flow-test.ubuck.org/topics")
		assert.Equal(t, "https://flow-test.ubuck.org/auth/google/callback", callbackOf(t, rec))
	})

	t.Run("X and Microsoft sign-in are gone", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, do(http.MethodGet, "/auth/twitter/login").Code)
		assert.Equal(t, http.StatusNotFound, do(http.MethodGet, "/auth/microsoft/login").Code)
	})

	t.Run("a failed sign-in says why", func(t *testing.T) {
		// the provider sent the person back with an error
		rec := do(http.MethodGet, "/auth/google/callback?error=invalid_client&error_description=secret+expired")
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Contains(t, rec.Body.String(), "Signing in with google didn't work")
		assert.Contains(t, rec.Body.String(), "invalid_client: secret expired")
		assert.Empty(t, rec.Header().Get("Location"), "no quiet redirect to the topics page")

		// the library failed: its logged reason is shown
		rec = do(http.MethodGet, "/auth/google/callback?state=s1&code=c1")
		assert.Contains(t, rec.Body.String(), "failed to get token")
		assert.NotContains(t, rec.Body.String(), "c1", "the code isn't shown")
	})

	t.Run("callback routes exist for every provider", func(t *testing.T) {
		for _, p := range libraryProviders {
			rec := do(http.MethodGet, "/auth/"+p+"/callback")
			assert.NotEqual(t, http.StatusNotFound, rec.Code, p)
		}
	})
}
