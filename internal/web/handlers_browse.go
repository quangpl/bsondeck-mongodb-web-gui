package web

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/quangpl/mongoview/internal/auth"
	"github.com/quangpl/mongoview/internal/explorer"
)

type dashboardData struct {
	Info      *explorer.ServerInfo // administrator only
	Uptime    string
	Databases []dashboardDB
	TotalSize int64 // of the databases whose size is shown
	HasSize   bool
	CanCreate bool
}

type dashboardDB struct {
	explorer.DBInfo
	ShowSize bool // the user has dbStats on the whole database
}

type databaseData struct {
	Stats       *explorer.DBStats
	Collections []explorer.CollInfo
}

// browseSnapshot reads a collection or view for the audit log. It returns a nil info and ""
// when that fails; the operation being audited then reports the problem itself.
func (s *Server) browseSnapshot(r *http.Request, db, name string) (*explorer.CollInfo, string) {
	info, err := s.exp(r).CollInfo(r.Context(), db, name)
	if err != nil {
		return nil, ""
	}
	doc := bson.D{{Key: "type", Value: info.Type}}
	if info.Type != "view" {
		doc = append(doc, bson.E{Key: "documents", Value: info.Count})
	}
	if info.Options != "" {
		doc = append(doc, bson.E{Key: "options", Value: docsEJSON(info.Options)})
	}
	return info, explorer.ToJSON(doc, true)
}

func browseViewJSON(source, pipeline string) string {
	return explorer.ToJSON(bson.D{{Key: "viewOn", Value: source}, {Key: "pipeline", Value: docsEJSON(pipeline)}}, true)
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
	d := dashboardData{Databases: make([]dashboardDB, len(dbs)), CanCreate: browseCanCreateDB(u, c.ID)}
	for i, db := range dbs {
		d.Databases[i] = dashboardDB{DBInfo: db, ShowSize: u.Can(auth.ActDBStats, c.ID, db.Name, "")}
		if d.Databases[i].ShowSize {
			d.TotalSize += db.SizeOnDisk
			d.HasSize = true
		}
	}
	var sub string
	// Server info is decorative: a failure must not hide the database list.
	if u.IsAdmin() {
		if info, err := s.exp(r).ServerInfo(ctx); err == nil {
			d.Info = info
			d.Uptime = browseUptime(info.Uptime)
			sub = info.Host + " · MongoDB " + info.Version
		}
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
	a := auditFrom(r)
	a.Target = db
	if !s.can(w, r, auth.ActCreateCollection, db, coll) {
		return
	}
	if err := s.exp(r).CreateCollection(r.Context(), db, coll, explorer.CreateCollOpts{}); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	a.Summary = fmt.Sprintf("Created database %s with collection %s", db, coll)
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
	a := auditFrom(r)
	a.Target = db
	if refs, err := s.exp(r).CollectionNames(r.Context(), db); err == nil {
		names := make(bson.A, len(refs))
		for i, c := range refs {
			names[i] = c.Name
		}
		a.Before = explorer.ToJSON(bson.D{{Key: "collections", Value: names}}, true)
	}
	if err := s.exp(r).DropDatabase(r.Context(), db); err != nil {
		s.flashRedirect(w, r, dbURL(conn, db), "error", userMessage(err))
		return
	}
	a.Summary = "Dropped database " + db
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
		Collation:        strings.TrimSpace(r.FormValue("collation")),
		Clustered:        r.FormValue("clustered") != "",
	}
	a := auditFrom(r)
	a.Target = name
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
	a.Summary = fmt.Sprintf("Created collection %s.%s", db, name)
	_, a.After = s.browseSnapshot(r, db, name)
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
	a := auditFrom(r)
	a.Target = name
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
	a.Summary = fmt.Sprintf("Created view %s.%s on %s", db, name, source)
	a.After = browseViewJSON(source, pipeline)
	s.flashRedirect(w, r, collURL(conn, db, name), "success", fmt.Sprintf("View “%s” created on “%s”.", name, source))
}

type viewEditData struct {
	Source, Pipeline, Error string
	Sources                 []string // collections the user may read
}

// canEditView reports whether the user may change the view name, currently reading source.
func (s *Server) canEditView(r *http.Request, db, name, source string) bool {
	u, conn := s.user(r), s.connID(r)
	return u.Can(auth.ActCreateCollection, conn, db, "") && u.Can(auth.ActCreateCollection, conn, db, name) &&
		u.Can(auth.ActFind, conn, db, source)
}

// loadView enforces the privileges to edit the requested view and returns its definition.
// UpdateView only checks what the new definition reads, so everything else is checked here.
func (s *Server) loadView(w http.ResponseWriter, r *http.Request) (source, pipeline string, ok bool) {
	db, name := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActCreateCollection, db, "") || !s.can(w, r, auth.ActCreateCollection, db, name) {
		return "", "", false
	}
	source, pipeline, err := s.exp(r).ViewDefinition(r.Context(), db, name)
	if err != nil {
		s.serverError(w, r, err)
		return "", "", false
	}
	if u, conn := s.user(r), s.connID(r); !u.CanSeeCollection(conn, db, source) {
		// The usual message would name a collection the user must not learn about.
		s.fail(w, r, http.StatusForbidden, "Your account can't read the source collection of this view.")
		return "", "", false
	}
	if !s.can(w, r, auth.ActFind, db, source) {
		return "", "", false
	}
	return source, pipeline, true
}

func (s *Server) renderViewEdit(w http.ResponseWriter, r *http.Request, status int, d viewEditData) {
	db, name := r.PathValue("db"), r.PathValue("coll")
	refs, err := s.exp(r).CollectionNames(r.Context(), db)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	u, conn := s.user(r), s.connID(r)
	for _, c := range refs {
		if c.Name != name && u.Can(auth.ActFind, conn, db, c.Name) {
			d.Sources = append(d.Sources, c.Name)
		}
	}
	// Keep a source that no longer exists selected rather than silently switching to another one.
	if d.Source != "" && !slices.Contains(d.Sources, d.Source) && u.Can(auth.ActFind, conn, db, d.Source) {
		d.Sources = append(d.Sources, d.Source)
	}
	s.render(w, r, status, "view_edit", View{Title: name, Subtitle: "Change what this view reads and how it transforms it.", Crumbs: s.analysisCrumbs(r, "Edit view"), Data: d})
}

func (s *Server) handleEditView(w http.ResponseWriter, r *http.Request) {
	source, pipeline, ok := s.loadView(w, r)
	if !ok {
		return
	}
	s.renderViewEdit(w, r, http.StatusOK, viewEditData{Source: source, Pipeline: pipeline})
}

func (s *Server) handleUpdateView(w http.ResponseWriter, r *http.Request) {
	oldSource, oldPipeline, ok := s.loadView(w, r)
	if !ok {
		return
	}
	db, name := r.PathValue("db"), r.PathValue("coll")
	source := strings.TrimSpace(r.PostFormValue("source"))
	pipeline := r.PostFormValue("pipeline")
	if source != "" && !s.can(w, r, auth.ActFind, db, source) {
		return
	}
	a := auditFrom(r)
	a.Target, a.Before = name, browseViewJSON(oldSource, oldPipeline)
	a.After = browseViewJSON(source, pipeline)
	if err := s.exp(r).UpdateView(r.Context(), db, name, source, pipeline, s.policy(r, db)); err != nil {
		if !analysisInlineErr(err) {
			s.serverError(w, r, err)
			return
		}
		a.Failed, a.Error = true, userMessage(err)
		s.renderViewEdit(w, r, http.StatusBadRequest, viewEditData{Source: source, Pipeline: pipeline, Error: a.Error})
		return
	}
	a.Summary = fmt.Sprintf("Updated view %s.%s on %s", db, name, source)
	s.flashRedirect(w, r, collURL(s.connID(r), db, name), "success", fmt.Sprintf("View “%s” updated.", name))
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
	// Grants match by name, so the new name must not open up the data further.
	if act, gains := renameGains(s.user(r), conn, db, coll, to); gains && !s.can(w, r, act, db, coll) {
		return
	}
	// Views match their sources by name too: one the user can read would start showing this data.
	if u := s.user(r); !u.Can(auth.ActFind, conn, db, coll) {
		views, err := s.exp(r).ListCollections(r.Context(), db)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		readable := func(view string) bool { return u.Can(auth.ActFind, conn, db, view) }
		if viewExposes(views, to, readable) && !s.can(w, r, auth.ActFind, db, coll) {
			return
		}
	}
	a := auditFrom(r)
	a.Target = coll
	if err := s.exp(r).RenameCollection(r.Context(), db, coll, to); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	a.Summary = fmt.Sprintf("Renamed collection %s.%s to %s", db, coll, to)
	a.Before = explorer.ToJSON(bson.D{{Key: "name", Value: coll}}, true)
	a.After = explorer.ToJSON(bson.D{{Key: "name", Value: to}}, true)
	s.flashRedirect(w, r, collURL(conn, db, to), "success", fmt.Sprintf("Renamed “%s” to “%s”.", coll, to))
}

// renameGains returns a data action u holds on the name to but not on from.
func renameGains(u *auth.User, conn, db, from, to string) (auth.Action, bool) {
	for _, a := range []auth.Action{auth.ActFind, auth.ActInsert, auth.ActUpdate, auth.ActRemove} {
		if u.Can(a, conn, db, to) && !u.Can(a, conn, db, from) {
			return a, true
		}
	}
	return "", false
}

// viewExposes reports whether a view accepted by readable reads the namespace name,
// directly or through other views.
func viewExposes(colls []explorer.CollInfo, name string, readable func(string) bool) bool {
	reads := map[string][]string{} // view → the collections and views it reads
	for _, c := range colls {
		if c.Type != "view" {
			continue
		}
		refs := []string{c.ViewOn}
		if c.Pipeline != "" {
			p, err := explorer.ParseArray(c.Pipeline)
			if err != nil {
				refs = append(refs, name) // unreadable definition: assume the worst
			} else {
				refs = pipelineRefs(p, refs)
			}
		}
		reads[c.Name] = refs
	}
	reaches := []string{name}
	for i := 0; i < len(reaches); i++ {
		for view, refs := range reads {
			if slices.Contains(refs, reaches[i]) {
				if readable(view) {
					return true
				}
				reaches = append(reaches, view)
				delete(reads, view)
			}
		}
	}
	return false
}

// pipelineRefs appends the collections that $lookup, $unionWith and $graphLookup read,
// at any depth of v.
func pipelineRefs(v any, refs []string) []string {
	switch v := v.(type) {
	case bson.A:
		for _, e := range v {
			refs = pipelineRefs(e, refs)
		}
	case bson.D:
		for _, el := range v {
			key := ""
			switch el.Key {
			case "$lookup", "$graphLookup":
				key = "from"
			case "$unionWith":
				key = "coll"
				if c, ok := el.Value.(string); ok {
					refs = append(refs, c)
				}
			}
			if spec, ok := el.Value.(bson.D); ok && key != "" {
				for _, f := range spec {
					if c, ok := f.Value.(string); ok && f.Key == key {
						refs = append(refs, c)
					}
				}
			}
			refs = pipelineRefs(el.Value, refs)
		}
	}
	return refs
}

func (s *Server) handleDropCollection(w http.ResponseWriter, r *http.Request) {
	conn, db, coll := s.connID(r), r.PathValue("db"), r.PathValue("coll")
	back := dbURL(conn, db)
	if !s.can(w, r, auth.ActDropCollection, db, coll) {
		return
	}
	a := auditFrom(r)
	a.Target = coll
	info, before := s.browseSnapshot(r, db, coll)
	a.Before = before
	if err := s.exp(r).DropCollection(r.Context(), db, coll); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	switch {
	case info == nil:
		a.Summary = fmt.Sprintf("Dropped %s.%s", db, coll)
	case info.Type == "view":
		a.Summary = fmt.Sprintf("Dropped view %s.%s", db, coll)
	default:
		a.Summary = fmt.Sprintf("Dropped collection %s.%s (%s)", db, coll, docsPlural(info.Count, "document"))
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
