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
)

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
}

// issues lists every issue, most recently active first; the app filters.
func (h mapHandlers) issues(w http.ResponseWriter, r *http.Request) {
	h.withIssues(w, r, false, func(tx *bolt.Tx, _ *Discussion, role int, userId string) (int, interface{}, error) {
		out := []DiscussionView{}
		for _, d := range listThreadsTx(tx, SiteIssuesID, "", "any") {
			out = append(out, discussionViewTx(tx, d, userId, role))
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
		return http.StatusCreated, discussionViewTx(tx, d, userId, role), nil
	})
}

func (h mapHandlers) issue(w http.ResponseWriter, r *http.Request) {
	h.withIssues(w, r, false, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		return http.StatusOK, discussionViewTx(tx, *d, userId, role), nil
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
		return http.StatusOK, discussionViewTx(tx, out, userId, role), nil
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
		return http.StatusOK, discussionViewTx(tx, out, userId, role), nil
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
		return http.StatusOK, discussionViewTx(tx, out, userId, role), nil
	})
}

func (h mapHandlers) deleteIssueReply(w http.ResponseWriter, r *http.Request) {
	h.withIssues(w, r, true, func(tx *bolt.Tx, d *Discussion, role int, userId string) (int, interface{}, error) {
		out, err := deleteReplyTx(tx, *d, replyID(r), userId, role)
		if err != nil {
			return 0, nil, err
		}
		return http.StatusOK, discussionViewTx(tx, out, userId, role), nil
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
		out, err := setDiscussionStatusTx(tx, h.clock, *d, userId, body.Status)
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
		return http.StatusOK, discussionViewTx(tx, out, userId, role), nil
	})
}
