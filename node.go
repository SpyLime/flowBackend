package main

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/go-pkgz/auth/token"
	bolt "go.etcd.io/bbolt"
)

// NodeAPIServiceImpl is a service that implements the logic for the NodeAPIServicer
// This service should implement the business logic for every endpoint for the NodeAPI API.
// Include any external packages or services that will be required by this service.
type NodeAPIServiceImpl struct {
	db    *bolt.DB
	clock Clock
}

// NewNodeAPIService creates a default api service
func NewNodeAPIServiceImpl(db *bolt.DB, clock Clock) openapi.NodeAPIServicer {
	return &NodeAPIServiceImpl{
		db:    db,
		clock: clock,
	}
}

// UpdateNode - Update an node
func (s *NodeAPIServiceImpl) UpdateNodeBattleVote(ctx context.Context, updateNodeRequest openapi.NodeData) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}
	if err := checkMapAccess(ctx, s.db, s.clock, updateNodeRequest.Topic, user.ID, RoleNone); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}

	vote, err := updateNodeBattleVote(s.db, updateNodeRequest, user.ID)
	if err != nil {
		return openapi.Response(400, nil), err
	}

	return openapi.Response(200, vote), nil
}

// UpdateNode - Update an node
func (s *NodeAPIServiceImpl) UpdateNodeTitle(ctx context.Context, updateNodeRequest openapi.NodeData) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}

	userDetails, err := getUser(s.db, user.ID)
	if err != nil {
		return openapi.Response(401, nil), err
	}

	if err = checkMapAccess(ctx, s.db, s.clock, updateNodeRequest.Topic, user.ID, RoleEditor); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}
	if err = checkNodeText(updateNodeRequest); err != nil {
		return openapi.Response(400, map[string]string{"error": err.Error()}), err
	}
	editorAdded, err := updateNodeTitle(s.db, s.clock, updateNodeRequest, userDetails)
	if err != nil {
		return openapi.Response(400, nil), err
	}
	touchMap(s.db, s.clock, updateNodeRequest.Topic, ctxUserId(ctx))

	return openapi.Response(200, editorAdded), nil
}

// UpdateNode - Update an node
func (s *NodeAPIServiceImpl) UpdateNodeVideoEdit(ctx context.Context, updateNodeRequest openapi.NodeData) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}
	if len(updateNodeRequest.YoutubeLinks) == 0 {
		return openapi.Response(400, map[string]string{"error": errNoVideo.Error()}), errNoVideo
	}
	if err := checkNodeText(updateNodeRequest); err != nil {
		return openapi.Response(400, map[string]string{"error": err.Error()}), err
	}
	if err := checkMapAccess(ctx, s.db, s.clock, updateNodeRequest.Topic, user.ID, RoleEditor); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}

	userDetails, err := getUser(s.db, user.ID)
	if err != nil {
		return openapi.Response(401, nil), err
	}

	err = updateNodeVideoEdit(s.db, s.clock, updateNodeRequest, userDetails)
	if err != nil {
		return openapi.Response(400, nil), err
	}
	touchMap(s.db, s.clock, updateNodeRequest.Topic, ctxUserId(ctx))

	return openapi.Response(200, nil), nil
}

// UpdateNode - Update an node
func (s *NodeAPIServiceImpl) UpdateNodeVideoVote(ctx context.Context, updateNodeRequest openapi.NodeData) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}
	if len(updateNodeRequest.YoutubeLinks) == 0 {
		return openapi.Response(400, map[string]string{"error": errNoVideo.Error()}), errNoVideo
	}
	if err := checkMapAccess(ctx, s.db, s.clock, updateNodeRequest.Topic, user.ID, RoleNone); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}

	vote, err := updateNodeVideoVote(s.db, updateNodeRequest, user.ID)
	if err != nil {
		return openapi.Response(400, nil), err
	}

	return openapi.Response(200, vote), nil
}

// UpdateNode - Update an node
func (s *NodeAPIServiceImpl) UpdateNodeFlag(ctx context.Context, updateNodeRequest openapi.NodeData) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}
	if err := checkMapAccess(ctx, s.db, s.clock, updateNodeRequest.Topic, user.ID, RoleNone); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}
	if !updateNodeRequest.IsFlagged {
		// anyone who can see the map may flag a node, but only its maintainers
		// (or a site admin) may clear a flag
		var err error
		_ = s.db.View(func(tx *bolt.Tx) error {
			_, _, err = checkMapAccessTx(tx, updateNodeRequest.Topic, user.ID, RoleMaintainer)
			return nil
		})
		if err != nil {
			return openapi.Response(accessStatus(err), accessBody(err)), err
		}
	}

	err := updateNodeFlag(s.db, updateNodeRequest)
	if err != nil {
		return openapi.Response(400, nil), err
	}

	return openapi.Response(200, nil), nil
}

// UpdateNode - Update an node
func (s *NodeAPIServiceImpl) UpdateNodeFreshVote(ctx context.Context, updateNodeRequest openapi.NodeData) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}
	if err := checkMapAccess(ctx, s.db, s.clock, updateNodeRequest.Topic, user.ID, RoleNone); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}

	vote, err := updateNodeFreshVote(s.db, updateNodeRequest, user.ID)
	if err != nil {
		return openapi.Response(400, nil), err
	}

	return openapi.Response(200, vote), nil
}

// GetNode - get wiki node
func (s *NodeAPIServiceImpl) GetNode(ctx context.Context, nodeId string, tid string) (openapi.ImplResponse, error) {
	if err := checkMapAccess(ctx, s.db, s.clock, tid, ctxUserId(ctx), RoleNone); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}
	node, err := getNode(s.db, nodeId, tid)
	if err != nil {
		return openapi.Response(404, nil), err
	}
	_ = s.db.View(func(tx *bolt.Tx) error {
		addNodeHandlesTx(tx, &node)
		return nil
	})

	return openapi.Response(200, node), nil

}

// GetNodeNextBattleTested - get next top battle tested ID
func (s *NodeAPIServiceImpl) GetNodeNextBattleTested(ctx context.Context, nodeId string, tid string) (openapi.ImplResponse, error) {
	if err := checkMapAccess(ctx, s.db, s.clock, tid, ctxUserId(ctx), RoleNone); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}
	nodeId, err := getNextNode(s.db, nodeId, tid, "battleTested")
	if err != nil {
		return openapi.Response(404, nil), err
	}

	return openapi.Response(200, nodeId), nil
}

// GetNodeNextFresh - get next top fresh ID
func (s *NodeAPIServiceImpl) GetNodeNextFresh(ctx context.Context, nodeId string, tid string) (openapi.ImplResponse, error) {
	if err := checkMapAccess(ctx, s.db, s.clock, tid, ctxUserId(ctx), RoleNone); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}
	nodeId, err := getNextNode(s.db, nodeId, tid, "fresh")
	if err != nil {
		return openapi.Response(404, nil), err
	}

	return openapi.Response(200, nodeId), nil
}

// AddNode - Add a new node
func (s *NodeAPIServiceImpl) AddNode(ctx context.Context, nodeData openapi.NodeData) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}
	if _, err := getUser(s.db, user.ID); err != nil {
		return openapi.Response(401, nil), err
	}
	var err error

	if err = checkMapAccess(ctx, s.db, s.clock, nodeData.Topic, user.ID, RoleEditor); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}

	if err = checkNodeText(nodeData); err != nil {
		return openapi.Response(400, map[string]string{"error": err.Error()}), err
	}

	nodeData.CreatedBy = openapi.UserIdentifier{
		Id:       user.ID,
		Username: user.Name,
	}

	response, err := postNode(s.db, s.clock, nodeData)
	if err != nil {
		return openapi.Response(405, nil), err
	}
	touchMap(s.db, s.clock, nodeData.Topic, ctxUserId(ctx))

	return openapi.Response(200, response), nil

}

// DeleteNode - Delete a node
func (s *NodeAPIServiceImpl) DeleteNode(ctx context.Context, nodeId string, tid string) (openapi.ImplResponse, error) {
	user, ok := ctx.Value(userInfoKey).(token.User)
	if !ok {
		return openapi.Response(401, nil), errors.New("unauthorized: user not found in context")
	}

	if _, err := getUser(s.db, user.ID); err != nil {
		return openapi.Response(401, nil), err
	}
	var err error

	if err = checkMapAccess(ctx, s.db, s.clock, tid, user.ID, RoleMaintainer); err != nil {
		return openapi.Response(accessStatus(err), accessBody(err)), err
	}
	err = deleteNode(s.db, nodeId, tid)

	if err == nil {
		touchMap(s.db, s.clock, tid, ctxUserId(ctx))
		return openapi.Response(204, nil), nil
	}

	return openapi.Response(400, nil), err

}

// addNodeHandlesTx fills in the handle of everyone named on a node: who made
// it, who edited it and who added each video.
func addNodeHandlesTx(tx *bolt.Tx, node *openapi.NodeData) {
	fill := func(u *openapi.UserIdentifier) {
		if u.Id != "" {
			u.Handle = handleOfTx(tx, u.Id)
		}
	}
	fill(&node.CreatedBy)
	for i := range node.EditedBy {
		fill(&node.EditedBy[i])
	}
	for i := range node.YoutubeLinks {
		fill(&node.YoutubeLinks[i].AddedBy)
	}
}

// Longest node title, description (in characters) and video link (in bytes)
// the node API stores.
const (
	maxNodeTitle       = 200
	maxNodeDescription = 20000
	maxVideoLink       = 2048
)

var errNoVideo = errors.New("youtubeLinks must hold the video")

// checkNodeText refuses a node whose title, description or video links are
// too long.
func checkNodeText(n openapi.NodeData) error {
	if utf8.RuneCountInString(n.Title) > maxNodeTitle {
		return fmt.Errorf("title is longer than %d characters", maxNodeTitle)
	}
	if utf8.RuneCountInString(n.Description) > maxNodeDescription {
		return fmt.Errorf("description is longer than %d characters", maxNodeDescription)
	}
	for _, l := range n.YoutubeLinks {
		if len(l.Link) > maxVideoLink {
			return fmt.Errorf("video link is longer than %d characters", maxVideoLink)
		}
	}
	return nil
}
