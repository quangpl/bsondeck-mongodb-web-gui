package web

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
)

// docsBase is embedded in every collection-scoped page's data.
type docsBase struct {
	Info   *explorer.CollInfo
	IsView bool
}

type docsQueryForm struct{ Filter, Project, Sort, Collation, Skip, Limit, MaxTimeMS string }

// Fields is the query bar as form values, for the save-favorite dialog.
func (f docsQueryForm) Fields() map[string]string {
	return map[string]string{
		"filter": f.Filter, "project": f.Project, "sort": f.Sort, "collation": f.Collation,
		"skip": f.Skip, "limit": f.Limit, "maxTimeMS": f.MaxTimeMS,
	}
}

type docsCollectionData struct {
	docsBase
	Q                                                                 docsQueryForm
	View                                                              string // table|json
	OptionsOpen                                                       bool
	Limits                                                            []int64
	LimitValue                                                        int64
	Page                                                              *explorer.Page
	Explain                                                           *explorer.Explain
	Error                                                             string
	Back                                                              string // current raw query, so row deletes return to the same page
	PrevURL, NextURL, TableURL, JSONURL, ResetURL, BulkURL, ExportURL string
	Saved                                                             savedPanel
	CanEditView                                                       bool
}

type docsDocData struct {
	docsBase
	New     bool
	Doc     *explorer.Doc // nil when New
	CloneOf string
	Input   string
	Error   string
	Action  string
}

type docsBulkData struct {
	docsBase
	Filter, Update                       string
	Upsert                               bool
	Count                                int64
	Counted                              bool
	CountError, UpdateError, DeleteError string
}

type docsImportData struct {
	docsBase
	Filter, Project, Sort, Collation, MaxTimeMS string
}

// docsLoad fetches the collection info every collection page needs (404 when missing).
func (s *Server) docsLoad(w http.ResponseWriter, r *http.Request) (docsBase, bool) {
	info, err := s.exp(r).CollInfo(r.Context(), r.PathValue("db"), r.PathValue("coll"))
	if err != nil {
		s.serverError(w, r, err)
		return docsBase{}, false
	}
	s.hideSource(r, r.PathValue("db"), info)
	return docsBase{Info: info, IsView: info.Type == "view"}, true
}

// docsCrumbs builds Connections / connection / db / coll, with coll linked only when more crumbs follow.
func (s *Server) docsCrumbs(r *http.Request, last ...Crumb) []Crumb {
	conn, db, coll := s.connID(r), r.PathValue("db"), r.PathValue("coll")
	c := []Crumb{
		{Label: "Connections", URL: "/"},
		{Label: s.conn(r).Name, URL: connURL(conn)},
		{Label: db, URL: dbURL(conn, db)},
		{Label: coll, URL: collURL(conn, db, coll)},
	}
	if len(last) == 0 {
		c[3].URL = ""
	}
	return append(c, last...)
}

// docsURL returns base plus v's non-empty params, with key overridden (removed when val is "").
func docsURL(base string, v url.Values, key, val string) string {
	q := url.Values{}
	for k, vs := range v {
		if len(vs) > 0 && vs[0] != "" {
			q[k] = vs
		}
	}
	if val == "" {
		q.Del(key)
	} else {
		q.Set(key, val)
	}
	if len(q) == 0 {
		return base
	}
	return base + "?" + q.Encode()
}

func docsBackURL(base, raw string) string {
	v, err := url.ParseQuery(raw)
	if err != nil {
		return base
	}
	return docsURL(base, v, "", "")
}

func docsInt(s, name string) (int64, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 {
		return 0, &explorer.InputError{Msg: name + " must be a whole number of 0 or more"}
	}
	return n, nil
}

func docsParseQuery(v url.Values) (explorer.Query, error) {
	skip, err := docsInt(v.Get("skip"), "Skip")
	if err != nil {
		return explorer.Query{}, err
	}
	limit, err := docsInt(v.Get("limit"), "Limit")
	if err != nil {
		return explorer.Query{}, err
	}
	maxTimeMS, err := docsInt(v.Get("maxTimeMS"), "Max time")
	if err != nil {
		return explorer.Query{}, err
	}
	return explorer.Query{
		Filter: v.Get("filter"), Project: v.Get("project"), Sort: v.Get("sort"), Collation: v.Get("collation"),
		Skip: skip, Limit: limit, MaxTimeMS: maxTimeMS,
	}, nil
}

// docsEJSON parses an Extended JSON object or array for an audit snapshot, keeping the text when it is neither.
func docsEJSON(s string) any {
	if strings.HasPrefix(strings.TrimSpace(s), "[") {
		if a, err := explorer.ParseArray(s); err == nil {
			return a
		}
	} else if d, err := explorer.ParseDoc(s); err == nil {
		return d
	}
	return s
}

// docsSnapshot reads a document for the audit log. Both results are empty when it can't be read;
// the operation being audited then reports the problem itself.
func (s *Server) docsSnapshot(r *http.Request, id string) (idText, json string) {
	doc, err := s.exp(r).GetDoc(r.Context(), r.PathValue("db"), r.PathValue("coll"), id)
	if err != nil {
		return "", ""
	}
	return doc.IDText, doc.JSON
}

// docsUserErr reports whether err is caused by user input (bad JSON, rejected query/write) and its message.
func docsUserErr(err error) (string, bool) {
	var ie *explorer.InputError
	if errors.As(err, &ie) {
		return ie.Msg, true
	}
	var se mongo.ServerError
	if errors.As(err, &se) {
		if isConnError(err) { // the driver reports these as server errors too
			return userMessage(err), true
		}
		return se.Error(), true
	}
	return "", false
}

func docsPlural(n int64, word string) string {
	s := strconv.FormatInt(n, 10) + " " + word
	if n != 1 {
		s += "s"
	}
	return s
}

func (s *Server) handleCollection(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	base, ok := s.docsLoad(w, r)
	if !ok {
		return
	}
	v := r.URL.Query()
	cu := collURL(s.connID(r), db, coll)
	d := docsCollectionData{
		docsBase: base,
		Q:        docsQueryForm{v.Get("filter"), v.Get("project"), v.Get("sort"), v.Get("collation"), v.Get("skip"), v.Get("limit"), v.Get("maxTimeMS")},
		View:     "table",
		Back:     r.URL.RawQuery,
	}
	if v.Get("view") == "json" {
		d.View = "json"
	}
	d.TableURL = docsURL(cu, v, "view", "")
	d.JSONURL = docsURL(cu, v, "view", "json")
	d.ResetURL = docsURL(cu, nil, "view", v.Get("view"))
	d.BulkURL = docsURL(cu+"/bulk", nil, "filter", strings.TrimSpace(d.Q.Filter))
	carry := url.Values{}
	for _, k := range []string{"filter", "project", "sort", "collation", "maxTimeMS"} {
		carry.Set(k, strings.TrimSpace(v.Get(k)))
	}
	d.ExportURL = docsURL(cu+"/import", carry, "", "")
	d.OptionsOpen = strings.TrimSpace(d.Q.Project+d.Q.Sort+d.Q.Collation+d.Q.Skip+d.Q.MaxTimeMS) != "" || (d.Q.Limit != "" && d.Q.Limit != "20")
	d.CanEditView = base.IsView && s.user(r).IsAdmin()

	q, err := docsParseQuery(v)
	d.LimitValue = q.Limit
	if d.LimitValue == 0 {
		d.LimitValue = 20
	}
	d.Limits = []int64{10, 20, 50, 100, 200, 500}
	if !slices.Contains(d.Limits, d.LimitValue) {
		d.Limits = append(d.Limits, d.LimitValue)
	}
	if err == nil {
		d.Page, err = s.exp(r).Find(r.Context(), db, coll, q)
	}
	if err == nil && v.Get("explain") != "" {
		d.Explain, err = s.exp(r).ExplainFind(r.Context(), db, coll, q)
	}
	status := http.StatusOK
	if err != nil {
		msg, ok := docsUserErr(err)
		if !ok {
			s.serverError(w, r, err)
			return
		}
		d.Error, status = msg, http.StatusBadRequest
	} else if sameOrigin(r) {
		s.recordFind(r, v)
	}
	if d.Saved, err = s.savedList(r, auth.SavedFind); err != nil {
		s.serverError(w, r, err)
		return
	}
	if p := d.Page; p != nil {
		if p.HasPrev {
			prev := ""
			if p.PrevSkip > 0 {
				prev = strconv.FormatInt(p.PrevSkip, 10)
			}
			d.PrevURL = docsURL(cu, v, "skip", prev)
		}
		if p.HasNext {
			d.NextURL = docsURL(cu, v, "skip", strconv.FormatInt(p.NextSkip, 10))
		}
	}
	s.render(w, r, status, "collection", View{Title: coll, Crumbs: s.docsCrumbs(r), Data: d})
}

func (s *Server) docsRenderDoc(w http.ResponseWriter, r *http.Request, status int, d docsDocData) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	last := Crumb{Label: "New document"}
	d.Action = collURL(s.connID(r), db, coll) + "/docs"
	if d.Doc != nil {
		last.Label = d.Doc.IDText
		d.Action = collURL(s.connID(r), db, coll) + "/d/" + d.Doc.ID
	}
	s.render(w, r, status, "document", View{Title: coll, Crumbs: s.docsCrumbs(r, last), Data: d})
}

func (s *Server) handleNewDoc(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActInsert, db, coll) {
		return
	}
	base, ok := s.docsLoad(w, r)
	if !ok {
		return
	}
	d := docsDocData{docsBase: base, New: true, Input: "{\n  \n}"}
	if id := r.URL.Query().Get("clone"); id != "" {
		if !s.can(w, r, auth.ActFind, db, coll) {
			return
		}
		doc, err := s.exp(r).GetDoc(r.Context(), db, coll, id)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		elems, err := doc.Raw.Elements()
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		// Values stay raw: decoding a whole document costs many times its size.
		body := bson.D{}
		for _, el := range elems {
			if el.Key() != "_id" {
				body = append(body, bson.E{Key: el.Key(), Value: el.Value()})
			}
		}
		d.Input, d.CloneOf = explorer.ToJSON(body, true), doc.IDText
	}
	s.docsRenderDoc(w, r, http.StatusOK, d)
}

func (s *Server) handleInsertDocs(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActInsert, db, coll) {
		return
	}
	base, ok := s.docsLoad(w, r)
	if !ok {
		return
	}
	input := r.FormValue("doc")
	a := auditFrom(r)
	ids, err := s.exp(r).InsertDocs(r.Context(), db, coll, input)
	if err != nil {
		msg, ok := docsUserErr(err)
		if !ok {
			s.serverError(w, r, err)
			return
		}
		a.Failed, a.Error = true, msg
		s.docsRenderDoc(w, r, http.StatusUnprocessableEntity, docsDocData{docsBase: base, New: true, Input: input, Error: msg})
		return
	}
	a.Summary = "Inserted " + docsPlural(int64(len(ids)), "document")
	if len(ids) == 1 {
		a.Target, a.After = s.docsSnapshot(r, ids[0])
	} else {
		a.After = input
	}
	cu := collURL(s.connID(r), db, coll)
	if len(ids) == 1 {
		s.flashRedirect(w, r, cu+"/d/"+ids[0], "success", "Document inserted")
		return
	}
	s.flashRedirect(w, r, cu, "success", "Inserted "+docsPlural(int64(len(ids)), "document"))
}

func (s *Server) handleDoc(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	base, ok := s.docsLoad(w, r)
	if !ok {
		return
	}
	doc, err := s.exp(r).GetDoc(r.Context(), db, coll, r.PathValue("id"))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.docsRenderDoc(w, r, http.StatusOK, docsDocData{docsBase: base, Doc: doc, Input: doc.JSON})
}

func (s *Server) handleSaveDoc(w http.ResponseWriter, r *http.Request) {
	db, coll, id := r.PathValue("db"), r.PathValue("coll"), r.PathValue("id")
	if !s.can(w, r, auth.ActUpdate, db, coll) {
		return
	}
	base, ok := s.docsLoad(w, r)
	if !ok {
		return
	}
	doc, err := s.exp(r).GetDoc(r.Context(), db, coll, id)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	a := auditFrom(r)
	a.Target, a.Before = doc.IDText, doc.JSON
	input := r.FormValue("doc")
	err = s.exp(r).ReplaceDoc(r.Context(), db, coll, id, input)
	if err == nil {
		a.Summary = "Updated document " + doc.IDText
		_, a.After = s.docsSnapshot(r, id)
		s.flashRedirect(w, r, collURL(s.connID(r), db, coll)+"/d/"+id, "success", "Document saved")
		return
	}
	msg, ok := docsUserErr(err)
	if !ok {
		s.serverError(w, r, err)
		return
	}
	a.Failed, a.Error, a.After = true, msg, input
	s.docsRenderDoc(w, r, http.StatusUnprocessableEntity, docsDocData{docsBase: base, Doc: doc, Input: input, Error: msg})
}

func (s *Server) handleDeleteDoc(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActRemove, db, coll) {
		return
	}
	back := docsBackURL(collURL(s.connID(r), db, coll), r.FormValue("back"))
	a := auditFrom(r)
	a.Target, a.Before = s.docsSnapshot(r, r.PathValue("id"))
	if err := s.exp(r).DeleteDoc(r.Context(), db, coll, r.PathValue("id")); err != nil {
		msg, ok := docsUserErr(err)
		if !ok {
			s.serverError(w, r, err)
			return
		}
		s.flashRedirect(w, r, back, "error", msg)
		return
	}
	a.Summary = "Deleted document " + a.Target
	s.flashRedirect(w, r, back, "success", "Document deleted")
}

func (s *Server) handleBulk(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.user(r).Can(auth.ActUpdate, s.connID(r), db, coll) && !s.can(w, r, auth.ActRemove, db, coll) {
		return
	}
	s.docsRenderBulk(w, r, http.StatusOK, docsBulkData{Filter: strings.TrimSpace(r.URL.Query().Get("filter"))})
}

func (s *Server) docsRenderBulk(w http.ResponseWriter, r *http.Request, status int, d docsBulkData) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	base, ok := s.docsLoad(w, r)
	if !ok {
		return
	}
	d.docsBase = base
	if d.Filter != "" && s.user(r).Can(auth.ActFind, s.connID(r), db, coll) {
		n, err := s.exp(r).Count(r.Context(), db, coll, d.Filter)
		if err != nil {
			msg, ok := docsUserErr(err)
			if !ok {
				s.serverError(w, r, err)
				return
			}
			d.CountError = msg
		} else {
			d.Count, d.Counted = n, true
		}
	}
	s.render(w, r, status, "bulk", View{Title: coll, Crumbs: s.docsCrumbs(r, Crumb{Label: "Bulk operations"}), Data: d})
}

func (s *Server) handleUpdateMany(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActUpdate, db, coll) {
		return
	}
	filter, update, upsert := strings.TrimSpace(r.FormValue("filter")), r.FormValue("update"), r.FormValue("upsert") != ""
	a := auditFrom(r)
	shown := cmp.Or(filter, "{}")
	res, err := s.exp(r).UpdateMany(r.Context(), db, coll, filter, update, upsert)
	if err != nil {
		msg, ok := docsUserErr(err)
		if !ok {
			s.serverError(w, r, err)
			return
		}
		a.Failed, a.Error, a.Summary = true, msg, "Update documents matching "+shown
		s.docsRenderBulk(w, r, http.StatusUnprocessableEntity, docsBulkData{Filter: filter, Update: update, Upsert: upsert, UpdateError: msg})
		return
	}
	a.Summary = fmt.Sprintf("Updated %s (matched %d) matching %s", docsPlural(res.Modified+res.Upserted, "document"), res.Matched, shown)
	a.After = explorer.ToJSON(bson.D{
		{Key: "filter", Value: docsEJSON(shown)}, {Key: "update", Value: docsEJSON(update)}, {Key: "upsert", Value: upsert},
		{Key: "matched", Value: res.Matched}, {Key: "modified", Value: res.Modified}, {Key: "upserted", Value: res.Upserted},
	}, true)
	msg := fmt.Sprintf("Matched %d, modified %d", res.Matched, res.Modified)
	if res.Upserted > 0 {
		msg += fmt.Sprintf(", upserted %d", res.Upserted)
	}
	s.flashRedirect(w, r, docsURL(collURL(s.connID(r), db, coll), nil, "filter", filter), "success", msg)
}

func (s *Server) handleDeleteMany(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActRemove, db, coll) {
		return
	}
	filter := strings.TrimSpace(r.FormValue("filter"))
	a := auditFrom(r)
	shown := cmp.Or(filter, "{}")
	n, err := s.exp(r).DeleteMany(r.Context(), db, coll, filter)
	if err != nil {
		msg, ok := docsUserErr(err)
		if !ok {
			s.serverError(w, r, err)
			return
		}
		a.Failed, a.Error, a.Summary = true, msg, "Delete documents matching "+shown
		s.docsRenderBulk(w, r, http.StatusUnprocessableEntity, docsBulkData{Filter: filter, DeleteError: msg})
		return
	}
	a.Summary = "Deleted " + docsPlural(n, "document") + " matching " + shown
	a.After = explorer.ToJSON(bson.D{{Key: "filter", Value: docsEJSON(shown)}, {Key: "deleted", Value: n}}, true)
	s.flashRedirect(w, r, docsURL(collURL(s.connID(r), db, coll), nil, "filter", filter), "success", "Deleted "+docsPlural(n, "document"))
}

func (s *Server) handleImportPage(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.user(r).Can(auth.ActInsert, s.connID(r), db, coll) && !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	base, ok := s.docsLoad(w, r)
	if !ok {
		return
	}
	v := r.URL.Query()
	d := docsImportData{
		docsBase: base, Filter: v.Get("filter"), Project: v.Get("project"), Sort: v.Get("sort"),
		Collation: v.Get("collation"), MaxTimeMS: v.Get("maxTimeMS"),
	}
	s.render(w, r, http.StatusOK, "import", View{Title: coll, Crumbs: s.docsCrumbs(r, Crumb{Label: "Import / Export"}), Data: d})
}

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActInsert, db, coll) {
		return
	}
	page := collURL(s.connID(r), db, coll) + "/import"
	if err := r.ParseMultipartForm(64 << 20); err != nil {
		s.flashRedirect(w, r, page, "error", "Could not read the upload: "+err.Error())
		return
	}
	format := r.FormValue("format")
	var src io.Reader
	name := "pasted data"
	if file, hdr, err := r.FormFile("file"); err == nil {
		defer file.Close()
		if hdr.Size > 0 {
			src, name = file, hdr.Filename
			if format == "" && strings.HasSuffix(strings.ToLower(hdr.Filename), ".csv") {
				format = "csv"
			}
		}
	}
	if src == nil {
		text := r.FormValue("text")
		if strings.TrimSpace(text) == "" {
			s.flashRedirect(w, r, page, "error", "Choose a file or paste data to import")
			return
		}
		src = strings.NewReader(text)
	}
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "csv" {
		s.flashRedirect(w, r, page, "error", "Unsupported import format")
		return
	}
	a := auditFrom(r)
	a.Target = name
	n, err := s.exp(r).Import(r.Context(), db, coll, src, format)
	a.Summary = fmt.Sprintf("Imported %s from %s (%s)", docsPlural(n, "document"), name, format)
	if err != nil {
		msg, ok := docsUserErr(err)
		if !ok {
			log.Printf("import %s.%s: %v", db, coll, err)
			msg = userMessage(err)
		}
		if n > 0 {
			msg = fmt.Sprintf("Imported %s, then stopped: %s", docsPlural(n, "document"), msg)
		}
		s.flashRedirect(w, r, page, "error", msg)
		return
	}
	s.flashRedirect(w, r, collURL(s.connID(r), db, coll), "success", "Imported "+docsPlural(n, "document"))
}

// docsLazyWriter sets download headers on the first write so failures before any output can still render an error page.
type docsLazyWriter struct {
	w           http.ResponseWriter
	ctype, disp string
	wrote       bool
}

func (x *docsLazyWriter) Write(p []byte) (int, error) {
	if !x.wrote {
		x.wrote = true
		h := x.w.Header()
		h.Set("Content-Type", x.ctype)
		h.Set("Content-Disposition", x.disp)
	}
	return x.w.Write(p)
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		// Not an export and not the user's doing, so nothing is recorded under their name.
		auditFrom(r).Skip = true
		http.Error(w, "Start exports from BsonDeck.", http.StatusForbidden)
		return
	}
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	v := r.URL.Query()
	q, err := docsParseQuery(v)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	format := v.Get("format")
	if format == "" {
		format = "json"
	}
	var ctype string
	switch format {
	case "json":
		ctype = "application/json"
	case "ndjson":
		ctype = "application/x-ndjson"
	case "csv":
		ctype = "text/csv; charset=utf-8"
	default:
		s.fail(w, r, http.StatusBadRequest, "Unsupported export format")
		return
	}
	a := auditFrom(r)
	a.Target = coll + "." + format
	a.Summary = fmt.Sprintf("Exported %s.%s as %s matching %s", db, coll, format, cmp.Or(strings.TrimSpace(q.Filter), "{}"))
	lw := &docsLazyWriter{w: w, ctype: ctype, disp: mime.FormatMediaType("attachment", map[string]string{"filename": a.Target})}
	bw := bufio.NewWriterSize(lw, 64<<10)
	err = s.exp(r).Export(r.Context(), db, coll, q, format, bw)
	if err == nil {
		err = bw.Flush()
	}
	if err != nil {
		if !lw.wrote {
			s.serverError(w, r, err)
			return
		}
		// Headers are already sent; a truncated download is the only signal left for the client.
		a.Failed, a.Error = true, userMessage(err)
		log.Printf("export %s.%s: %v", db, coll, err)
		return
	}
	if !lw.wrote {
		lw.Write(nil)
	}
}
