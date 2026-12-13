package main

import (
	"context"
	"errors"
	"net/http"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	bolt "go.etcd.io/bbolt"
)

// TopicAPIServiceImpl is a service that implements the logic for the TopicAPIServicer
// This service should implement the business logic for every endpoint for the TopicAPI API.
// Include any external packages or services that will be required by this service.
type TopicAPIServiceImpl struct {
	db    *bolt.DB
	clock Clock
}

// NewTopicAPIService creates a default api service
func NewTopicAPIServiceImpl(db *bolt.DB, clock Clock) openapi.TopicAPIServicer {
	return &TopicAPIServiceImpl{
		db:    db,
		clock: clock,
	}
}

// GetTopics - get all topics
func (s *TopicAPIServiceImpl) GetTopics(ctx context.Context) (openapi.ImplResponse, error) {
	response, err := getTopics(s.db, ctxUserId(ctx))
	if err != nil {
		return openapi.Response(404, nil), err
	}

	return openapi.Response(200, response), nil
}

// UpdateTopic - Update an existing topic
func (s *TopicAPIServiceImpl) UpdateTopic(ctx context.Context, topic openapi.Topic) (openapi.ImplResponse, error) {
	// TODO - update UpdateTopic with the required logic for this service method.
	// Add api_topic_service.go to the .openapi-generator-ignore to avoid overwriting this service implementation when updating open api generation.

	// TODO: Uncomment the next line to return response Response(200, {}) or use other options such as http.Ok ...
	// return Response(200, nil),nil

	// TODO: Uncomment the next line to return response Response(400, {}) or use other options such as http.Ok ...
	// return Response(400, nil),nil

	// TODO: Uncomment the next line to return response Response(404, {}) or use other options such as http.Ok ...
	// return Response(404, nil),nil

	// TODO: Uncomment the next line to return response Response(405, {}) or use other options such as http.Ok ...
	// return Response(405, nil),nil

	//this endpoint can't be right in the spec. The only way to update a topic is to change its title. there is no way to easily change a bucket name.
	//You must make a new bucket with the name you want and then copy all the contents into the new bucket and then delete the old one.
	//I don't see any reason to implement this. SysAdmin is the only one that can create topics and if you name it incorrectly then just delete and make a correct one.
	//Make sure you do it quickly before users add items to the bucket.

	return openapi.Response(http.StatusNotImplemented, nil), errors.New("UpdateTopic method not implemented")
}

// AddTopic - Add a new topic
func (s *TopicAPIServiceImpl) AddTopic(ctx context.Context, topic openapi.Topic) (openapi.ImplResponse, error) {
	// Extract user information from context
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}

	userDetails, err := getUser(s.db, user.ID)
	if err != nil {
		return openapi.Response(401, nil), err
	}

	// Legacy: a topic's title is its map id, so titles are global and only site
	// admins make them this way. Everyone else creates maps via /api/v1/maps.
	if userDetails.Role != KeyAdmin {
		return openapi.Response(403, nil), errors.New("create maps through /api/v1/maps")
	}

	responsePostTopic, err := postTopic(s.db, s.clock, topic, userDetails)
	if err != nil {
		return openapi.Response(405, nil), err
	}

	response := responsePostTopic
	return openapi.Response(200, response), nil
}

// DeleteTopic - Delete a node
func (s *TopicAPIServiceImpl) DeleteTopic(ctx context.Context, topicId string) (openapi.ImplResponse, error) {

	// Extract user information from context
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}

	userDetails, err := getUser(s.db, user.ID)
	if err != nil {
		return openapi.Response(401, nil), err
	}

	if err := checkMapAccess(ctx, s.db, s.clock, topicId, userDetails.Id, RoleOwner); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}

	err = deleteMap(s.db, topicId)
	if err != nil {
		return openapi.Response(400, nil), err
	}

	return openapi.Response(204, nil), nil
}
