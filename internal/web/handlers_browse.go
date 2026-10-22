package web

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/quangpl/mongoview/internal/auth"
	"github.com/quangpl/mongoview/internal/explorer"
)

type dashboardData struct {
	Info      *explorer.ServerInfo
	Uptime    string
	Databases []explorer.DBInfo
	TotalSize int64
	CanCreate bool
}

type databaseData struct {
	Stats       *explorer.DBStats
	Collections []explorer.CollInfo
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := s.user(r)
	c := s.conn(r)
	dbs, err := s.visibleDatabases(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := dashboardData{Databases: dbs, CanCreate: browseCanCreateDB(u, c.ID)}
	for _, db := range dbs {
		d.TotalSize += db.SizeOnDisk
	}
	var sub string
	// Server info is decorative: a failure must not hide the database list.
	if info, err := s.exp(r).ServerInfo(ctx); err == nil {
		d.Info = info
		d.Uptime = browseUptime(info.Uptime)
		sub = info.Host + " · MongoDB " + info.Version
	}
	s.render(w, r, http.StatusOK, "dashboard", View{
		Title:    c.Name,
		Subtitle: sub,
		Crumbs:   []Crumb{{Label: "Connections", URL: "/"}, {Label: c.Name}},
		Data:     d,
	})
}

func (s *Server) handleCreateDatabase(w http.ResponseWriter, r *http.Request) {
	conn := s.connID(r)
	back := connURL(conn)
	db := strings.TrimSpace(r.FormValue("db"))
	coll := strings.TrimSpace(r.FormValue("collection"))
	if err := explorer.ValidateDBName(db); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	if err := explorer.ValidateCollName(coll); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	if !s.can(w, r, auth.ActCreateCollection, db, coll) {
		return
	}
	if err := s.exp(r).CreateCollection(r.Context(), db, coll, explorer.CreateCollOpts{}); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	s.flashRedirect(w, r, collURL(conn, db, coll), "success", fmt.Sprintf("Created %s.%s.", db, coll))
}

func (s *Server) handleDatabase(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := s.user(r)
	c := s.conn(r)
	db := r.PathValue("db")
	colls, err := s.visibleCollections(r, db)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := databaseData{Collections: colls}
	// dbStats reveals whole-database totals, so collection-scoped users don't get it; it is best effort otherwise.
	if u.Can(auth.ActDBStats, c.ID, db, "") {
		if st, err := s.exp(r).DBStats(ctx, db); err == nil {
			d.Stats = st
		}
	}
	s.render(w, r, http.StatusOK, "database", View{
		Title:  db,
		Crumbs: []Crumb{{Label: "Connections", URL: "/"}, {Label: c.Name, URL: connURL(c.ID)}, {Label: db}},
		Data:   d,
	})
}

func (s *Server) handleDropDatabase(w http.ResponseWriter, r *http.Request) {
	conn, db := s.connID(r), r.PathValue("db")
	if !s.can(w, r, auth.ActDropDatabase, db, "") {
		return
	}
	if err := s.exp(r).DropDatabase(r.Context(), db); err != nil {
		s.flashRedirect(w, r, dbURL(conn, db), "error", userMessage(err))
		return
	}
	s.flashRedirect(w, r, connURL(conn), "success", fmt.Sprintf("Database “%s” dropped.", db))
}

func (s *Server) handleCreateCollection(w http.ResponseWriter, r *http.Request) {
	conn, db := s.connID(r), r.PathValue("db")
	back := dbURL(conn, db)
	name := strings.TrimSpace(r.FormValue("name"))
	if err := explorer.ValidateCollName(name); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	if !s.can(w, r, auth.ActCreateCollection, db, name) {
		return
	}
	o := explorer.CreateCollOpts{
		Capped:           r.FormValue("capped") != "",
		TimeField:        strings.TrimSpace(r.FormValue("timeField")),
		MetaField:        strings.TrimSpace(r.FormValue("metaField")),
		Granularity:      r.FormValue("granularity"),
		Validator:        strings.TrimSpace(r.FormValue("validator")),
		ValidationLevel:  r.FormValue("validationLevel"),
		ValidationAction: r.FormValue("validationAction"),
	}
	var err error
	if o.Capped {
		if o.SizeBytes, err = browseInt(r, "size", "Size"); err == nil {
			o.MaxDocs, err = browseInt(r, "max", "Max documents")
		}
	}
	if err == nil {
		o.ExpireAfterSeconds, err = browseInt(r, "expireAfterSeconds", "Expire after")
	}
	if err == nil {
		err = s.exp(r).CreateCollection(r.Context(), db, name, o)
	}
	if err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	s.flashRedirect(w, r, collURL(conn, db, name), "success", fmt.Sprintf("Collection “%s” created.", name))
}

func (s *Server) handleCreateView(w http.ResponseWriter, r *http.Request) {
	conn, db := s.connID(r), r.PathValue("db")
	back := dbURL(conn, db)
	name := strings.TrimSpace(r.FormValue("name"))
	source := strings.TrimSpace(r.FormValue("source"))
	pipeline := r.FormValue("pipeline")
	if err := explorer.ValidateCollName(name); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	if source == "" {
		s.flashRedirect(w, r, back, "error", "Choose a source collection for the view.")
		return
	}
	if !s.can(w, r, auth.ActCreateCollection, db, name) || !s.can(w, r, auth.ActFind, db, source) {
		return
	}
	p, err := explorer.ParseArray(pipeline)
	if err == nil {
		err = explorer.CheckPipeline(p, s.policy(r, db))
	}
	if err == nil {
		err = s.exp(r).CreateView(r.Context(), db, name, source, pipeline)
	}
	if err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	s.flashRedirect(w, r, collURL(conn, db, name), "success", fmt.Sprintf("View “%s” created on “%s”.", name, source))
}

func (s *Server) handleRenameCollection(w http.ResponseWriter, r *http.Request) {
	conn, db, coll := s.connID(r), r.PathValue("db"), r.PathValue("coll")
	back := dbURL(conn, db)
	to := strings.TrimSpace(r.FormValue("to"))
	if err := explorer.ValidateCollName(to); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	if to == coll {
		s.flashRedirect(w, r, back, "info", "The name is unchanged.")
		return
	}
	if !s.can(w, r, auth.ActRenameCollection, db, coll) || !s.can(w, r, auth.ActRenameCollection, db, to) {
		return
	}
	if err := s.exp(r).RenameCollection(r.Context(), db, coll, to); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	s.flashRedirect(w, r, collURL(conn, db, to), "success", fmt.Sprintf("Renamed “%s” to “%s”.", coll, to))
}

func (s *Server) handleDropCollection(w http.ResponseWriter, r *http.Request) {
	conn, db, coll := s.connID(r), r.PathValue("db"), r.PathValue("coll")
	back := dbURL(conn, db)
	if !s.can(w, r, auth.ActDropCollection, db, coll) {
		return
	}
	if err := s.exp(r).DropCollection(r.Context(), db, coll); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	s.flashRedirect(w, r, back, "success", fmt.Sprintf("“%s” dropped.", coll))
}

// browseCanCreateDB reports whether u could create at least one collection somewhere on conn,
// which is the only way a new database comes into existence.
func browseCanCreateDB(u *auth.User, conn string) bool {
	if u.IsAdmin() {
		return true
	}
	for _, g := range u.Grants {
		if (g.Conn == conn || g.Conn == "*") && slices.Contains(g.Role.Actions(), auth.ActCreateCollection) {
			return true
		}
	}
	return false
}

func browseInt(r *http.Request, field, label string) (int64, error) {
	v := strings.TrimSpace(r.FormValue(field))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, &explorer.InputError{Msg: label + " must be a whole number ≥ 0."}
	}
	return n, nil
}

func browseUptime(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	h := int64(d.Hours())
	m := int64(d.Minutes()) % 60
	switch {
	case h >= 24:
		return fmt.Sprintf("%dd %dh", h/24, h%24)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm", m)
	default:
		return "< 1m"
	}
}
