package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	bolt "go.etcd.io/bbolt"
)

// Site admins see every map, but a change only uses their admin power when the
// request asks for it with "X-Admin-Power: use". Without that header an admin
// changes maps with the role they really have, like anyone else; where admin
// power would have let the change through, the answer is errAdminPower, so the
// site can ask them whether to use it. Map owners hear about changes made with it.

const (
	AdminPowerHeader = "X-Admin-Power"
	NoteAdminAction  = "admin-action" // to a map's owner when a site admin changes it with admin power; Text is "<what they did>|<map title>"
)

type adminPowerKeyT struct{}

var adminPowerKey adminPowerKeyT

// errAdminPower: the change needs site-admin power the request didn't ask to use.
var errAdminPower = errors.New("this change needs your site-admin power")

// adminPowerMiddleware notes whether a request asks to use site-admin power.
func adminPowerMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get(AdminPowerHeader), "use") {
			r = r.WithContext(context.WithValue(r.Context(), adminPowerKey, true))
		}
		next.ServeHTTP(w, r)
	})
}

func wantsAdminPower(ctx context.Context) bool {
	v, _ := ctx.Value(adminPowerKey).(bool)
	return v
}

// loweredTxs holds the transactions in which a site admin acts with their own
// role: roleOnMapTx doesn't make them an owner there. Keyed by transaction, so
// requests running at the same time don't affect each other.
var loweredTxs sync.Map

func lowerTx(tx *bolt.Tx) func() {
	if _, already := loweredTxs.LoadOrStore(tx, true); already {
		return func() {} // an outer call lowered it and will raise it
	}
	return func() { loweredTxs.Delete(tx) }
}

func isLoweredTx(tx *bolt.Tx) bool {
	_, ok := loweredTxs.Load(tx)
	return ok
}

func isSiteAdminTx(tx *bolt.Tx, userId string) bool {
	if userId == "" {
		return false
	}
	u, err := getUserRx(tx, userId)
	return err == nil && u.Role == KeyAdmin
}

// realRoleTx is userId's role on the map leaving site-admin power aside.
func realRoleTx(tx *bolt.Tx, meta MapMeta, userId string) int {
	if userId == "" {
		return RoleNone
	}
	return memberRoleTx(tx, meta, userId)
}

// isRefusal: err is a permission refusal (or a "not found" that hides a private map).
func isRefusal(err error) bool {
	var ae *mapAccessError
	return errors.As(err, &ae) && (ae.Status == http.StatusForbidden || ae.Status == http.StatusNotFound)
}

var errProbe = errors.New("probe: roll back")

// adminPowerWouldWork runs a refused change again with admin power, in a
// transaction that is always rolled back, to see whether using it would help.
func (h mapHandlers) adminPowerWouldWork(r *http.Request, minRole int, userId string,
	fn func(tx *bolt.Tx, meta MapMeta, role int, userId string) (int, interface{}, error)) bool {
	ok := false
	_ = h.db.Update(func(tx *bolt.Tx) error {
		meta, role, err := checkMapAccessTx(tx, mux.Vars(r)["id"], userId, minRole)
		if err == nil {
			_, _, err = fn(tx, meta, role, userId)
		}
		ok = err == nil
		return errProbe
	})
	return ok
}

// adminNoteGap: the same admin, map and action notify the owner at most this often.
const adminNoteGap = 30 * time.Minute

var adminNoteSeen sync.Map // "<admin>|<map>|<what>" -> time.Time

// notifyAdminActionTx tells the map's owner that a site admin used admin power on it.
func notifyAdminActionTx(tx *bolt.Tx, clock Clock, meta MapMeta, adminId, what string) error {
	key := adminId + "|" + meta.ID + "|" + what
	now := clock.Now()
	if last, ok := adminNoteSeen.Load(key); ok && now.Sub(last.(time.Time)) < adminNoteGap {
		return nil
	}
	var to []string
	for _, id := range ownerPeopleTx(tx, meta.Namespace) {
		if id != adminId {
			to = append(to, id)
		}
	}
	if len(to) == 0 {
		return nil
	}
	adminNoteSeen.Store(key, now)
	return notifyTx(tx, clock, to, Notification{
		Kind: NoteAdminAction, Actor: adminId, MapID: meta.ID,
		Text: fmt.Sprintf("%s|%s", what, meta.Title),
	})
}

// adminActionText says, for the owner's notification, what a request did to their map.
func adminActionText(r *http.Request) string {
	tpl := r.URL.Path
	if route := mux.CurrentRoute(r); route != nil {
		if t, err := route.GetPathTemplate(); err == nil {
			tpl = t
		}
	}
	rest := tpl
	if i := strings.Index(tpl, "{id}"); i >= 0 {
		rest = tpl[i+len("{id}"):]
	}
	m := r.Method
	switch {
	case rest == "" && m == http.MethodDelete:
		return "deleted"
	case rest == "" && m == http.MethodPatch:
		return "changed the settings of"
	case rest == "/transfer":
		return "transferred"
	case strings.HasPrefix(rest, "/members"):
		return "changed who has access to"
	case rest == "/merges":
		return "merged nodes on"
	case strings.HasSuffix(rest, "/accept"):
		return "accepted a merge request on"
	case strings.HasPrefix(rest, "/merges") && strings.HasSuffix(rest, "/close"):
		return "closed a merge request on"
	case strings.HasPrefix(rest, "/pulls") && strings.HasSuffix(rest, "/merge"):
		return "merged a pull request into"
	case strings.HasPrefix(rest, "/pulls") && strings.HasSuffix(rest, "/close"):
		return "closed a pull request on"
	case strings.HasPrefix(rest, "/pulls"):
		return "changed a pull request on"
	case strings.HasPrefix(rest, "/discussions") && m == http.MethodDelete:
		return "deleted a post in a discussion on"
	case strings.HasPrefix(rest, "/discussions"):
		return "changed a discussion on"
	case strings.HasPrefix(rest, "/releases"):
		return "changed the releases of"
	}
	return "edited"
}
