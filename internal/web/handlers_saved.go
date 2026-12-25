package web

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/auth"
	"github.com/quangpl/bsondeck-mongodb-web-gui/internal/explorer"
)

// Query history, favorites and "export to language". Everything stored is scoped to the
// signed-in user and the connection/database/collection of the request.

// savedFindKeys are the query-bar fields of the documents page, in display order.
var savedFindKeys = []string{"filter", "project", "sort", "collation", "skip", "limit", "maxTimeMS"}

type aggPayload struct {
	Pipeline string `json:"pipeline"`
	Limit    int    `json:"limit,omitempty"`
}

func newAggPayload(pipeline string, limit int) aggPayload {
	return aggPayload{Pipeline: strings.TrimSpace(strings.ReplaceAll(pipeline, "\r\n", "\n")), Limit: limit}
}

// findValues keeps the query-bar fields that differ from their defaults.
func findValues(get func(string) string) url.Values {
	v := url.Values{}
	for _, k := range savedFindKeys {
		s := strings.TrimSpace(get(k))
		if s == "" || s == "{}" || (k == "limit" && s == "20") || (k != "limit" && s == "0") {
			continue
		}
		v.Set(k, s)
	}
	return v
}

type savedItem struct {
	Name, Preview, URL, DeleteURL string
	At                            time.Time
}

type savedPanel struct {
	Back               string // raw query of the documents page, restored after a delete
	Favorites, History []savedItem
}

func (s *Server) savedQuery(r *http.Request, kind, name string, payload any) (auth.SavedQuery, error) {
	b, err := json.Marshal(payload)
	return auth.SavedQuery{
		UserID: s.user(r).ID, ConnID: s.connID(r), DB: r.PathValue("db"), Collection: r.PathValue("coll"),
		Kind: kind, Name: name, Payload: string(b),
	}, err
}

// recordHistory remembers a successful run. History is a convenience, so a failure is only logged.
func (s *Server) recordHistory(r *http.Request, kind string, payload any) {
	q, err := s.savedQuery(r, kind, "", payload)
	if err == nil {
		err = s.store.AddHistory(q)
	}
	if err != nil && !errors.Is(err, auth.ErrPayloadTooLarge) {
		slog.Error("record query history", "err", err)
	}
}

// recordFind records a documents-page query unless it is the default "everything" query.
// The page offset is not part of the entry, so paging does not add history.
func (s *Server) recordFind(r *http.Request, params url.Values) {
	v := findValues(params.Get)
	if !v.Has("filter") && !v.Has("project") && !v.Has("sort") && !v.Has("collation") {
		return
	}
	v.Del("skip")
	s.recordHistory(r, auth.SavedFind, v)
}

func (s *Server) recordPipeline(r *http.Request, pipeline string, limit int) {
	switch strings.Join(strings.Fields(pipeline), "") {
	case "", "[]", `[{"$match":{}}]`:
		return
	}
	s.recordHistory(r, auth.SavedAggregate, newAggPayload(pipeline, limit))
}

// loadSaved returns the user's saved query id if it belongs to the request's collection
// (and to kind, unless kind is ""); auth.ErrNotFound otherwise.
func (s *Server) loadSaved(r *http.Request, id, kind string) (*auth.SavedQuery, error) {
	q, err := s.store.GetSaved(s.user(r).ID, id)
	if err != nil {
		return nil, err
	}
	if q.ConnID != s.connID(r) || q.DB != r.PathValue("db") || q.Collection != r.PathValue("coll") || (kind != "" && q.Kind != kind) {
		return nil, auth.ErrNotFound
	}
	return q, nil
}

func (s *Server) savedList(r *http.Request, kind string) (savedPanel, error) {
	favorites, history, err := s.store.ListSaved(s.user(r).ID, s.connID(r), r.PathValue("db"), r.PathValue("coll"), kind)
	if err != nil {
		return savedPanel{}, err
	}
	cu := collURL(s.connID(r), r.PathValue("db"), r.PathValue("coll"))
	items := func(list []auth.SavedQuery) []savedItem {
		out := make([]savedItem, 0, len(list))
		for _, q := range list {
			it := savedItem{Name: q.Name, At: q.UpdatedAt, DeleteURL: cu + "/saved/" + url.PathEscape(q.ID) + "/delete"}
			if kind == auth.SavedAggregate {
				var p aggPayload
				if json.Unmarshal([]byte(q.Payload), &p) != nil {
					continue
				}
				it.Preview = truncate(strings.Join(strings.Fields(p.Pipeline), " "), 200)
				it.URL = cu + "/aggregate?saved=" + url.QueryEscape(q.ID)
			} else {
				var v url.Values
				if json.Unmarshal([]byte(q.Payload), &v) != nil {
					continue
				}
				var parts []string
				for _, k := range savedFindKeys {
					if x := v.Get(k); x != "" {
						parts = append(parts, k+" "+x)
					}
				}
				it.Preview = truncate(strings.Join(parts, " · "), 200)
				if it.Preview == "" {
					it.Preview = "All documents"
				}
				it.URL = docsURL(cu, v, "", "")
			}
			out = append(out, it)
		}
		return out
	}
	p := savedPanel{Favorites: items(favorites), History: items(history)}
	if kind == auth.SavedFind {
		p.Back = r.URL.RawQuery
	}
	return p, nil
}

func (s *Server) handleSaveQuery(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	cu := collURL(s.connID(r), db, coll)
	var payload any
	var back string
	kind := r.PostFormValue("kind")
	switch kind {
	case auth.SavedFind:
		v := findValues(r.PostFormValue)
		payload, back = v, docsURL(cu, v, "", "")
	case auth.SavedAggregate:
		limit, _ := strconv.Atoi(r.PostFormValue("limit"))
		payload, back = newAggPayload(r.PostFormValue("pipeline"), limit), cu+"/aggregate"
	default:
		s.fail(w, r, http.StatusBadRequest, "Unknown query kind.")
		return
	}
	q, err := s.savedQuery(r, kind, r.PostFormValue("name"), payload)
	if err == nil {
		q, err = s.store.SaveFavorite(q)
	}
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidName), errors.Is(err, auth.ErrPayloadTooLarge), errors.Is(err, auth.ErrTooManyFavorites):
			s.flashRedirect(w, r, back, "error", err.Error())
		default:
			s.serverError(w, r, err)
		}
		return
	}
	a := auditFrom(r)
	a.Target, a.After = q.Name, q.Payload
	a.Summary = "Saved favorite “" + q.Name + "”"
	if kind == auth.SavedAggregate {
		back += "?saved=" + url.QueryEscape(q.ID)
	}
	s.flashRedirect(w, r, back, "success", "Saved “"+q.Name+"” to favorites.")
}

func (s *Server) handleDeleteSavedQuery(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	q, err := s.loadSaved(r, r.PathValue("sid"), "")
	if err == nil {
		err = s.store.DeleteSaved(q.UserID, q.ID)
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	msg := "History entry deleted."
	if q.Name != "" {
		msg = "Favorite “" + q.Name + "” deleted."
	}
	a := auditFrom(r)
	a.Target, a.Before, a.Summary = q.Name, q.Payload, msg
	cu := collURL(s.connID(r), db, coll)
	back := cu + "/aggregate"
	if q.Kind == auth.SavedFind {
		back = docsBackURL(cu, r.PostFormValue("back"))
	}
	s.flashRedirect(w, r, back, "success", msg)
}

type codeData struct {
	Kind, Lang, Code, Error string
	Fields                  map[string]string // the query being exported, resubmitted on language change
	BackURL                 string            // documents page; aggregations post the pipeline back instead
	IsView                  bool
}

func (codeData) Languages() any { return explorer.CodeLanguages }

// handleQueryCode renders the posted query or pipeline as driver code. It reads nothing
// but requires the same privileges as running it.
func (s *Server) handleQueryCode(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	info, ok := s.analysisColl(w, r)
	if !ok {
		return
	}
	d := codeData{Kind: r.PostFormValue("kind"), Lang: r.PostFormValue("lang"), Fields: map[string]string{}, IsView: info.Type == "view"}
	if d.Lang == "" {
		d.Lang = "shell"
	}
	var err error
	switch d.Kind {
	case auth.SavedFind:
		for _, k := range savedFindKeys {
			if v := r.PostFormValue(k); v != "" {
				d.Fields[k] = v
			}
		}
		d.BackURL = docsURL(collURL(s.connID(r), db, coll), findValues(r.PostFormValue), "", "")
		var q explorer.Query
		if q, err = docsParseQuery(r.PostForm); err == nil {
			d.Code, err = explorer.FindCode(d.Lang, db, coll, q)
		}
	case auth.SavedAggregate:
		pipeline := r.PostFormValue("pipeline")
		d.Fields["pipeline"], d.Fields["limit"] = pipeline, r.PostFormValue("limit")
		var p bson.A
		if p, err = explorer.ParseArray(pipeline); err == nil {
			err = explorer.CheckPipeline(p, s.policy(r, db))
		}
		if err == nil {
			d.Code, err = explorer.AggregateCode(d.Lang, db, coll, pipeline)
		}
	default:
		s.fail(w, r, http.StatusBadRequest, "Unknown query kind.")
		return
	}
	status := http.StatusOK
	if err != nil {
		if !analysisInlineErr(err) {
			s.serverError(w, r, err)
			return
		}
		d.Error, status = userMessage(err), http.StatusBadRequest
	}
	s.render(w, r, status, "code", View{Title: coll, Subtitle: "Run the same query from your own code.", Crumbs: s.analysisCrumbs(r, "Export code"), Data: d})
}
