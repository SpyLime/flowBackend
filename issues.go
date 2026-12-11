package main

// Site issues: bug reports and ideas about the site itself (not a map), like
// a repository's issues. Anyone signed in can file, read and reply; site
// admins can close, reopen, relabel and delete any of them. They're stored as
// discussions under a reserved id that no map can have.
//
//	discussions/~site/<number, zero padded> -> Discussion (Kind: bug or idea)

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	openapi "github.com/SpyLime/flowBackend/go"
	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

const (
	SiteIssuesID = "~site" // map ids never contain "~"

	IssueBug  = "bug"
	IssueIdea = "idea"

	NoteIssueOpened  = "issue-opened"  // to the site's admins
	NoteIssueComment = "issue-comment" // to the author and earlier commenters
	NoteIssueClosed  = "issue-closed"  // to the author
	NoteIssueReopen  = "issue-reopened"
	NoteIssueReports = "issue-reports" // to admins when an issue reaches a milestone; Text is "<count>|<title>"
)

// reportMilestones: when this many people have hit an issue, its admins hear about it.
var reportMilestones = []int{3, 10, 25}

// noteReportMilestoneTx tells site admins the first time d's report count
// reaches a milestone, and records it on d (the caller saves d).
func noteReportMilestoneTx(tx *bolt.Tx, clock Clock, d *Discussion, actor string) error {
	reports, reached := 1+len(d.SameBy), 0
	for _, m := range reportMilestones {
		if reports >= m {
			reached = m
		}
	}
	if reached <= d.Announced {
		return nil
	}
	d.Announced = reached
	return notifyTx(tx, clock, siteAdminsTx(tx), Notification{Kind: NoteIssueReports, Actor: actor, Issue: d.Number, Text: fmt.Sprintf("%d|%s", reached, d.Title)})
}

// IssueContext is where a report was filed from, filled in by the app.
type IssueContext struct {
	Page    string `json:"page,omitempty"`    // the URL being looked at
	Browser string `json:"browser,omitempty"` // user agent
	Screen  string `json:"screen,omitempty"`  // e.g. 1280x800
	Build   string `json:"build,omitempty"`   // the app's build
}

type NewIssue struct {
	Title   string        `json:"title"`
	Body    string        `json:"body"`
	Kind    string        `json:"kind"` // bug (default) or idea
	Context *IssueContext `json:"context"`
}

func issueKind(k string) (string, bool) {
	switch k {
	case "", IssueBug:
		return IssueBug, true
	case IssueIdea:
		return IssueIdea, true
	}
	return "", false
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

func siteAdminsTx(tx *bolt.Tx) []string {
	var out []string
	if b := tx.Bucket([]byte(KeyUsers)); b != nil {
		b.ForEach(func(k, v []byte) error {
			var u openapi.User
			if json.Unmarshal(v, &u) == nil && u.Role == KeyAdmin {
				out = append(out, string(k))
			}
			return nil
		})
	}
	return out
}

// issueRole: admins act as maintainers of the site's issues.
func issueRole(tx *bolt.Tx, userId string) int {
	if u, err := getUserRx(tx, userId); err == nil && u.Role == KeyAdmin {
		return RoleMaintainer
	}
	return RoleViewer
}

// withIssues runs fn for a signed-in caller, with the issue named in the path
// when there is one (d is nil otherwise).
func (h mapHandlers) withIssues(w http.ResponseWriter, r *http.Request, write bool,
	fn func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error)) {
	userId := requestUserId(r)
	if userId == "" {
		writeError(w, http.StatusUnauthorized, errors.New("sign in to see and report issues"))
		return
	}
	var status int
	var body interface{}
	run := func(tx *bolt.Tx) error {
		role := issueRole(tx, userId)
		var d *Discussion
		if s, ok := mux.Vars(r)["n"]; ok {
			var n int
			fmt.Sscanf(s, "%d", &n)
			got, err := getDiscussionTx(tx, SiteIssuesID, n)
			if err != nil {
				return &mapAccessError{http.StatusNotFound, "no such issue"}
			}
			d = &got
		}
		var err error
		status, body, err = fn(tx, d, role, userId)
		return err
	}
	var err error
	if write {
		err = h.db.Update(run)
	} else {
		err = h.db.View(run)
	}
	if err != nil {
		writeError(w, statusFor(err), err)
		return
	}
	if body == nil {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, status, body)
}

func registerIssueRoutes(router *mux.Router, h mapHandlers) {
	router.HandleFunc("/api/v1/issues", h.issues).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/issues", h.createIssue).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}", h.issue).Methods(http.MethodGet)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}", h.editIssue).Methods(http.MethodPatch)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}", h.deleteIssue).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}/comments", h.commentIssue).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}/comments/{c:[0-9]+}", h.editIssueReply).Methods(http.MethodPatch)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}/comments/{c:[0-9]+}", h.deleteIssueReply).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}/status", h.issueStatus).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}/same", h.sameIssue).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}/same", h.notSameIssue).Methods(http.MethodDelete)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}/priority", h.issuePriority).Methods(http.MethodPut)
	router.HandleFunc("/api/v1/issues/{n:[0-9]+}/duplicate", h.duplicateIssue).Methods(http.MethodPut)
}

// issueViewTx is an issue as the API returns it: a discussion plus how many
// people hit it and whether the caller is one of them.
func issueViewTx(tx *bolt.Tx, d Discussion, userId string, role int) DiscussionView {
	v := discussionViewTx(tx, d, userId, role)
	v.Reports = 1 + len(d.SameBy)
	v.CanTriage = role >= RoleMaintainer
	for _, id := range d.SameBy {
		if id == userId {
			v.SameByMe = true
		}
		if _, ok := v.People[id]; !ok {
			v.People[id] = userRefTx(tx, id)
		}
	}
	return v
}

func addSameBy(d *Discussion, ids ...string) {
	for _, id := range ids {
		if id == "" || id == d.Author {
			continue
		}
		dup := false
		for _, s := range d.SameBy {
			dup = dup || s == id
		}
		if !dup {
			d.SameBy = append(d.SameBy, id)
		}
	}
}

// SameIssue is someone saying an open issue happened to them too.
type SameIssue struct {
	Note    string        `json:"note"`    // optional; added as a reply
	Context *IssueContext `json:"context"` // where they hit it, shown with the note
}

func (c *IssueContext) line() string {
	if c == nil {
		return ""
	}
	var parts []string
	for _, p := range [][2]string{{"Page", c.Page}, {"Browser", c.Browser}, {"Screen", c.Screen}, {"Build", c.Build}} {
		if v := clip(p[1], 500); v != "" {
			parts = append(parts, p[0]+": "+v)
		}
	}
	return strings.Join(parts, "\n")
}

func (h mapHandlers) sameIssue(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateComment) {
		return
	}
	var req SameIssue
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		out := *d
		if out.Status != DiscussionOpen {
			return 0, nil, errors.New("that one is closed")
		}
		if out.Author == userId {
			return 0, nil, errors.New("you reported this one")
		}
		addSameBy(&out, userId)
		if err := noteReportMilestoneTx(tx, h.clock, &out, userId); err != nil {
			return 0, nil, err
		}
		if err := putDiscussionTx(tx, out); err != nil {
			return 0, nil, err
		}
		if note := strings.TrimSpace(req.Note); note != "" {
			body := "Same thing happened to me.\n\n" + clip(note, 5000)
			if l := req.Context.line(); l != "" {
				body += "\n\n" + l
			}
			var err error
			if out, err = commentDiscussionTx(tx, h.clock, out, userId, body); err != nil {
				return 0, nil, err
			}
			to := []string{out.Author}
			for _, c := range out.Comments {
				to = append(to, c.Author)
			}
			if err := notifyTx(tx, h.clock, to, Notification{Kind: NoteIssueComment, Actor: userId, Issue: out.Number, Text: out.Title}); err != nil {
				return 0, nil, err
			}
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}

func (h mapHandlers) notSameIssue(w http.ResponseWriter, r *http.Request) {
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		out := *d
		kept := []string{}
		for _, id := range out.SameBy {
			if id != userId {
				kept = append(kept, id)
			}
		}
		out.SameBy = kept
		if err := putDiscussionTx(tx, out); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}

// issuePriority sets high, normal or low: admins only.
func (h mapHandlers) issuePriority(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Priority string `json:"priority"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		if role < RoleMaintainer {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only an admin can set priority"}
		}
		out := *d
		switch body.Priority {
		case "high", "low":
			out.Priority = body.Priority
		case "", "normal":
			out.Priority = ""
		default:
			return 0, nil, errors.New("priority must be high, normal or low")
		}
		if err := putDiscussionTx(tx, out); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}

// duplicateIssue closes an issue as a copy of another open one (admins only);
// everyone who reported it moves over to that one.
func (h mapHandlers) duplicateIssue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Of int `json:"of"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		if role < RoleMaintainer {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only an admin can mark duplicates"}
		}
		if body.Of == d.Number {
			return 0, nil, errors.New("an issue can't be a duplicate of itself")
		}
		target, err := getDiscussionTx(tx, SiteIssuesID, body.Of)
		if err != nil {
			return 0, nil, &mapAccessError{http.StatusNotFound, fmt.Sprintf("no issue #%d", body.Of)}
		}
		if target.Status != DiscussionOpen {
			return 0, nil, fmt.Errorf("#%d is closed; reopen it first", body.Of)
		}
		addSameBy(&target, append([]string{d.Author}, d.SameBy...)...)
		target.UpdatedAt = h.clock.Now()
		if err := noteReportMilestoneTx(tx, h.clock, &target, userId); err != nil {
			return 0, nil, err
		}
		if err := putDiscussionTx(tx, target); err != nil {
			return 0, nil, err
		}
		out := *d
		out.DuplicateOf = target.Number
		if out, err = commentDiscussionTx(tx, h.clock, out, userId, fmt.Sprintf("Closed as a duplicate of #%d. Follow that one for updates.", target.Number)); err != nil {
			return 0, nil, err
		}
		if out, err = setDiscussionStatusTx(tx, h.clock, out, userId, DiscussionClosed); err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, []string{out.Author}, Notification{Kind: NoteIssueClosed, Actor: userId, Issue: out.Number, Text: out.Title}); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}

// issues lists every issue, most recently active first; the app filters.
func (h mapHandlers) issues(w http.ResponseWriter, r *http.Request) {
	h.withIssues(w, r, false, func(tx *bolt.Tx, _ *Discussion, role int, userId string) (int, interface{}, error) {
		out := []DiscussionView{}
		for _, d := range listThreadsTx(tx, SiteIssuesID, "", "any") {
			out = append(out, issueViewTx(tx, d, userId, role))
		}
		return http.StatusOK, out, nil
	})
}

func (h mapHandlers) createIssue(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateCreate) {
		return
	}
	var req NewIssue
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	kind, ok := issueKind(req.Kind)
	if !ok {
		writeError(w, http.StatusBadRequest, errors.New("kind must be bug or idea"))
		return
	}
	h.withIssues(w, r, true, func(tx *bolt.Tx, _ *Discussion, role int, userId string) (int, interface{}, error) {
		d, err := createDiscussionTx(tx, h.clock, MapMeta{ID: SiteIssuesID}, NewDiscussion{Title: req.Title, Body: req.Body}, userId)
		if err != nil {
			return 0, nil, errors.New(strings.Replace(err.Error(), "discussion", "report", 1))
		}
		d.Kind = kind
		if c := req.Context; c != nil {
			d.Context = &IssueContext{Page: clip(c.Page, 500), Browser: clip(c.Browser, 300), Screen: clip(c.Screen, 40), Build: clip(c.Build, 80)}
		}
		if err := putDiscussionTx(tx, d); err != nil {
			return 0, nil, err
		}
		if err := notifyTx(tx, h.clock, siteAdminsTx(tx), Notification{Kind: NoteIssueOpened, Actor: userId, Issue: d.Number, Text: d.Title}); err != nil {
			return 0, nil, err
		}
		return http.StatusCreated, issueViewTx(tx, d, userId, role), nil
	})
}

func (h mapHandlers) issue(w http.ResponseWriter, r *http.Request) {
	h.withIssues(w, r, false, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		return http.StatusOK, issueViewTx(tx, *d, userId, role), nil
	})
}

// IssueEdit changes an issue: title and body (its author), kind (its author or an admin).
type IssueEdit struct {
	DiscussionEdit
	Kind *string `json:"kind"`
}

func (h mapHandlers) editIssue(w http.ResponseWriter, r *http.Request) {
	var e IssueEdit
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		out := *d
		if e.Title != nil || e.Body != nil {
			var err error
			if out, err = editDiscussionTx(tx, h.clock, out, userId, e.DiscussionEdit); err != nil {
				return 0, nil, err
			}
		}
		if e.Kind != nil {
			if out.Author != userId && role < RoleMaintainer {
				return 0, nil, &mapAccessError{http.StatusForbidden, "only its author or an admin can relabel an issue"}
			}
			kind, ok := issueKind(*e.Kind)
			if !ok {
				return 0, nil, errors.New("kind must be bug or idea")
			}
			out.Kind = kind
			if err := putDiscussionTx(tx, out); err != nil {
				return 0, nil, err
			}
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}

func (h mapHandlers) deleteIssue(w http.ResponseWriter, r *http.Request) {
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		return http.StatusNoContent, nil, deleteDiscussionTx(tx, *d, userId, role)
	})
}

func (h mapHandlers) commentIssue(w http.ResponseWriter, r *http.Request) {
	if !h.allow(w, r, rateComment) {
		return
	}
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		out, err := commentDiscussionTx(tx, h.clock, *d, userId, body.Body)
		if err != nil {
			return 0, nil, err
		}
		to := []string{out.Author}
		for _, c := range out.Comments {
			to = append(to, c.Author)
		}
		if err := notifyTx(tx, h.clock, to, Notification{Kind: NoteIssueComment, Actor: userId, Issue: out.Number, Text: out.Title}); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}

func (h mapHandlers) editIssueReply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Body string `json:"body"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		out, err := editReplyTx(tx, h.clock, *d, replyID(r), userId, body.Body)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}

func (h mapHandlers) deleteIssueReply(w http.ResponseWriter, r *http.Request) {
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		out, err := deleteReplyTx(tx, *d, replyID(r), userId, role)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}

// issueStatus closes or reopens an issue: its author or an admin.
func (h mapHandlers) issueStatus(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		if !canCloseDiscussion(*d, userId, role) {
			return 0, nil, &mapAccessError{http.StatusForbidden, "only its author or an admin can do that"}
		}
		in := *d
		if body.Status == DiscussionOpen {
			in.DuplicateOf = 0 // reopened: no longer a duplicate
		}
		out, err := setDiscussionStatusTx(tx, h.clock, in, userId, body.Status)
		if err != nil {
			return 0, nil, err
		}
		kind := NoteIssueClosed
		if out.Status == DiscussionOpen {
			kind = NoteIssueReopen
		}
		if err := notifyTx(tx, h.clock, []string{out.Author}, Notification{Kind: kind, Actor: userId, Issue: out.Number, Text: out.Title}); err != nil {
			return 0, nil, err
		}
		return http.StatusOK, issueViewTx(tx, out, userId, role), nil
	})
}
