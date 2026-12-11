package main

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSiteIssues(t *testing.T) {
	f := newMapsFixture(t, "issues") // google_admin is a site admin
	notes := func(user string) []NotificationView {
		var n struct {
			Items []NotificationView `json:"items"`
		}
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", user, nil, &n))
		return n.Items
	}

	// signed in only
	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodGet, "/api/v1/issues", "", nil, nil))
	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPost, "/api/v1/issues", "", NewIssue{Title: "x"}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: " "}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: "x", Kind: "rant"}, nil))

	// Alice reports a bug with where it happened; the admin hears about it
	var bug DiscussionView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{
		Title: "Save button does nothing", Body: "Clicked save on settings",
		Context: &IssueContext{Page: "http://x/alice/guard/settings", Browser: "Firefox", Screen: "390x844", Build: "abc123"},
	}, &bug))
	assert.Equal(t, 1, bug.Number)
	assert.Equal(t, IssueBug, bug.Kind)
	assert.Equal(t, "Firefox", bug.Context.Browser)
	require.NotEmpty(t, notes("google_admin"))
	assert.Equal(t, NoteIssueOpened, notes("google_admin")[0].Kind)
	assert.Equal(t, 1, notes("google_admin")[0].Issue)
	assert.Empty(t, notes("google_bob"), "only admins hear about new issues")

	// Bob suggests an idea; everyone signed in sees both
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_bob", NewIssue{Title: "Dark map", Kind: IssueIdea}, nil))
	var all []DiscussionView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/issues", "google_bob", nil, &all))
	require.Len(t, all, 2)

	// Bob can't close or relabel Alice's issue; he can reply, and Alice hears
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPut, "/api/v1/issues/1/status", "google_bob", map[string]string{"status": DiscussionClosed}, nil))
	idea := IssueIdea
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPatch, "/api/v1/issues/1", "google_bob", IssueEdit{Kind: &idea}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/issues/1/comments", "google_bob", map[string]string{"body": "Same here"}, nil))
	assert.Equal(t, NoteIssueComment, notes("google_alice")[0].Kind)

	// the admin relabels and closes it; Alice hears
	var got DiscussionView
	require.Equal(t, http.StatusOK, f.do(http.MethodPatch, "/api/v1/issues/1", "google_admin", IssueEdit{Kind: &idea}, &got))
	assert.Equal(t, IssueIdea, got.Kind)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/issues/1/status", "google_admin", map[string]string{"status": DiscussionClosed}, &got))
	assert.Equal(t, DiscussionClosed, got.Status)
	assert.Equal(t, NoteIssueClosed, notes("google_alice")[0].Kind)

	// site issues stay out of maps, and a map's discussions out of issues
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Guard"}, &m))
	var ds []DiscussionView
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/discussions", "google_alice", nil, &ds))
	assert.Empty(t, ds)
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/maps/~site/discussions", "google_admin", nil, nil))

	// the admin can delete any issue; Bob only his own
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodDelete, "/api/v1/issues/1", "google_bob", nil, nil))
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/issues/2", "google_bob", nil, nil))
	assert.Equal(t, http.StatusNoContent, f.do(http.MethodDelete, "/api/v1/issues/1", "google_admin", nil, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodGet, "/api/v1/issues/1", "google_alice", nil, nil))
}

func TestIssueTriage(t *testing.T) {
	f := newMapsFixture(t, "issuetriage") // google_admin is a site admin
	var one, two DiscussionView
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: "Save button broken"}, &one))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_bob", NewIssue{Title: "Saving does nothing"}, &two))
	assert.Equal(t, 1, one.Reports)

	// Bob hits Alice's bug too, with a note; once per person, and not your own
	var got DiscussionView
	fresh := func(v *DiscussionView) *DiscussionView { *v = DiscussionView{}; return v }
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/issues/1/same", "google_bob", SameIssue{Note: "On my phone", Context: &IssueContext{Browser: "Safari"}}, &got))
	assert.Equal(t, 2, got.Reports)
	assert.True(t, got.SameByMe)
	require.Len(t, got.Comments, 1)
	assert.Contains(t, got.Comments[0].Body, "On my phone")
	assert.Contains(t, got.Comments[0].Body, "Browser: Safari")
	assert.Contains(t, got.People, "google_bob")
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/issues/1/same", "google_bob", SameIssue{}, &got))
	assert.Equal(t, 2, got.Reports, "counted once")
	assert.Len(t, got.Comments, 1, "no note, no reply")
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/issues/1/same", "google_alice", SameIssue{}, nil))
	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodPost, "/api/v1/issues/1/same", "", SameIssue{}, nil))

	// and can take it back
	require.Equal(t, http.StatusOK, f.do(http.MethodDelete, "/api/v1/issues/1/same", "google_bob", nil, fresh(&got)))
	assert.Equal(t, 1, got.Reports)
	assert.False(t, got.SameByMe)
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/issues/1/same", "google_carol", SameIssue{}, &got))

	// priority: admins only
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPut, "/api/v1/issues/1/priority", "google_alice", map[string]string{"priority": "high"}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, "/api/v1/issues/1/priority", "google_admin", map[string]string{"priority": "urgent"}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/issues/1/priority", "google_admin", map[string]string{"priority": "high"}, &got))
	assert.Equal(t, "high", got.Priority)
	assert.True(t, got.CanTriage)
	assert.False(t, one.CanTriage)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/issues/1/priority", "google_admin", map[string]string{"priority": "normal"}, fresh(&got)))
	assert.Equal(t, "", got.Priority)

	// Bob's is a duplicate: it closes, and Bob moves over to #1
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodPut, "/api/v1/issues/2/duplicate", "google_bob", map[string]int{"of": 1}, nil))
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPut, "/api/v1/issues/2/duplicate", "google_admin", map[string]int{"of": 2}, nil))
	assert.Equal(t, http.StatusNotFound, f.do(http.MethodPut, "/api/v1/issues/2/duplicate", "google_admin", map[string]int{"of": 9}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/issues/2/duplicate", "google_admin", map[string]int{"of": 1}, fresh(&got)))
	assert.Equal(t, DiscussionClosed, got.Status)
	assert.Equal(t, 1, got.DuplicateOf)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/issues/1", "google_bob", nil, fresh(&got)))
	assert.Equal(t, 3, got.Reports, "alice, carol, bob")
	assert.True(t, got.SameByMe)

	// closed issues take no "same thing"; reopening clears the duplicate mark
	assert.Equal(t, http.StatusBadRequest, f.do(http.MethodPost, "/api/v1/issues/2/same", "google_carol", SameIssue{}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/issues/2/status", "google_admin", map[string]string{"status": DiscussionOpen}, fresh(&got)))
	assert.Equal(t, 0, got.DuplicateOf)
}

func TestIssueReportMilestones(t *testing.T) {
	f := newMapsFixture(t, "issuemilestones") // google_admin is a site admin
	milestones := func() []NotificationView {
		var n struct {
			Items []NotificationView `json:"items"`
		}
		require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/me/notifications", "google_admin", nil, &n))
		var out []NotificationView
		for _, x := range n.Items {
			if x.Kind == NoteIssueReports {
				out = append(out, x)
			}
		}
		return out
	}
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/issues", "google_alice", NewIssue{Title: "Crash"}, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/issues/1/same", "google_bob", SameIssue{}, nil))
	assert.Empty(t, milestones(), "2 reports: nothing yet")
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/issues/1/same", "google_carol", SameIssue{}, nil))
	got := milestones()
	require.Len(t, got, 1, "3 reports")
	assert.Equal(t, "3|Crash", got[0].Text)
	assert.Equal(t, 1, got[0].Issue)

	// taking yourself off and back on doesn't announce 3 again
	require.Equal(t, http.StatusOK, f.do(http.MethodDelete, "/api/v1/issues/1/same", "google_carol", nil, nil))
	require.Equal(t, http.StatusOK, f.do(http.MethodPost, "/api/v1/issues/1/same", "google_carol", SameIssue{}, nil))
	assert.Len(t, milestones(), 1, "each milestone is announced once")
}
