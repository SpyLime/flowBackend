package main

import (
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/go-pkgz/auth"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

// providers whose login and callback are served by the go-pkgz auth library.
var libraryProviders = []string{"google", "discord", "facebook"}

// registerAuthRoutes mounts sign-in, sign-out and session routes.
func registerAuthRoutes(router *mux.Router, authService *auth.Service, db *bolt.DB, clock Clock, config ServerConfig) {
	authRoutes, avatarRoutes := authService.Handlers()
	callback := authCallbackHandler(authRoutes, config)

	router.Handle("/auth/user", authRoutes)
	for _, p := range libraryProviders {
		router.Handle("/auth/"+p+"/login", authRoutes)
		router.Handle("/auth/"+p+"/callback", callback)
	}

	router.Handle("/auth/logout", logoutHandler(config))
	router.PathPrefix("/avatar").Handler(avatarRoutes)

	// /users/auth reports the signed-in user; tokens are verified by the auth library
	router.Handle("/users/auth", newUserAuthHandler(db, authService.Middleware()))
}

// authCallbackHandler lets the auth library finish the OAuth exchange, makes
// its cookies usable by the frontend, then sends the user to the topics page.
func authCallbackHandler(authRoutes http.Handler, config ServerConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		authRoutes.ServeHTTP(rec, r)
		if rec.Code >= 400 {
			provider := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/auth/"), "/callback")
			writeSignInFailure(w, rec.Code, provider, callbackFailure(r, rec), config)
			return
		}

		for name, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(name, value)
			}
		}

		for _, cookie := range rec.Result().Cookies() {
			cookie.Domain = ""
			if !config.SecureCookies {
				cookie.Secure = false
			}
			cookie.SameSite = http.SameSiteNoneMode
			http.SetCookie(w, cookie)
		}

		// back to the page they signed in from, when that's on the site
		to := config.FrontendURL() + "/topics"
		if loc := rec.Header().Get("Location"); strings.HasPrefix(loc, config.FrontendURL()+"/") && !strings.Contains(loc, "\\") {
			to = loc
		}
		http.Redirect(w, r, to, http.StatusFound)
	})
}

// logoutHandler clears the session cookies.
func logoutHandler(config ServerConfig) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		for _, c := range []struct {
			name     string
			httpOnly bool
		}{
			{"flow_jwt", true},
			{"JWT", true},
			{"XSRF-TOKEN", false},
		} {
			http.SetCookie(w, &http.Cookie{
				Name:     c.name,
				Value:    "",
				Path:     "/",
				MaxAge:   -1,
				HttpOnly: c.httpOnly,
				Secure:   config.SecureCookies,
				SameSite: http.SameSiteLaxMode,
			})
		}

		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"success":true}`))
	})
}
