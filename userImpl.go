package main

import (
	"encoding/json"
	"fmt"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/lgr"
	bolt "go.etcd.io/bbolt"
)

func updateUser(db *bolt.DB, clock Clock, request openapi.User) (err error) {
	err = db.Update(func(tx *bolt.Tx) error {
		// Use the Id field instead of Username for consistency
		err = updateUserTx(tx, clock, request)
		return err
	})

	return
}

// updateOwnProfile saves a person's edit of their own profile. The page always
// sends the whole user, so an empty description or location means "cleared".
func updateOwnProfile(db *bolt.DB, clock Clock, request openapi.User) error {
	return db.Update(func(tx *bolt.Tx) error {
		return updateUserFullTx(tx, clock, request, true)
	})
}

func updateUserTx(tx *bolt.Tx, clock Clock, request openapi.User) (err error) {
	return updateUserFullTx(tx, clock, request, false)
}

// updateUserFullTx: with clearProfile, Description and Location are taken as
// sent even when empty; otherwise empty fields leave the stored value alone.
func updateUserFullTx(tx *bolt.Tx, clock Clock, request openapi.User, clearProfile bool) (err error) {
	// Use the Id field for lookup
	usersBucket, user, err := getUserAndBucketRx(tx, request.Id)
	if err != nil {
		return
	}

	updateUserHelper(clock, &user, request)
	if clearProfile {
		user.Description = request.Description
		user.Location = request.Location
	}

	marshal, err := json.Marshal(user)
	if err != nil {
		return
	}

	// Use the Id field for storage
	err = usersBucket.Put([]byte(request.Id), marshal)

	return
}

func getUserAndBucketRx(tx *bolt.Tx, userId string) (usersBucket *bolt.Bucket, user openapi.User, err error) {
	usersBucket = tx.Bucket([]byte(KeyUsers))
	if usersBucket == nil {
		return nil, user, fmt.Errorf("can't find users bucket")
	}

	userData := usersBucket.Get([]byte(userId))
	if userData == nil {
		return nil, user, fmt.Errorf("can't find user")
	}

	err = json.Unmarshal(userData, &user)
	if err != nil {
		lgr.Printf("[WARN] can't unmarshal user %s: %v", userId, err)
	}

	// Set the ID field explicitly
	user.Id = userId

	return
}

func updateUserHelper(clock Clock, user *openapi.User, request openapi.User) {
	if request.FirstName != "" {
		user.FirstName = request.FirstName
	}
	if request.LastName != "" {
		user.LastName = request.LastName
	}
	if request.Email != "" {
		user.Email = request.Email
	}
	if request.Description != "" {
		user.Description = request.Description
	}
	if request.Location != "" {
		user.Location = request.Location
	}

	// Always update the timestamps
	user.UpdatedAt = clock.Now()

	user.IsFlagged = request.IsFlagged
}

func getUser(db *bolt.DB, userId string) (response openapi.User, err error) {
	err = db.View(func(tx *bolt.Tx) error {
		response, err = getUserRx(tx, userId)
		return err
	})

	return
}

func getUserRx(tx *bolt.Tx, userId string) (response openapi.User, err error) {
	usersBucket := tx.Bucket([]byte(KeyUsers))
	if usersBucket == nil {
		return response, fmt.Errorf("can't find users bucket")
	}

	userData := usersBucket.Get([]byte(userId))
	if userData == nil {
		return response, fmt.Errorf("can't find user")
	}

	var user openapi.User
	err = json.Unmarshal(userData, &user)
	if err != nil {
		return
	}

	// Ensure all nodeIds in edited nodes are properly set
	for i := range user.Edited {
		if user.Edited[i].NodeId.IsZero() {
			// If nodeId is zero time, try to find the actual node
			// This is a fallback for older data
			_, nodeData, nodeErr := nodeDataFinderTx(tx, user.Edited[i].Topic, user.Edited[i].Title)
			if nodeErr == nil {
				var node openapi.NodeData
				if jsonErr := json.Unmarshal(nodeData, &node); jsonErr == nil {
					user.Edited[i].NodeId = node.Id
				}
			}
		}
	}

	response = user

	return
}

func postUser(db *bolt.DB, user openapi.User) (userId string, err error) {
	err = db.Update(func(tx *bolt.Tx) error {
		userId, err = postUserTx(tx, user)
		return err
	})

	return
}

func postUserTx(tx *bolt.Tx, user openapi.User) (userId string, err error) {

	usersBucket, err := tx.CreateBucketIfNotExists([]byte(KeyUsers))
	if err != nil {
		return
	}

	userId = user.Username + "#" + RandomString(4)
	foundUser := usersBucket.Get([]byte(userId))
	for foundUser != nil {
		userId = user.Username + "#" + RandomString(4)
		foundUser = usersBucket.Get([]byte(userId))
	}

	user.Username = userId
	user.Id = userId

	marshal, err := json.Marshal(user)
	if err != nil {
		return
	}

	err = usersBucket.Put([]byte(userId), marshal)

	return
}

func deleteUser(db *bolt.DB, userId string) (err error) {
	err = db.Update(func(tx *bolt.Tx) error {
		err = deleteUserTx(tx, userId)
		return err
	})

	return
}

func deleteUserTx(tx *bolt.Tx, userId string) (err error) {

	usersBucket := tx.Bucket([]byte(KeyUsers))
	if usersBucket == nil {
		return fmt.Errorf("can't find users bucket")
	}

	err = usersBucket.Delete([]byte(userId))

	return

}
