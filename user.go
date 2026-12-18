package main

import (
	"context"
	"errors"
	"net/http"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	bolt "go.etcd.io/bbolt"
)

// UserAPIServiceImpl is a service that implements the logic for the UserAPIServicer
// This service should implement the business logic for every endpoint for the UserAPI API.
// Include any external packages or services that will be required by this service.
type UserAPIServiceImpl struct {
	db    *bolt.DB
	clock Clock
}

// NewUserAPIService creates a default api service
func NewUserAPIServiceImpl(db *bolt.DB, clock Clock) openapi.UserAPIServicer {
	return &UserAPIServiceImpl{
		db:    db,
		clock: clock,
	}
}

// LoginUser - Login to the system or create account
func (s *UserAPIServiceImpl) LoginUser(ctx context.Context, loginUserRequest openapi.LoginUserRequest) (openapi.ImplResponse, error) {
	// TODO - update LoginUser with the required logic for this service method.
	// Add api_user_service.go to the .openapi-generator-ignore to avoid overwriting this service implementation when updating open api generation.

	// TODO: Uncomment the next line to return response Response(200, {}) or use other options such as http.Ok ...
	// return Response(200, nil),nil

	// TODO: Uncomment the next line to return response Response(400, {}) or use other options such as http.Ok ...
	// return Response(400, nil),nil

	// TODO: Uncomment the next line to return response Response(401, {}) or use other options such as http.Ok ...
	// return Response(401, nil),nil

	return openapi.Response(http.StatusNotImplemented, nil), errors.New("LoginUser method not implemented")
}

// LogoutUser - Log the user out of the system
func (s *UserAPIServiceImpl) LogoutUser(ctx context.Context) (openapi.ImplResponse, error) {
	// We can't directly access the request or response writer from the context
	// in the OpenAPI generated code, so we'll just return a success response
	// The actual logout functionality is handled by our custom logout handler
	return openapi.Response(http.StatusOK, nil), nil
}

// UpdateUser - Update user
func (s *UserAPIServiceImpl) UpdateUser(ctx context.Context, User openapi.User) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}

	userDetails, err := getUser(s.db, user.ID)
	if err != nil {
		return openapi.Response(401, nil), err
	}

	// Check if the user is trying to update their own profile or is an admin
	if userDetails.Role != KeyAdmin && User.Id != user.ID {
		return openapi.Response(401, nil), errors.New("unauthorized: user is not an admin or trying to update others")
	}

	// If the user is not an admin, they can't modify certain fields
	if userDetails.Role != KeyAdmin && User.Id == user.ID {
		// Get the current user data to preserve restricted fields
		currentUser, err := getUser(s.db, user.ID)
		if err != nil {
			return openapi.Response(400, nil), err
		}

		// Preserve fields that regular users shouldn't modify
		User.Role = currentUser.Role
		User.Reputation = currentUser.Reputation

		// If the user is trying to unflag themselves, prevent it
		if currentUser.IsFlagged && !User.IsFlagged {
			User.IsFlagged = true
		}
	}

	if User.Id == user.ID {
		err = updateOwnProfile(s.db, s.clock, User)
	} else {
		err = updateUser(s.db, s.clock, User)
	}
	if err != nil {
		return openapi.Response(400, nil), err
	}

	return openapi.Response(200, nil), nil
}

// GetUserByName - Get user by user name
func (s *UserAPIServiceImpl) GetUserByName(ctx context.Context, userId string) (openapi.ImplResponse, error) {
	response, err := getUser(s.db, userId)
	if err != nil {
		return openapi.Response(400, nil), err
	}
	s.db.View(func(tx *bolt.Tx) error {
		response.Handle = handleOfTx(tx, userId)
		return nil
	})
	// account details from sign-in (often a real name, and the email) are only for the person and site admins
	caller, _ := ctx.Value(userInfoKey).(token.User)
	if caller.ID != userId {
		if me, err := getUser(s.db, caller.ID); err != nil || me.Role != KeyAdmin {
			response.Username, response.FirstName, response.LastName, response.Email = "", "", "", ""
		}
		// activity on maps the caller can't see stays hidden (titles of private nodes)
		s.db.View(func(tx *bolt.Tx) error {
			filterUserActivityTx(tx, &response, caller.ID)
			return nil
		})
	}

	return openapi.Response(200, response), nil

}

// DeleteUser - Delete user
func (s *UserAPIServiceImpl) DeleteUser(ctx context.Context, userId string) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}

	userDetails, err := getUser(s.db, user.ID)
	if err != nil {
		return openapi.Response(401, nil), err
	}

	if userDetails.Role != KeyAdmin && userId != user.ID {
		return openapi.Response(401, nil), errors.New("unauthorized: user is not an admin or is trying to delete others")
	}

	err = deleteUser(s.db, userId)

	if err == nil {
		return openapi.Response(204, nil), nil
	}

	return openapi.Response(400, nil), err
}

// AuthUser - return authenticated user details
func (s *UserAPIServiceImpl) AuthUser(ctx context.Context) (openapi.ImplResponse, error) {
	// For the OpenAPI implementation, we'll just return a response indicating the user is not authenticated
	// The actual authentication check will be handled by our custom /users/auth endpoint
	response := openapi.AuthUser200Response{
		IsAuth: false,
		Role:   0,
	}

	// Return a successful response with isAuth=false
	return openapi.Response(http.StatusOK, response), nil
}

// filterUserActivityTx drops activity entries on maps viewerId can't see.
// Links and video votes don't record their map, so they're only shown to the
// person themselves.
func filterUserActivityTx(tx *bolt.Tx, u *openapi.User, viewerId string) {
	seen := map[string]bool{}
	keep := func(items []openapi.ResponseUserInfoInner) []openapi.ResponseUserInfoInner {
		if len(items) == 0 {
			return items
		}
		out := make([]openapi.ResponseUserInfoInner, 0, len(items))
		for _, it := range items {
			ok, done := seen[it.Topic]
			if !done {
				_, _, err := checkMapAccessTx(tx, it.Topic, viewerId, RoleNone)
				ok = err == nil
				seen[it.Topic] = ok
			}
			if ok {
				out = append(out, it)
			}
		}
		return out
	}
	u.Created = keep(u.Created)
	u.Edited = keep(u.Edited)
	u.BattleTestedUp = keep(u.BattleTestedUp)
	u.BattleTestedDown = keep(u.BattleTestedDown)
	u.FreshUp = keep(u.FreshUp)
	u.FreshDown = keep(u.FreshDown)
	u.Linked, u.VideoUp, u.VideoDown = nil, nil, nil
}
