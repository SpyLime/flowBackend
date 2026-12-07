package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscussions(t *testing.T) {
	f := newForkFixture(t, "discussions")
	base := "/api/v1/maps/" + f.up.ID + "/discussions"

	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPost, base, "", NewDiscussion{Title: "Hi"}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: " "}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "?", NodeID: "nope"}, nil))

	var d DiscussionView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Grips for the sweep?", Body: "Sleeve or collar?", NodeID: f.aK}, &d))
	assert.Equal(t, 1, d.Number)
	assert.Equal(t, "Sweep", d.NodeTitle)
	assert.Equal(t, "bob", d.AuthorRef.Handle)
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Map layout"}, nil))

	var list []DiscussionView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base, "", nil, &list))
	require.Len(t, list, 2)
	assert.Equal(t, 2, list[0].Number, "most recently active first")
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base+"?node="+f.aK, "", nil, &list))
	require.Len(t, list, 1)

	require.Equal(t, http.StatusOK, f.do(http.MethodPost, base+"/1/comments", "google_alice", map[string]string{"body": "Sleeve"}, &d))
	require.Len(t, d.Comments, 1)
	assert.Equal(t, "alice-smith", d.People["google_alice"].Handle)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base, "", nil, &list))
	assert.Equal(t, 1, list[0].Number, "the comment bumped it")

	var md MapDetail
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+f.up.ID, "", nil, &md))
	assert.Equal(t, 2, md.OpenDiscussions)

	// closing: the author or maintainers; the admin acts as owner
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, base+"/2/status", "google_alice", map[string]string{"status": DiscussionClosed}, &d))
	assert.Equal(t, DiscussionClosed, d.Status)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, base+"/2/status", "google_bob", map[string]string{"status": DiscussionOpen}, &d))
	assert.Equal(t, DiscussionOpen, d.Status)
	fk := f.fork(f.up.ID, "google_bob", ForkRequest{})
	var other DiscussionView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps/"+fk.ID+"/discussions", "google_bob", NewDiscussion{Title: "Mine"}, &other))
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPut, "/api/v1/maps/"+fk.ID+"/discussions/1/status", "google_alice", map[string]string{"status": DiscussionClosed}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, base+"/9", "", nil, nil))

	// notifications: alice (owner) heard about both; bob about alice's comment
	type notes struct {
		Items []NotificationView `json:"items"`
	}
	var a, b notes
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", "google_alice", nil, &a))
	kinds := []string{}
	for _, n := range a.Items {
		if n.Kind == NoteDiscussionOpened {
			kinds = append(kinds, n.Text)
		}
	}
	assert.ElementsMatch(t, []string{"Grips for the sweep?", "Map layout"}, kinds)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", "google_bob", nil, &b))
	require.NotEmpty(t, b.Items)
	assert.Equal(t, NoteDiscussionComment, b.Items[0].Kind)
	assert.Equal(t, 1, b.Items[0].Discussion)

	// private maps keep their discussions private
	private := VisibilityPrivate
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/maps/"+f.up.ID, "google_alice", MapUpdate{Visibility: &private}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, base, "", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, base+"/1", "google_bob", nil, nil))
}

func TestDiscussionEditAndDelete(t *testing.T) {
	f := newForkFixture(t, "discussionedits") // alice owns the map
	base := "/api/v1/maps/" + f.up.ID + "/discussions"
	var d DiscussionView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_bob", NewDiscussion{Title: "Grips?", Body: "Sleve"}, &d))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, base+"/1/comments", "google_bob", map[string]string{"body": "first"}, &d))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, base+"/1/comments", "google_carol", map[string]string{"body": "second"}, &d))
	require.Len(t, d.Comments, 2)
	assert.Equal(t, []int{1, 2}, []int{d.Comments[0].ID, d.Comments[1].ID})
	assert.False(t, d.Comments[0].CanEdit, "carol's view: bob's reply")
	assert.True(t, d.Comments[1].CanEdit)
	assert.False(t, d.CanDelete)

	// the opening post: only its author edits
	title, body := "Grips for the sweep?", "Sleeve"
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPatch, base+"/1", "google_alice", DiscussionEdit{Body: &body}, nil), "even the owner can't edit someone's words")
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, base+"/1", "google_bob", DiscussionEdit{Title: &title, Body: &body}, &d))
	assert.Equal(t, "Grips for the sweep?", d.Title)
	assert.Equal(t, "Sleeve", d.Body)
	assert.NotNil(t, d.EditedAt)
	blank := " "
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPatch, base+"/1", "google_bob", DiscussionEdit{Title: &blank}, nil))

	// replies: their author edits; author or maintainers delete
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPatch, base+"/1/comments/2", "google_bob", map[string]string{"body": "x"}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, base+"/1/comments/2", "google_carol", map[string]string{"body": "second, edited"}, &d))
	assert.Equal(t, "second, edited", d.Comments[1].Body)
	assert.NotNil(t, d.Comments[1].EditedAt)
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodDelete, base+"/1/comments/2", "google_bob", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodDelete, base+"/1/comments/1", "google_bob", nil, &d))
	require.Len(t, d.Comments, 1)
	require.Equal(t, http.StatusOK, f.do(http.MethodDelete, base+"/1/comments/2", "google_alice", nil, &d), "the owner can remove any reply")
	assert.Empty(t, d.Comments)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodDelete, base+"/1/comments/2", "google_alice", nil, nil))

	// new replies don't reuse a deleted reply's ID
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, base+"/1/comments", "google_bob", map[string]string{"body": "third"}, &d))
	assert.Equal(t, 3, d.Comments[0].ID)

	// the whole discussion: its author or maintainers
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, base, "google_carol", NewDiscussion{Title: "Spam"}, nil))
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodDelete, base+"/2", "google_bob", nil, nil))
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, base+"/2", "google_alice", nil, nil))
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, base+"/1", "google_bob", nil, nil))
	var list []DiscussionView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base, "", nil, &list))
	assert.Empty(t, list)
}
