package web

import (
	"cmp"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
)

const (
	logsPerPage    = 50
	activityRecent = 15
	// maxDiffCells bounds the line-diff table (before lines × after lines) to about 16 MB.
	maxDiffCells = 4_000_000
)

// logRow is an audit entry prepared for display. Times are UTC.
type logRow struct {
	auth.AuditEntry
	Label, Time, Where string
}

func newLogRow(e auth.AuditEntry) logRow {
	where := e.ConnName
	if ns := e.DB; ns != "" {
		if e.Collection != "" {
			ns += "." + e.Collection
		}
		where = strings.TrimPrefix(where+" · "+ns, " · ")
	}
	return logRow{AuditEntry: e, Label: actionLabel(e.Action), Time: e.At.UTC().Format("2006-01-02 15:04:05"), Where: where}
}

func logRows(entries []auth.AuditEntry) []logRow {
	rows := make([]logRow, len(entries))
	for i, e := range entries {
		rows[i] = newLogRow(e)
	}
	return rows
}

func logsURL(key, val string) string { return "/admin/logs?" + url.Values{key: {val}}.Encode() }

// ---- log list ----

type logOption struct{ Value, Label string }

type logsData struct {
	User, Action, Conn, From, To, Query string
	FailedOnly, Filtered                bool
	Users, Actions, Conns               []logOption
	Rows                                []logRow
	Total, Page, Pages, First, Last     int
	PrevURL, NextURL, DateError         string
}

// withSelected keeps the current filter value selectable even when it is no longer listed.
func withSelected(opts []logOption, value, label string) []logOption {
	if value == "" || slices.ContainsFunc(opts, func(o logOption) bool { return o.Value == value }) {
		return opts
	}
	return append(opts, logOption{value, label})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	d := logsData{
		User: q.Get("user"), Action: q.Get("action"), Conn: q.Get("conn"),
		From: q.Get("from"), To: q.Get("to"), Query: strings.TrimSpace(q.Get("q")),
		FailedOnly: q.Get("failed") == "1",
	}
	page, _ := strconv.Atoi(q.Get("page"))
	f := auth.AuditFilter{
		UserID: d.User, Action: d.Action, ConnID: d.Conn, Query: d.Query,
		FailedOnly: d.FailedOnly, Page: max(page, 1), PerPage: logsPerPage,
	}
	day := func(s string) time.Time {
		if s == "" {
			return time.Time{}
		}
		t, err := time.Parse(time.DateOnly, s)
		if err != nil || t.Year() < 1970 || t.Year() > 2200 { // outside what the store's nanosecond clock holds
			d.DateError = "A date filter was ignored: use the format YYYY-MM-DD."
			return time.Time{}
		}
		return t
	}
	f.From = day(d.From)
	if to := day(d.To); !to.IsZero() {
		f.To = to.AddDate(0, 0, 1) // the chosen day is included
	}
	d.Filtered = d.User+d.Action+d.Conn+d.From+d.To+d.Query != "" || d.FailedOnly

	entries, total, err := s.store.ListAudit(f)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Total, d.Page, d.Pages = total, f.Page, max((total+logsPerPage-1)/logsPerPage, 1)
	pageURL := func(n int) string {
		val := ""
		if n > 1 {
			val = strconv.Itoa(n)
		}
		return docsURL("/admin/logs", q, "page", val)
	}
	if d.Page > d.Pages {
		http.Redirect(w, r, pageURL(d.Pages), http.StatusSeeOther)
		return
	}
	d.Rows = logRows(entries)
	if total > 0 {
		d.First = (d.Page-1)*logsPerPage + 1
		d.Last = d.First + len(entries) - 1
	}
	if d.Page > 1 {
		d.PrevURL = pageURL(d.Page - 1)
	}
	if d.Page < d.Pages {
		d.NextURL = pageURL(d.Page + 1)
	}

	for _, u := range s.store.ListUsers() {
		d.Users = append(d.Users, logOption{u.ID, u.Username})
	}
	name := "Deleted user"
	if len(entries) > 0 && entries[0].UserID == d.User {
		name = entries[0].Username + " (deleted)"
	}
	d.Users = withSelected(d.Users, d.User, name)
	for _, c := range s.store.ListConnections() {
		d.Conns = append(d.Conns, logOption{c.ID, c.Name})
	}
	d.Conns = withSelected(d.Conns, d.Conn, "Deleted connection")
	actions, err := s.store.AuditActions()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, a := range actions {
		d.Actions = append(d.Actions, logOption{a, actionLabel(a)})
	}
	d.Actions = withSelected(d.Actions, d.Action, actionLabel(d.Action))
	slices.SortFunc(d.Actions, func(a, b logOption) int { return cmp.Compare(a.Label, b.Label) })

	s.render(w, r, http.StatusOK, "logs", View{
		Title:    "Logs",
		Subtitle: "Every change, sign-in and denied request, newest first.",
		Crumbs:   []Crumb{{Label: "Admin"}, {Label: "Logs"}},
		Data:     d,
	})
}

// ---- log detail ----

type diffLine struct{ Text, Kind string } // Kind: "", "del", "add" or "pad"

type logDetailData struct {
	Entry         logRow
	Before, After []diffLine // set when both sides are highlighted
	TooLarge      bool       // both sides present but too big to compare
}

// diffLines aligns two texts line by line. Both results have the same length: "pad"
// lines fill the side that has no counterpart. ok is false when the texts are too big.
func diffLines(before, after string) (a, b []diffLine, ok bool) {
	x, y := strings.Split(before, "\n"), strings.Split(after, "\n")
	head := 0
	for head < len(x) && head < len(y) && x[head] == y[head] {
		head++
	}
	tail := 0
	for tail < len(x)-head && tail < len(y)-head && x[len(x)-1-tail] == y[len(y)-1-tail] {
		tail++
	}
	mx, my := x[head:len(x)-tail], y[head:len(y)-tail]
	n, m := len(mx), len(my)
	width := m + 1
	if n+1 > maxDiffCells/width {
		return nil, nil, false
	}
	// lcs[i*width+j] is the longest common subsequence length of mx[i:] and my[j:].
	lcs := make([]int32, (n+1)*width)
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if mx[i] == my[j] {
				lcs[i*width+j] = lcs[(i+1)*width+j+1] + 1
			} else {
				lcs[i*width+j] = max(lcs[(i+1)*width+j], lcs[i*width+j+1])
			}
		}
	}
	same := func(lines []string) {
		for _, t := range lines {
			a, b = append(a, diffLine{Text: t}), append(b, diffLine{Text: t})
		}
	}
	var dels, adds []string
	flush := func() {
		for k := range max(len(dels), len(adds)) {
			l, r := diffLine{Kind: "pad"}, diffLine{Kind: "pad"}
			if k < len(dels) {
				l = diffLine{dels[k], "del"}
			}
			if k < len(adds) {
				r = diffLine{adds[k], "add"}
			}
			a, b = append(a, l), append(b, r)
		}
		dels, adds = dels[:0], adds[:0]
	}
	same(x[:head])
	for i, j := 0, 0; i < n || j < m; {
		switch {
		case i < n && j < m && mx[i] == my[j]:
			flush()
			same(mx[i : i+1])
			i, j = i+1, j+1
		case j == m || i < n && lcs[(i+1)*width+j] >= lcs[i*width+j+1]:
			dels = append(dels, mx[i])
			i++
		default:
			adds = append(adds, my[j])
			j++
		}
	}
	flush()
	same(x[len(x)-tail:])
	return a, b, true
}

func (s *Server) handleLogDetail(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "Log entry not found.")
		return
	}
	e, err := s.store.GetAudit(id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := logDetailData{Entry: newLogRow(*e)}
	if e.Before != "" && e.After != "" {
		var ok bool
		d.Before, d.After, ok = diffLines(e.Before, e.After)
		d.TooLarge = !ok
	}
	s.render(w, r, http.StatusOK, "logs_detail", View{
		Title:  d.Entry.Label,
		Crumbs: []Crumb{{Label: "Admin"}, {Label: "Logs", URL: "/admin/logs"}, {Label: "Entry " + strconv.FormatInt(id, 10)}},
		Data:   d,
	})
}

// ---- per-user activity ----

type accessLine struct{ Role, Description, Scope string }

type actionRow struct {
	Label, URL string
	Count      int
}

type userActivityData struct {
	ID, Username                   string
	User                           *auth.User // nil once the account is deleted
	Groups                         []auth.Group
	Access                         []accessLine
	Activity                       auth.UserActivity
	ByAction                       []actionRow
	Recent                         []logRow
	LogsURL, FailedURL, SignInsURL string
}

// accessLines spells out each effective grant in plain words.
func (s *Server) accessLines(u *auth.User) []accessLine {
	conns := s.groupConnNames()
	roles := map[auth.DBRole]auth.RoleInfo{}
	for _, ri := range auth.DBRoles() {
		roles[ri.Role] = ri
	}
	var out []accessLine
	for _, g := range u.Grants {
		conn := "every connection"
		if g.Conn != "*" {
			name, ok := conns[g.Conn]
			if !ok {
				continue // a grant on a removed connection grants nothing
			}
			conn = "connection " + name
		}
		db := "every database"
		if g.DB != "*" {
			db = "database " + g.DB
		}
		if g.Collection != "" {
			db = "collection " + g.Collection + " in " + db
		}
		ri := roles[g.Role]
		out = append(out, accessLine{Role: cmp.Or(ri.Label, string(g.Role)), Description: ri.Description, Scope: db + " on " + conn})
	}
	return out
}

func (s *Server) handleUserActivity(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d := userActivityData{ID: id, LogsURL: logsURL("user", id)}
	u, err := s.store.GetUser(id)
	if err != nil && !errors.Is(err, auth.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	if d.Activity, err = s.store.UserActivity(id); err != nil {
		s.serverError(w, r, err)
		return
	}
	entries, _, err := s.store.ListAudit(auth.AuditFilter{UserID: id, PerPage: activityRecent})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Recent = logRows(entries)
	switch {
	case u != nil:
		d.User, d.Username = u, u.Username
		for _, g := range s.store.ListGroups() {
			if slices.Contains(u.Groups, g.ID) {
				d.Groups = append(d.Groups, g)
			}
		}
		d.Access = s.accessLines(u)
	case len(entries) > 0: // deleted accounts keep their history
		d.Username = entries[0].Username
	default:
		s.fail(w, r, http.StatusNotFound, "User not found.")
		return
	}
	d.FailedURL = d.LogsURL + "&failed=1"
	// Failed sign-ins carry only the typed name, never a user id.
	d.SignInsURL = logsURL("action", actLoginFailed) + "&" + url.Values{"q": {d.Username}}.Encode()
	for _, c := range d.Activity.ByAction {
		d.ByAction = append(d.ByAction, actionRow{
			Label: actionLabel(c.Action), Count: c.Count,
			URL: d.LogsURL + "&" + url.Values{"action": {c.Action}}.Encode(),
		})
	}
	s.render(w, r, http.StatusOK, "user_activity", View{
		Title:  d.Username,
		Crumbs: []Crumb{{Label: "Admin"}, {Label: "Users", URL: "/admin/users"}, {Label: d.Username}, {Label: "Activity"}},
		Data:   d,
	})
}
