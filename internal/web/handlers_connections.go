package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
)

// ---- home ----

type connCard struct {
	Ref            ConnRef
	Reachable      bool
	Version, Error string
	DBCount        int
	DBKnown        bool // false when listDatabases was refused or timed out
}

type connHomeData struct {
	Cards                             []connCard
	Admin                             bool
	Reachable, Unreachable, Databases int
}

// probeConn is best effort: connect within 3s, then gather version/databases within 2s.
func (s *Server) probeConn(ctx context.Context, u *auth.User, c auth.Connection) connCard {
	card := connCard{Ref: ConnRef{ID: c.ID, Name: c.Name, Host: connHosts(c.URI)}}
	gctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ex, err := s.pool.Get(gctx, c.ID, c.URI)
	if err != nil {
		card.Error = connErrFor(u, err, c)
		return card
	}
	ictx, cancel2 := context.WithTimeout(ctx, 2*time.Second)
	defer cancel2()
	info, err := ex.ServerInfo(ictx)
	var se mongo.ServerError
	switch {
	case err == nil:
		if u.IsAdmin() {
			card.Version = info.Version
		}
	case !errors.As(err, &se):
		// A cached client whose server went away still returns from pool.Get; only a server reply proves reachability.
		card.Error = connErrFor(u, err, c)
		return card
	}
	card.Reachable = true
	if dbs, err := ex.ListDatabases(ictx); err == nil {
		card.DBKnown = true
		for _, d := range dbs {
			if u.CanSeeDB(c.ID, d.Name) {
				card.DBCount++
			}
		}
	}
	return card
}

func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	u := s.user(r)
	var conns []auth.Connection
	for _, c := range s.store.ListConnections() {
		if u.CanSeeConn(c.ID) {
			conns = append(conns, c)
		}
	}
	d := connHomeData{Cards: make([]connCard, len(conns)), Admin: u.IsAdmin()}
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Go(func() { d.Cards[i] = s.probeConn(r.Context(), u, c) })
	}
	wg.Wait()
	for _, c := range d.Cards {
		if c.Reachable {
			d.Reachable++
		} else {
			d.Unreachable++
		}
		d.Databases += c.DBCount
	}
	sub := "Pick a connection to browse its databases."
	if d.Admin {
		sub = "Every MongoDB deployment configured in BsonDeck. Users only see connections their groups grant."
	}
	s.render(w, r, http.StatusOK, "home", View{Title: "Connections", Subtitle: sub, Data: d})
}

// ---- admin list ----

// connListRow deliberately carries no raw URI so templates can't leak credentials.
type connListRow struct {
	ID, Name, Redacted string
	Groups             int
	CreatedAt          time.Time
}

type connListData struct{ Rows []connListRow }

// connAdmin is a defensive re-check of the middleware admin gate.
func (s *Server) connAdmin(w http.ResponseWriter, r *http.Request) bool {
	if u := s.user(r); u == nil || !u.IsAdmin() {
		s.fail(w, r, http.StatusForbidden, "Only the administrator can manage connections.")
		return false
	}
	return true
}

// connGroupCounts counts groups with an explicit grant on each connection ("*" grants survive deletion, so they are excluded).
func (s *Server) connGroupCounts() map[string]int {
	counts := map[string]int{}
	for _, g := range s.store.ListGroups() {
		seen := map[string]bool{}
		for _, gr := range g.Grants {
			if gr.Conn != "*" && !seen[gr.Conn] {
				seen[gr.Conn] = true
				counts[gr.Conn]++
			}
		}
	}
	return counts
}

func (s *Server) handleConnections(w http.ResponseWriter, r *http.Request) {
	if !s.connAdmin(w, r) {
		return
	}
	counts := s.connGroupCounts()
	conns := s.store.ListConnections()
	d := connListData{Rows: make([]connListRow, len(conns))}
	for i, c := range conns {
		d.Rows[i] = connListRow{ID: c.ID, Name: c.Name, Redacted: c.RedactedURI(), Groups: counts[c.ID], CreatedAt: c.CreatedAt}
	}
	s.render(w, r, http.StatusOK, "connections", View{
		Title:    "Connections",
		Subtitle: "MongoDB deployments users can be granted access to. Connection strings are stored on this server and never shown in full.",
		Crumbs:   []Crumb{{Label: "Admin"}, {Label: "Connections"}},
		Data:     d,
	})
}

// ---- form ----

type connFormData struct {
	IsNew                bool
	ID, Name             string
	Redacted             string
	Error                string
	Groups               int
	CreatedAt, UpdatedAt time.Time
}

func (s *Server) renderConnForm(w http.ResponseWriter, r *http.Request, status int, f *connFormData) {
	if f.Error != "" {
		auditFrom(r).Error = f.Error
	}
	title, last := "New connection", "New"
	if !f.IsNew {
		title, last = "Edit connection", "Edit"
		if f.Name != "" {
			title, last = f.Name, f.Name
		}
		f.Groups = s.connGroupCounts()[f.ID]
	}
	s.render(w, r, status, "connection_form", View{
		Title:  title,
		Crumbs: []Crumb{{Label: "Admin"}, {Label: "Connections", URL: "/admin/connections"}, {Label: last}},
		Data:   f,
	})
}

// connAudit is the audit view of a connection; the password in the URI is masked.
func connAudit(c *auth.Connection) string {
	return auditJSON(struct {
		Name string `json:"name"`
		URI  string `json:"uri"`
	}{c.Name, c.RedactedURI()})
}

// auditConn points the audit entry of an admin page at the connection it changes.
func auditConn(r *http.Request, c *auth.Connection) *auditRecord {
	rec := auditFrom(r)
	rec.connID, rec.connName, rec.Target = c.ID, c.Name, c.Name
	return rec
}

func connReadForm(r *http.Request) *connFormData {
	return &connFormData{Name: strings.TrimSpace(r.PostFormValue("name"))}
}

func connIsUserError(err error) bool {
	return errors.Is(err, auth.ErrInvalidName) || errors.Is(err, auth.ErrNameTaken) || errors.Is(err, auth.ErrInvalidURI)
}

// connErrFor is what u is shown when c cannot be reached. The driver's text names addresses,
// DNS resolvers and local files, so only the administrator and the server log get it.
func connErrFor(u *auth.User, err error, c auth.Connection) string {
	detail := connErrText(err, c)
	slog.Warn("connect failed", "conn", c.Name, "err", detail)
	if !u.IsAdmin() {
		return "Ask the administrator to check this connection."
	}
	return detail
}

// connErrText turns a driver error into a sentence that never contains the raw connection string.
func connErrText(err error, c auth.Connection) string {
	if errors.Is(err, context.DeadlineExceeded) || mongo.IsTimeout(err) {
		return "No response in time. Check the host, port, and that this server can reach it."
	}
	msg := err.Error()
	if c.URI != "" {
		msg = strings.ReplaceAll(msg, c.URI, c.RedactedURI())
	}
	return msg
}

func (s *Server) loadConn(w http.ResponseWriter, r *http.Request) (*auth.Connection, bool) {
	c, err := s.store.GetConnection(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, auth.ErrNotFound) {
			s.fail(w, r, http.StatusNotFound, "Connection not found. It may have been deleted.")
		} else {
			s.serverError(w, r, err)
		}
		return nil, false
	}
	return c, true
}

func (s *Server) handleNewConnection(w http.ResponseWriter, r *http.Request) {
	if !s.connAdmin(w, r) {
		return
	}
	s.renderConnForm(w, r, http.StatusOK, &connFormData{IsNew: true})
}

func (s *Server) handleCreateConnection(w http.ResponseWriter, r *http.Request) {
	if !s.connAdmin(w, r) {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Invalid form submission.")
		return
	}
	f := connReadForm(r)
	f.IsNew = true
	rec := auditFrom(r)
	rec.Target, rec.Summary = f.Name, "Add connection "+f.Name
	c, err := s.store.CreateConnection(f.Name, strings.TrimSpace(r.PostFormValue("uri")))
	if err == nil {
		rec = auditConn(r, c)
		rec.After, rec.Summary = connAudit(c), "Added connection "+c.Name+" ("+connHosts(c.URI)+")"
		s.flashRedirect(w, r, "/admin/connections", "success", fmt.Sprintf("Connection %s added. Grant it to a group so users can open it.", f.Name))
		return
	}
	if !connIsUserError(err) {
		s.serverError(w, r, err)
		return
	}
	f.Error = userMessage(err)
	s.renderConnForm(w, r, http.StatusUnprocessableEntity, f)
}

func (s *Server) handleEditConnection(w http.ResponseWriter, r *http.Request) {
	if !s.connAdmin(w, r) {
		return
	}
	c, ok := s.loadConn(w, r)
	if !ok {
		return
	}
	s.renderConnForm(w, r, http.StatusOK, &connFormData{
		ID: c.ID, Name: c.Name,
		Redacted: c.RedactedURI(), CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
	})
}

func (s *Server) handleUpdateConnection(w http.ResponseWriter, r *http.Request) {
	if !s.connAdmin(w, r) {
		return
	}
	c, ok := s.loadConn(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Invalid form submission.")
		return
	}
	f := connReadForm(r)
	f.ID, f.Redacted, f.CreatedAt, f.UpdatedAt = c.ID, c.RedactedURI(), c.CreatedAt, c.UpdatedAt
	rec := auditConn(r, c)
	rec.Summary = "Update connection " + c.Name
	err := s.store.UpdateConnection(c.ID, f.Name, strings.TrimSpace(r.PostFormValue("uri")))
	if err == nil {
		s.pool.Drop(c.ID)
		updated, err := s.store.GetConnection(c.ID)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		var changes []string
		if updated.Name != c.Name {
			changes = append(changes, "renamed from "+c.Name)
		}
		if updated.URI != c.URI { // compared in memory only; the entry gets masked copies
			changes = append(changes, "changed the connection string")
		}
		rec = auditConn(r, updated)
		rec.Before, rec.After = connAudit(c), connAudit(updated)
		rec.Summary = "Updated connection " + updated.Name + ": " + cmp.Or(strings.Join(changes, "; "), "no changes")
		s.flashRedirect(w, r, "/admin/connections", "success", fmt.Sprintf("Saved changes to %s.", f.Name))
		return
	}
	if !connIsUserError(err) {
		s.serverError(w, r, err)
		return
	}
	f.Error = userMessage(err)
	s.renderConnForm(w, r, http.StatusUnprocessableEntity, f)
}

func (s *Server) handleDeleteConnection(w http.ResponseWriter, r *http.Request) {
	if !s.connAdmin(w, r) {
		return
	}
	c, ok := s.loadConn(w, r)
	if !ok {
		return
	}
	rec := auditConn(r, c)
	rec.Summary = "Delete connection " + c.Name
	if err := s.store.DeleteConnection(c.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	rec.Before, rec.Summary = connAudit(c), "Deleted connection "+c.Name
	s.pool.Drop(c.ID)
	s.flashRedirect(w, r, "/admin/connections", "success", fmt.Sprintf("Connection %s deleted. Its permissions were removed from every group.", c.Name))
}

// ---- JSON endpoints ----

type connTestResult struct {
	OK      bool   `json:"ok"`
	Version string `json:"version"`
	Host    string `json:"host"`
	Error   string `json:"error"`
}

func writeConnJSON(w http.ResponseWriter, v any) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	if !s.connAdmin(w, r) {
		return
	}
	rec := auditFrom(r)
	fail := func(msg string) { // failures are reported in the JSON body with status 200
		rec.Failed, rec.Error = true, msg
		writeConnJSON(w, connTestResult{Error: msg})
	}
	c := auth.Connection{URI: strings.TrimSpace(r.PostFormValue("uri"))}
	if id := r.PostFormValue("id"); id != "" {
		stored, err := s.store.GetConnection(id)
		switch {
		case err == nil:
			rec = auditConn(r, stored)
			if c.URI == "" {
				c = *stored
			}
		case c.URI == "":
			fail("This connection no longer exists. Reload the page.")
			return
		}
	}
	if c.URI == "" {
		fail("Enter a connection string to test.")
		return
	}
	hosts := cmp.Or(connHosts(c.URI), "an invalid connection string")
	rec.Target = cmp.Or(rec.Target, hosts)
	rec.Summary = "Tested the connection to " + hosts
	info, err := explorer.Probe(r.Context(), c.URI)
	if err != nil {
		fail(connErrText(err, c))
		return
	}
	writeConnJSON(w, connTestResult{OK: true, Version: info.Version, Host: info.Host})
}

func (s *Server) handleConnectionDatabases(w http.ResponseWriter, r *http.Request) {
	if !s.connAdmin(w, r) {
		return
	}
	names := []string{}
	if c, err := s.store.GetConnection(r.PathValue("id")); err == nil {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if ex, err := s.pool.Get(ctx, c.ID, c.URI); err == nil {
			if dbs, err := ex.ListDatabases(ctx); err == nil {
				for _, d := range dbs {
					names = append(names, d.Name)
				}
			}
		}
	}
	writeConnJSON(w, names)
}
