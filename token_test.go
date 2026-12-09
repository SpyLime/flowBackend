package main

import (
	"time"

	"github.com/go-pkgz/auth/token"
	"github.com/golang-jwt/jwt"
)

// createUserToken signs a session token for user, as signing in would.
func createUserToken(user token.User, secretKey string) (string, error) {
	// Create a new token object
	claims := token.Claims{
		StandardClaims: jwt.StandardClaims{
			ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
			Issuer:    "FL",
		},
		User: &user,
	}

	// Create the token with the claims
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

	// Sign the token with the secret key
	return token.SignedString([]byte(secretKey))
}
