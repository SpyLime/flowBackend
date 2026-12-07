package main

import (
	"encoding/json"
	"fmt"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

// getTopics is the legacy topic list: the ids of the maps userId can see.
// ("" is an anonymous caller.) The topics page uses an id as both title and URL.
func getTopics(db *bolt.DB, userId string) (response []openapi.GetTopics200ResponseInner, err error) {
	err = db.View(func(tx *bolt.Tx) error {
		response, err = getTopicsRx(tx, userId)
		return err
	})

	return
}

func getTopicsRx(tx *bolt.Tx, userId string) (response []openapi.GetTopics200ResponseInner, err error) {
	response = []openapi.GetTopics200ResponseInner{}
	topicsBucket := tx.Bucket([]byte(KeyTopics))
	if topicsBucket == nil {
		return response, fmt.Errorf("cannot find topics bucket")
	}

	c := topicsBucket.Cursor()
	for k, _ := c.First(); k != nil; k, _ = c.Next() {
		if _, _, err := checkMapAccessTx(tx, string(k), userId, RoleNone); err != nil {
			continue
		}
		response = append(response, openapi.GetTopics200ResponseInner{
			Title: string(k),
		})
	}

	return
}

func postTopic(db *bolt.DB, clock Clock, topic openapi.Topic, user openapi.User) (response openapi.ResponsePostTopic, err error) {
	err = db.Update(func(tx *bolt.Tx) error {
		response, err = postTopicTx(tx, clock, topic, user)
		return err
	})

	return
}

func postTopicTx(tx *bolt.Tx, clock Clock, topic openapi.Topic, user openapi.User) (response openapi.ResponsePostTopic, err error) {
	// A topic is now a map whose id is its title (the old URL scheme).
	if _, err = createMapTx(tx, clock, topic.Title, NewMapRequest{Title: topic.Title, Tags: []string{topic.Title}}, user); err != nil {
		return
	}
	response.Topic.Title = topic.Title
	response.NodeData, err = firstNodeDataTx(tx, topic.Title)
	return
}

// firstNodeDataTx is the earliest node of a map.
func firstNodeDataTx(tx *bolt.Tx, mapId string) (node openapi.NodeData, err error) {
	topic := tx.Bucket([]byte(KeyTopics)).Bucket([]byte(mapId))
	_, v := topic.Bucket([]byte(KeyNodes)).Cursor().First()
	err = json.Unmarshal(v, &node)
	return
}

func deleteTopic(db *bolt.DB, topicId string) (err error) {
	err = db.Update(func(tx *bolt.Tx) error {
		err = deleteTopicTx(tx, topicId)
		return err
	})

	return
}

func deleteTopicTx(tx *bolt.Tx, topicId string) (err error) {
	topicsBucket := tx.Bucket([]byte(KeyTopics))
	if topicsBucket == nil {
		return fmt.Errorf("can't find topics bucket")
	}

	topicBucket := topicsBucket.Bucket([]byte(topicId))
	if topicBucket == nil {
		return fmt.Errorf("can't find topic bucket")
	}

	// Get the nodes bucket to process all nodes
	nodesBucket := topicBucket.Bucket([]byte(KeyNodes))
	if nodesBucket != nil {
		// Iterate through all nodes and remove them from user records
		c := nodesBucket.Cursor()
		for k, _ := c.First(); k != nil; k, _ = c.Next() {
			nodeId := string(k)
			// Remove this node from all users who interacted with it, unless
			// another map still holds it
			heldElsewhere, err := dropNodeCopyTx(tx, nodeId, topicId)
			if err != nil {
				return err
			}
			if heldElsewhere {
				continue
			}
			err = removeNodeFromAllUsersTx(tx, nodeId, topicId)
			if err != nil {
				return err
			}
		}
	}

	// Now delete the topic bucket
	err = topicsBucket.DeleteBucket([]byte(topicId))
	return
}
