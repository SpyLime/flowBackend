package main

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSiteMetrics(t *testing.T) {
	f := newMapsFixture(t, "site-metrics")
	path := "/api/v1/admin/metrics"

	assert.Equal(t, http.StatusUnauthorized, f.do(http.MethodGet, path, "", nil, nil))
	assert.Equal(t, http.StatusForbidden, f.do(http.MethodGet, path, "google_bob", nil, nil), "only site admins")

	var before SiteMetrics
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, path, "google_admin", nil, &before))
	assert.Len(t, before.Weekly, metricsWeeks)
	assert.Equal(t, 3, before.Totals.Users)

	var pub, priv MapDetail
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Open Guard"}, &pub))
	require.Equal(t, http.StatusCreated, f.do(http.MethodPost, "/api/v1/maps", "google_alice", NewMapRequest{Title: "Secret", Visibility: VisibilityPrivate}, &priv))
	require.Equal(t, http.StatusOK, f.do(http.MethodPut, "/api/v1/maps/"+pub.ID+"/star", "google_bob", nil, nil))

	var got SiteMetrics
	require.Equal(t, http.StatusOK, f.do(http.MethodGet, path, "google_admin", nil, &got))
	assert.Equal(t, before.Totals.Maps+2, got.Totals.Maps)
	assert.Equal(t, before.Totals.PrivateMaps+1, got.Totals.PrivateMaps)
	assert.Equal(t, before.Totals.Stars+1, got.Totals.Stars)
	assert.Equal(t, before.Week.NewMaps+2, got.Week.NewMaps)
	require.NotEmpty(t, got.TopStarred)
	assert.Equal(t, pub.ID, got.TopStarred[0].ID)
	assert.Equal(t, "Open Guard", got.TopStarred[0].Title)

	// this week's maps land in the last week of the chart
	last := got.Weekly[len(got.Weekly)-1]
	assert.Equal(t, weekStart(f.clock.Now()).Format("2006-01-02"), last.Start)
	assert.GreaterOrEqual(t, last.Maps, 2)

	var alice *MetricPerson
	for i, p := range got.People {
		if p.User.ID == "google_alice" {
			alice = &got.People[i]
		}
	}
	require.NotNil(t, alice)
	assert.Equal(t, 2, alice.Maps)
	assert.Positive(t, got.Health.DatabaseBytes)
}

func TestWeekStart(t *testing.T) {
	sun := time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC)
	assert.Equal(t, "2026-12-07", weekStart(sun).Format("2006-01-02"))
	mon := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, "2026-12-07", weekStart(mon).Format("2006-01-02"))
}
