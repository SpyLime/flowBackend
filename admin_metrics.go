package main

// Site metrics for site admins: what the database already records about
// people, maps and activity, summed up for the admin page. Nothing new is
// tracked here; it reads what's stored.

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	openapi "github.com/SpyLime/flowBackend/go"
	bolt "go.etcd.io/bbolt"
)

const metricsWeeks = 26 // weeks of history in the charts

type MetricTotals struct {
	Users           int `json:"users"`
	Orgs            int `json:"orgs"`
	Maps            int `json:"maps"`
	PublicMaps      int `json:"publicMaps"`
	PrivateMaps     int `json:"privateMaps"`
	Forks           int `json:"forks"`
	Nodes           int `json:"nodes"`
	Edges           int `json:"edges"`
	Videos          int `json:"videos"`
	Edits           int `json:"edits"` // node versions, leaving out those imported from before versions
	Stars           int `json:"stars"`
	Releases        int `json:"releases"`
	Discussions     int `json:"discussions"`
	OpenDiscussions int `json:"openDiscussions"`
	Pulls           int `json:"pulls"`
	OpenPulls       int `json:"openPulls"`
	Merges          int `json:"merges"`
	OpenMerges      int `json:"openMerges"`
	ProgressMarks   int `json:"progressMarks"`
}

// MetricRecent counts what happened in the last 7 days.
type MetricRecent struct {
	NewUsers      int `json:"newUsers"`
	NewMaps       int `json:"newMaps"`
	Edits         int `json:"edits"`
	Editors       int `json:"editors"`  // people who changed a node
	SignedIn      int `json:"signedIn"` // people whose last sign-in was this week
	Active        int `json:"active"`   // people seen on the site this week, signed in or still signed in
	ProgressMarks int `json:"progressMarks"`
}

// MetricWeek is one week (starting Monday, UTC) of the growth charts.
type MetricWeek struct {
	Start         string `json:"start"` // YYYY-MM-DD
	Users         int    `json:"users"`
	Maps          int    `json:"maps"`
	Edits         int    `json:"edits"`
	ProgressMarks int    `json:"progressMarks"`
}

type MetricMap struct {
	ID         string  `json:"id"`
	Title      string  `json:"title"`
	Slug       string  `json:"slug"`
	Owner      UserRef `json:"owner"`
	Visibility string  `json:"visibility"`
	Nodes      int     `json:"nodes"`
	Stars      int     `json:"stars"`
	Forks      int     `json:"forks"`
	Edits30    int     `json:"edits30"` // node changes in the last 30 days
}

type MetricPerson struct {
	User      UserRef    `json:"user"`
	Joined    time.Time  `json:"joined"`
	LastLogin *time.Time `json:"lastLogin,omitempty"`
	LastSeen  *time.Time `json:"lastSeen,omitempty"` // their last sign-in or signed-in visit, whichever is later
	Maps      int        `json:"maps"`               // maps in their namespace
	Edits     int        `json:"edits"`
	Edits30   int        `json:"edits30"`
	Admin     bool       `json:"admin,omitempty"`
	Flagged   bool       `json:"flagged,omitempty"`
}

type MetricHealth struct {
	OpenBugs      int       `json:"openBugs"`
	OpenIdeas     int       `json:"openIdeas"`
	HighPriority  int       `json:"highPriority"` // open issues marked high
	ClosedIssues  int       `json:"closedIssues"`
	Flagged       []UserRef `json:"flagged"`
	OldestPull    *string   `json:"oldestPull,omitempty"`  // when the longest-waiting open pull request was opened
	OldestMerge   *string   `json:"oldestMerge,omitempty"` // same for merge requests
	DatabaseBytes int64     `json:"databaseBytes"`
}

type SiteMetrics struct {
	GeneratedAt     time.Time      `json:"generatedAt"`
	Totals          MetricTotals   `json:"totals"`
	Week            MetricRecent   `json:"week"`
	Weekly          []MetricWeek   `json:"weekly"`
	TopStarred      []MetricMap    `json:"topStarred"`
	TopForked       []MetricMap    `json:"topForked"`
	TopActive       []MetricMap    `json:"topActive"`
	TopContributors []MetricPerson `json:"topContributors"` // most node changes in the last 30 days
	Health          MetricHealth   `json:"health"`
	People          []MetricPerson `json:"people"`
	AI              MetricAI       `json:"ai"`
}

// MetricAI is how much AI building there is.
type MetricAI struct {
	Open        bool `json:"open"`        // AI apps are open to everyone signed in
	Allowed     int  `json:"allowed"`     // people on the AI access list
	Maps        int  `json:"maps"`        // maps an AI built
	MapsWeek    int  `json:"mapsWeek"`    // of those, made this week
	Nodes       int  `json:"nodes"`       // nodes an AI made
	NodesWeek   int  `json:"nodesWeek"`   // of those, this week
	PeopleWeek  int  `json:"peopleWeek"`  // people whose AI made nodes this week
	Tokens      int  `json:"tokens"`      // personal tokens not expired
	Connections int  `json:"connections"` // apps connected by sign-in, not lapsed
}

// weekStart is the Monday (UTC) of t's week.
func weekStart(t time.Time) time.Time {
	t = t.UTC()
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}

func siteMetricsTx(tx *bolt.Tx, now time.Time) SiteMetrics {
	m := SiteMetrics{GeneratedAt: now, Weekly: []MetricWeek{}, Health: MetricHealth{Flagged: []UserRef{}}}
	week, month := now.AddDate(0, 0, -7), now.AddDate(0, 0, -30)

	first := weekStart(now).AddDate(0, 0, -7*(metricsWeeks-1))
	for i := 0; i < metricsWeeks; i++ {
		m.Weekly = append(m.Weekly, MetricWeek{Start: first.AddDate(0, 0, 7*i).Format("2006-01-02")})
	}
	bucketOf := func(t time.Time) *MetricWeek {
		if t.Before(first) || t.After(now) {
			return nil
		}
		return &m.Weekly[int(weekStart(t).Sub(first).Hours()/24/7)]
	}

	// people
	people := map[string]*MetricPerson{}
	if b := tx.Bucket([]byte(KeyUsers)); b != nil {
		b.ForEach(func(k, v []byte) error {
			var u openapi.User
			if v == nil || json.Unmarshal(v, &u) != nil {
				return nil
			}
			p := &MetricPerson{User: userRefTx(tx, string(k)), Joined: u.CreatedAt, Admin: u.Role == KeyAdmin, Flagged: u.IsFlagged}
			if !u.LastLogin.IsZero() {
				t := u.LastLogin
				p.LastLogin = &t
				if t.After(week) {
					m.Week.SignedIn++
				}
			}
			seen := lastSeenTx(tx, string(k))
			if u.LastLogin.After(seen) {
				seen = u.LastLogin
			}
			if !seen.IsZero() {
				p.LastSeen = &seen
				if seen.After(week) {
					m.Week.Active++
				}
			}
			people[string(k)] = p
			m.Totals.Users++
			if u.CreatedAt.After(week) {
				m.Week.NewUsers++
			}
			if w := bucketOf(u.CreatedAt); w != nil {
				w.Users++
			}
			if u.IsFlagged {
				m.Health.Flagged = append(m.Health.Flagged, p.User)
			}
			return nil
		})
	}
	if b := tx.Bucket([]byte(KeyOrgs)); b != nil {
		b.ForEach(func(_, v []byte) error {
			if v != nil {
				m.Totals.Orgs++
			}
			return nil
		})
	}

	// node changes, by map and by person
	edits30ByMap := map[string]int{}
	editors := map[string]bool{}
	aiPeople := map[string]bool{}
	if root := tx.Bucket([]byte(KeyNodeVersions)); root != nil {
		root.ForEach(func(k, v []byte) error {
			b := root.Bucket(k)
			if v != nil || b == nil {
				return nil
			}
			return b.ForEach(func(_, v []byte) error {
				var nv NodeVersion
				if json.Unmarshal(v, &nv) != nil || nv.Kind == VersionImported {
					return nil
				}
				if nv.Kind == VersionAI {
					m.AI.Nodes++
					if nv.CreatedAt.After(week) {
						m.AI.NodesWeek++
						aiPeople[nv.Author.Id] = true
					}
				}
				m.Totals.Edits++
				p := people[nv.Author.Id]
				if p != nil {
					p.Edits++
				}
				if w := bucketOf(nv.CreatedAt); w != nil {
					w.Edits++
				}
				if nv.CreatedAt.After(month) {
					edits30ByMap[nv.MapID]++
					if p != nil {
						p.Edits30++
					}
				}
				if nv.CreatedAt.After(week) {
					m.Week.Edits++
					editors[nv.Author.Id] = true
				}
				return nil
			})
		})
	}
	m.Week.Editors = len(editors)

	// maps
	maps := []MetricMap{}
	topics := tx.Bucket([]byte(KeyTopics))
	if b := tx.Bucket([]byte(KeyMaps)); b != nil {
		b.ForEach(func(_, v []byte) error {
			var meta MapMeta
			if v == nil || json.Unmarshal(v, &meta) != nil {
				return nil
			}
			m.Totals.Maps++
			if meta.Visibility == VisibilityPrivate {
				m.Totals.PrivateMaps++
			} else {
				m.Totals.PublicMaps++
			}
			if meta.ForkedFrom != "" {
				m.Totals.Forks++
			}
			if meta.BuiltBy == VersionAI {
				m.AI.Maps++
				if meta.CreatedAt.After(week) {
					m.AI.MapsWeek++
				}
			}
			if meta.CreatedAt.After(week) {
				m.Week.NewMaps++
			}
			if w := bucketOf(meta.CreatedAt); w != nil {
				w.Maps++
			}
			if p := people[meta.Namespace]; p != nil {
				p.Maps++
			}
			mm := MetricMap{ID: meta.ID, Title: meta.Title, Slug: meta.Slug, Owner: userRefTx(tx, meta.Namespace), Visibility: meta.Visibility,
				Stars: starCountTx(tx, meta.ID), Forks: publicForkCountTx(tx, meta.ID), Edits30: edits30ByMap[meta.ID]}
			if topics != nil {
				if t := topics.Bucket([]byte(meta.ID)); t != nil {
					if nodes := t.Bucket([]byte(KeyNodes)); nodes != nil {
						nodes.ForEach(func(_, v []byte) error {
							mm.Nodes++
							var n openapi.NodeData
							if json.Unmarshal(v, &n) == nil {
								m.Totals.Videos += len(n.YoutubeLinks)
							}
							return nil
						})
					}
					if edges := t.Bucket([]byte(KeyEdges)); edges != nil {
						edges.ForEach(func(_, _ []byte) error { m.Totals.Edges++; return nil })
					}
				}
			}
			m.Totals.Nodes += mm.Nodes
			m.Totals.Stars += mm.Stars
			m.Totals.Releases += releaseCountTx(tx, meta.ID)
			for _, d := range listThreadsTx(tx, meta.ID, "", "any") {
				m.Totals.Discussions++
				if d.Status == DiscussionOpen {
					m.Totals.OpenDiscussions++
				}
			}
			for _, pr := range listPullsTx(tx, meta.ID) {
				m.Totals.Pulls++
				if pr.Status == PullOpen {
					m.Totals.OpenPulls++
					m.Health.OldestPull = earliest(m.Health.OldestPull, pr.CreatedAt)
				}
			}
			for _, mr := range listMergesTx(tx, meta.ID) {
				m.Totals.Merges++
				if mr.Status == MergeOpen {
					m.Totals.OpenMerges++
					m.Health.OldestMerge = earliest(m.Health.OldestMerge, mr.CreatedAt)
				}
			}
			maps = append(maps, mm)
			return nil
		})
	}
	top := func(less func(a, b MetricMap) bool, keep func(MetricMap) bool) []MetricMap {
		out := []MetricMap{}
		for _, x := range maps {
			if keep(x) {
				out = append(out, x)
			}
		}
		sort.SliceStable(out, func(i, j int) bool { return less(out[i], out[j]) })
		if len(out) > 10 {
			out = out[:10]
		}
		return out
	}
	m.TopStarred = top(func(a, b MetricMap) bool { return a.Stars > b.Stars }, func(x MetricMap) bool { return x.Stars > 0 })
	m.TopForked = top(func(a, b MetricMap) bool { return a.Forks > b.Forks }, func(x MetricMap) bool { return x.Forks > 0 })
	m.TopActive = top(func(a, b MetricMap) bool { return a.Edits30 > b.Edits30 }, func(x MetricMap) bool { return x.Edits30 > 0 })

	// progress marks
	if root := tx.Bucket([]byte(KeyProgress)); root != nil {
		root.ForEach(func(k, v []byte) error {
			mb := root.Bucket(k)
			if v != nil || mb == nil {
				return nil
			}
			return mb.ForEach(func(_, v []byte) error {
				marks := map[string]ProgressMark{}
				if json.Unmarshal(v, &marks) != nil {
					return nil
				}
				for _, mk := range marks {
					m.Totals.ProgressMarks++
					if mk.UpdatedAt.After(week) {
						m.Week.ProgressMarks++
					}
					if w := bucketOf(mk.UpdatedAt); w != nil {
						w.ProgressMarks++
					}
				}
				return nil
			})
		})
	}

	// site issues
	for _, d := range listThreadsTx(tx, SiteIssuesID, "", "any") {
		if d.Status != DiscussionOpen {
			m.Health.ClosedIssues++
			continue
		}
		if d.Kind == IssueIdea {
			m.Health.OpenIdeas++
		} else {
			m.Health.OpenBugs++
		}
		if d.Priority == "high" {
			m.Health.HighPriority++
		}
	}
	m.Health.DatabaseBytes = tx.Size()

	// people, newest first; contributors by recent changes
	m.People = []MetricPerson{}
	for _, p := range people {
		m.People = append(m.People, *p)
	}
	sort.Slice(m.People, func(i, j int) bool { return m.People[i].Joined.After(m.People[j].Joined) })
	m.TopContributors = []MetricPerson{}
	for _, p := range m.People {
		if p.Edits30 > 0 {
			m.TopContributors = append(m.TopContributors, p)
		}
	}
	sort.SliceStable(m.TopContributors, func(i, j int) bool { return m.TopContributors[i].Edits30 > m.TopContributors[j].Edits30 })
	if len(m.TopContributors) > 10 {
		m.TopContributors = m.TopContributors[:10]
	}
	m.AI.PeopleWeek = len(aiPeople)
	aiCountsTx(tx, now, &m.AI)
	return m
}

func earliest(cur *string, t time.Time) *string {
	s := t.UTC().Format(time.RFC3339)
	if cur == nil || s < *cur {
		return &s
	}
	return cur
}

// GET /api/v1/admin/metrics: site admins only.
func (h mapHandlers) siteMetrics(w http.ResponseWriter, r *http.Request) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in first"))
		return
	}
	var out SiteMetrics
	err := h.db.View(func(tx *bolt.Tx) error {
		if !isSiteAdminTx(tx, userId) {
			return &mapAccessError{http.StatusForbidden, "only site admins can see site metrics"}
		}
		out = siteMetricsTx(tx, h.clock.Now())
		return nil
	})
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}
