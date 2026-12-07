package main

import (
	"encoding/json"
	"fmt"
	"strings"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	"github.com/go-pkgz/lgr"
	"go.etcd.io/bbolt"
)

// saveOrUpdateSSOUser saves or updates a user in the database after successful SSO authentication
func saveOrUpdateSSOUser(db *bbolt.DB, clock Clock, user token.User) error {
	// Save or update SSO user in database

	// Extract provider from the user ID (format: "provider_hash")
	parts := strings.SplitN(user.ID, "_", 2)
	if len(parts) != 2 {
		return fmt.Errorf("invalid user ID format: %s", user.ID)
	}
	provider := parts[0]

	// Update the database in a transaction
	err := db.Update(func(tx *bbolt.Tx) error {
		// Get the users bucket
		b, err := tx.CreateBucketIfNotExists([]byte(KeyUsers))
		if err != nil {
			return fmt.Errorf("could not create users bucket: %w", err)
		}

		// Check if the user already exists
		existingUserBytes := b.Get([]byte(user.ID))

		if existingUserBytes != nil {
			// User exists, update
			var existingUser openapi.User
			if err := json.Unmarshal(existingUserBytes, &existingUser); err != nil {
				return fmt.Errorf("could not unmarshal existing user: %w", err)
			}

			// Update fields that might have changed
			existingUser.Username = user.Name
			existingUser.Email = user.Email

			// Always update the login timestamps when a user logs in
			existingUser.LastLogin = clock.Now()

			// Marshal the updated user
			userBytes, err := json.Marshal(existingUser)
			if err != nil {
				return fmt.Errorf("could not marshal updated user: %w", err)
			}

			if err := b.Put([]byte(user.ID), userBytes); err != nil {
				return err
			}
			_, err = ensureHandleTx(tx, user.ID, user.Name)
			return err
		}

		// User doesn't exist, create a new one
		newUser := openapi.User{
			Id:        user.ID,
			Username:  user.Name,
			Email:     user.Email,
			Provider:  provider,
			Role:      KeyUser,
			CreatedAt: clock.Now(),
			UpdatedAt: clock.Now(),
			LastLogin: clock.Now(),
		}

		userBytes, err := json.Marshal(newUser)
		if err != nil {
			return fmt.Errorf("could not marshal new user: %w", err)
		}

		lgr.Printf("[INFO] creating new SSO user %s", user.ID)
		if err := b.Put([]byte(user.ID), userBytes); err != nil {
			return err
		}
		_, err = ensureHandleTx(tx, user.ID, user.Name)
		return err
	})

	if err != nil {
		return err
	}
	return nil
}
