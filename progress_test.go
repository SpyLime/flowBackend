package main

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProgressIsPrivateButCoachesSeeIt(t *testing.T) {
	f := newForkFixture(t, "progress")
	base := "/api/v1/maps/" + f.up.ID + "/progress"
	mark := func(user, node, level string) int {
		return f.do(http.MethodPut, base+"/"+url.PathEscape(node), user, map[string]string{"level": level}, nil)
	}

	assert.Equal(t, http.StatusUnauthorized, mark("", f.aK, ProgressLearning))
	assert.Equal(t, http.StatusBadRequest, mark("google_bob", f.aK, "mastered"))
	assert.Equal(t, http.StatusNotFound, mark("google_bob", "nope", ProgressLearning))
	require.Equal(t, http.StatusOK, mark("google_bob", f.aK, ProgressLearning))
	require.Equal(t, http.StatusOK, mark("google_bob", f.bK, ProgressSolid))
	require.Equal(t, http.StatusOK, mark("google_bob", f.aK, ProgressDrilling), "marks can change")

	var p Progress
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base, "google_bob", nil, &p))
	assert.Equal(t, ProgressCounts{Drilling: 1, Solid: 1}, p.Counts)
	assert.Equal(t, ProgressDrilling, p.Nodes[f.aK].Level)

	// nobody else sees bob's marks as their own
	p = Progress{}
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base, "google_alice", nil, &p))
	assert.Empty(t, p.Nodes)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base, "", nil, &p))
	assert.Empty(t, p.Nodes)

	// the owner sees students; a student doesn't
	var students []Progress
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base+"/students", "google_alice", nil, &students))
	require.Len(t, students, 1)
	assert.Equal(t, "bob", students[0].User.Handle)
	assert.Equal(t, 2, len(students[0].Nodes))
	assert.NotEqual(t, http.StatusOK, f.do(http.MethodGet, base+"/students", "google_bob", nil, nil))

	// clearing a mark, and deleted nodes drop out
	require.Equal(t, http.StatusOK, mark("google_bob", f.aK, ""))
	f.delNode(f.up.ID, "google_alice", f.b)
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, base+"/students", "google_alice", nil, &students))
	assert.Empty(t, students)
}

func TestOrgAdminsSeeStudentsProgress(t *testing.T) {
	f := newForkFixture(t, "progress_org")
	f.makeOrg("google_alice", "gym")
	var m MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Curriculum", Owner: "gym"}, &m))
	root := key(f.nodes(m.ID, "")[0].Id)
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+m.ID+"/progress/"+url.PathEscape(root), "google_bob", map[string]string{"level": ProgressSolid}, nil))

	var students []Progress
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, "/api/v1/maps/"+m.ID+"/progress/students", "google_alice", nil, &students))
	require.Len(t, students, 1)
	assert.Equal(t, 1, students[0].Counts.Solid)
}
