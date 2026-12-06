package main

import (
	"encoding/json"
	"net/http"

	"github.com/go-pkgz/auth/middleware"
	"github.com/go-pkgz/auth/token"
	bolt "go.etcd.io/bbolt"
)

// userAuthResponse is the body returned by /users/auth.
type userAuthResponse struct {
	IsAuth bool   `json:"isAuth"`
	Role   int32  `json:"role"`
	Name   string `json:"name,omitempty"`
	Email  string `json:"email,omitempty"`
	ID     string `json:"id,omitempty"`
}

// newUserAuthHandler reports whether the caller is signed in.
//
// The token is read and verified by the auth library's Trace middleware
// (signature, expiry, refresh), so a forged or tampered token is treated as
// "not signed in". The endpoint always answers 200; unauthenticated callers
// get isAuth=false.
func newUserAuthHandler(db *bolt.DB, authMiddleware middleware.Authenticator, frontendURL string) http.Handler {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := userAuthResponse{Role: KeyUser}

		if user, err := token.GetUserInfo(r); err == nil {
			response.IsAuth = true
			response.Name = user.Name
			response.Email = user.Email
			response.ID = user.ID
			if details, err := getUser(db, user.ID); err == nil {
				response.Role = details.Role
			}
		}

		w.Header().Set("Access-Control-Allow-Origin", frontendURL)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-XSRF-TOKEN")
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(response); err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		}
	})
	return authMiddleware.Trace(h)
}
