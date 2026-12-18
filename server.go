package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth"
	"github.com/go-pkgz/auth/avatar"
	"github.com/go-pkgz/auth/middleware"
	"github.com/go-pkgz/auth/token"
	"github.com/go-pkgz/lgr"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

// Set at build time with -ldflags: build_date holds the commit SHA (the name is
// historical) and build_time the UTC time of the build.
var (
	build_date string
	build_time string
)

// buildInfo is what /admin/build reports about the running binary.
type buildInfo struct {
	Commit string `json:"commit"`
	Time   string `json:"time"`
}

// newServer wires the API, auth and admin routes and the middleware around them.
func newServer(db *bolt.DB, clock Clock, config ServerConfig) http.Handler {
	siteURL = config.FrontendURL()
	router := createRouterClock(db, clock)
	authService := initAuth(db, clock, config)

	registerAuthRoutes(router, authService, db, clock, config)

	// /admin/backup streams the whole database, so only admins may fetch it
	authMiddleware := authService.Middleware()
	router.Handle("/admin/backup", authMiddleware.Auth(requireAdmin(db, backUpHandler(db))))
	router.HandleFunc("/admin/version", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Write([]byte(build_date))
	})

	router.HandleFunc("/admin/build", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(buildInfo{Commit: build_date, Time: build_time})
	})

	// CORS first so every matched route gets the headers, then auth
	router.Use(buildCORSMiddleware(config.FrontendURL()))
	router.Use(limitAPIBodies)
	router.Use(buildAuthMiddleware(authService.Middleware()))
	router.Use(newLastSeenTracker(db, clock).middleware) // after auth, which names the caller

	return router
}

// maxAPIBody caps request bodies on /api. Imports set their own larger cap
// (ai_import.go); MCP, OAuth and API tokens set their own smaller ones.
const maxAPIBody = 1 << 20

// limitAPIBodies stops a request body on /api from being larger than
// maxAPIBody, so no one can make the server read (and store) megabytes.
func limitAPIBodies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") && !isImportPath(r.URL.Path) && r.Body != nil && r.Body != http.NoBody {
			r.Body = http.MaxBytesReader(w, r.Body, maxAPIBody)
		}
		next.ServeHTTP(w, r)
	})
}

// isImportPath: the import endpoints take a document of up to maxImportText.
func isImportPath(p string) bool {
	return p == "/api/v1/import" || p == "/api/v1/import/preview" ||
		strings.HasPrefix(p, "/api/v1/maps/") && strings.HasSuffix(p, "/import")
}

// requireAdmin lets a request through only when the authenticated user has the
// admin role in the database. It must run behind the auth middleware.
func requireAdmin(db *bolt.DB, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userInfo, err := token.GetUserInfo(r)
		if err != nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		user, err := getUser(db, userInfo.ID)
		if err != nil || user.Role != KeyAdmin {
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func createRouterClock(db *bolt.DB, clock Clock) *mux.Router {

	MapAPIServiceImpl := NewMapAPIServiceImpl(db, clock)
	MapAPIController := openapi.NewMapAPIController(MapAPIServiceImpl)

	NodeAPIServiceImpl := NewNodeAPIServiceImpl(db, clock)
	NodeAPIController := openapi.NewNodeAPIController(NodeAPIServiceImpl)

	TopicAPIServiceImpl := NewTopicAPIServiceImpl(db, clock)
	TopicAPIController := openapi.NewTopicAPIController(TopicAPIServiceImpl)

	UserAPIServiceImpl := NewUserAPIServiceImpl(db, clock)
	UserAPIController := openapi.NewUserAPIController(UserAPIServiceImpl)

	AllAPIServiceImpl := NewAllAPIServiceImpl(db, clock)
	AllAPIController := openapi.NewAllAPIController(AllAPIServiceImpl)

	router := openapi.NewRouter(MapAPIController,
		NodeAPIController,
		TopicAPIController,
		UserAPIController,
		AllAPIController)
	registerMapRoutes(router, db, clock)
	router.Use(adminPowerMiddleware)
	return router

}

func initAuth(db *bolt.DB, clock Clock, config ServerConfig) *auth.Service {
	options := auth.Opts{
		// The auth service will handle the authentication flow
		SecretReader: token.SecretFunc(func(id string) (string, error) { // secret key for JWT
			return config.SecretKey, nil
		}),
		DisableXSRF:    !config.EnableXSRF,
		TokenDuration:  time.Hour * 24,     // token expires in 24 hours
		CookieDuration: time.Hour * 24 * 7, // cookie expires in 7 days
		SecureCookies:  config.SecureCookies,
		Issuer:         "FL",
		URL:            config.BackendURL(),
		AvatarStore:    avatar.NewNoOp(),
		// Custom JWT settings
		JWTCookieName: "flow_jwt", // Custom JWT cookie name
		JWTQuery:      "token",    // Query parameter name for JWT
		Validator: token.ValidatorFunc(func(_ string, claims token.Claims) bool {
			// Allow all authenticated users
			return true
		}),
		Logger: authLog, // logs, and keeps recent errors to show on a failed sign-in

	}

	// create auth service with providers
	service := auth.NewService(options)

	// Configure SSO providers
	ConfigureSSO(service, config, config.ServerPort, db, clock)

	return service
}

func buildAuthMiddleware(m middleware.Authenticator) func(http.Handler) http.Handler {
	return func(handler http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

			// Allow public auth-related endpoints
			// /mcp checks its own bearer tokens (mcp_server.go); apps reach
			// the OAuth endpoints without cookies (oauth.go)
			if isOpenOAuthPath(r.URL.Path) || r.URL.Path == "/oauth/authorize" {
				handler.ServeHTTP(w, r)
				return
			}

			if strings.HasPrefix(r.URL.Path, "/auth") ||
				r.URL.Path == "/api/v1/users/register" ||
				r.URL.Path == "/api/v1/users/auth" ||
				r.URL.Path == "/users/auth" {

				handler.ServeHTTP(w, r)
				return
			}

			// GET requests don't need a sign-in, but private maps need to know who
			// is asking, so a valid token still identifies the caller.
			if r.Method == http.MethodGet {
				m.Trace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if userInfo, err := token.GetUserInfo(r); err == nil {
						r = r.WithContext(context.WithValue(r.Context(), userInfoKey, userInfo))
					}
					handler.ServeHTTP(w, r)
				})).ServeHTTP(w, r)
				return
			}

			// All other requests require authentication
			h := m.Auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				userInfo, err := token.GetUserInfo(r)
				if err != nil {
					lgr.Printf("failed to get user info, %s", err)
					w.WriteHeader(http.StatusForbidden)
					return
				}
				ctx := context.WithValue(r.Context(), userInfoKey, userInfo)
				handler.ServeHTTP(w, r.WithContext(ctx))
			}))
			h.ServeHTTP(w, r)
		})
	}
}
