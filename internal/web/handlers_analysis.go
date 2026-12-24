package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/quangpl/mongoview/internal/auth"
	"github.com/quangpl/mongoview/internal/explorer"
)

// analysisColl loads the collection metadata every analysis page needs (view detection, counts).
func (s *Server) analysisColl(w http.ResponseWriter, r *http.Request) (*explorer.CollInfo, bool) {
	info, err := s.exp(r).CollInfo(r.Context(), r.PathValue("db"), r.PathValue("coll"))
	if err != nil {
		s.serverError(w, r, err)
		return nil, false
	}
	s.hideSource(r, r.PathValue("db"), info)
	return info, true
}

func (s *Server) analysisCrumbs(r *http.Request, page string) []Crumb {
	conn, db, coll := s.connID(r), r.PathValue("db"), r.PathValue("coll")
	return []Crumb{
		{Label: "Connections", URL: "/"},
		{Label: s.conn(r).Name, URL: connURL(conn)},
		{Label: db, URL: dbURL(conn, db)},
		{Label: coll, URL: collURL(conn, db, coll)},
		{Label: page},
	}
}

// analysisInlineErr reports whether err is something the user can fix by editing the form,
// so it is shown next to their input instead of replacing the page.
func analysisInlineErr(err error) bool {
	var ie *explorer.InputError
	var se mongo.ServerError
	return errors.As(err, &ie) || errors.As(err, &se)
}

// ---- Aggregations ----

const aggDefaultPipeline = "[\n  {\"$match\": {}}\n]"

var aggLimits = []int{20, 50, 100, 500, 1000}

type aggSnippet struct{ Stage, Desc, Text string }

var aggSnippets = []aggSnippet{
	{"$match", "Filter documents", `{"$match": {"field": "value"}}`},
	{"$project", "Include, exclude or compute fields", `{"$project": {"_id": 0, "field": 1}}`},
	{"$group", "Group by a key and accumulate", `{"$group": {"_id": "$field", "count": {"$sum": 1}}}`},
	{"$sort", "Sort documents", `{"$sort": {"field": -1}}`},
	{"$limit", "Keep the first N documents", `{"$limit": 10}`},
	{"$skip", "Skip the first N documents", `{"$skip": 10}`},
	{"$unwind", "One document per array element", `{"$unwind": {"path": "$arrayField", "preserveNullAndEmptyArrays": false}}`},
	{"$lookup", "Join another collection", `{"$lookup": {"from": "otherCollection", "localField": "field", "foreignField": "_id", "as": "joined"}}`},
	{"$addFields", "Add or overwrite fields", `{"$addFields": {"newField": "$field"}}`},
	{"$count", "Count documents", `{"$count": "total"}`},
	{"$facet", "Run several sub-pipelines", `{"$facet": {"byField": [{"$sortByCount": "$field"}], "total": [{"$count": "n"}]}}`},
	{"$bucket", "Group into ranges", `{"$bucket": {"groupBy": "$price", "boundaries": [0, 100, 500], "default": "other", "output": {"count": {"$sum": 1}}}}`},
	{"$sample", "Random sample", `{"$sample": {"size": 10}}`},
	{"$out", "Write results to a collection", `{"$out": "outputCollection"}`},
}

type aggregateData struct {
	Info        *explorer.CollInfo
	Pipeline    string
	Limit       int
	Limits      []int
	View        string // table|json
	Snippets    []aggSnippet
	Ran         bool
	Result      *explorer.AggResult
	Explain     *explorer.Explain
	Previewed   bool
	Stages      []explorer.StagePreview
	Error       string
	CanSaveView bool
	Saved       savedPanel
}

// Fields is the editor as form values, for the save-favorite dialog.
func (d aggregateData) Fields() map[string]string {
	return map[string]string{"pipeline": d.Pipeline, "limit": strconv.Itoa(d.Limit)}
}

func (s *Server) handleAggregate(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	info, ok := s.analysisColl(w, r)
	if !ok {
		return
	}
	d := aggregateData{
		Info:        info,
		Pipeline:    aggDefaultPipeline,
		Limit:       100,
		Limits:      aggLimits,
		View:        "table",
		Snippets:    aggSnippets,
		CanSaveView: s.user(r).Can(auth.ActCreateCollection, s.connID(r), db, ""),
	}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		d.Pipeline = r.PostFormValue("pipeline")
		if n, err := strconv.Atoi(r.PostFormValue("limit")); err == nil && slices.Contains(aggLimits, n) {
			d.Limit = n
		}
		if r.PostFormValue("view") == "json" {
			d.View = "json"
		}
		a := auditFrom(r)
		var err error
		switch r.PostFormValue("action") {
		case "edit": // back from the code export page: fill the editor, run nothing
			a.Skip = true
		case "explain":
			d.Ran, a.Summary = true, "Explained an aggregation pipeline"
			d.Explain, err = s.exp(r).ExplainAggregate(r.Context(), db, coll, d.Pipeline, s.policy(r, db))
		case "preview":
			d.Ran, a.Summary = true, "Previewed the stages of an aggregation pipeline"
			d.Stages, err = s.exp(r).PreviewStages(r.Context(), db, coll, d.Pipeline, s.policy(r, db), 0)
			d.Previewed = err == nil
		default:
			d.Ran, a.Summary = true, aggRunSummary(d.Pipeline)
			d.Result, err = s.exp(r).Aggregate(r.Context(), db, coll, d.Pipeline, s.policy(r, db), d.Limit)
			if err == nil {
				s.recordPipeline(r, d.Pipeline, d.Limit)
			}
		}
		if err != nil {
			if !analysisInlineErr(err) {
				s.serverError(w, r, err)
				return
			}
			d.Error = userMessage(err)
			a.Failed, a.Error = true, d.Error
			status = http.StatusBadRequest
		}
	} else if id := r.URL.Query().Get("saved"); id != "" {
		// Re-applying only fills the editor: a saved pipeline may end in $out or $merge.
		q, err := s.loadSaved(r, id, auth.SavedAggregate)
		var p aggPayload
		if err == nil {
			err = json.Unmarshal([]byte(q.Payload), &p)
		}
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.Pipeline = p.Pipeline
		if slices.Contains(aggLimits, p.Limit) {
			d.Limit = p.Limit
		}
	}
	var err error
	if d.Saved, err = s.savedList(r, auth.SavedAggregate); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, status, "aggregate", View{Title: coll, Subtitle: "Run aggregation pipelines and inspect how MongoDB executes them.", Crumbs: s.analysisCrumbs(r, "Aggregations"), Data: d})
}

// aggRunSummary describes a run for the audit log, naming what $out or $merge writes to.
// The stored pipeline text can be cut short, so the summary must not depend on it.
func aggRunSummary(pipeline string) string {
	summary := "Ran an aggregation pipeline"
	stages, err := explorer.ParseArray(pipeline)
	if err != nil {
		return summary
	}
	for _, st := range stages {
		stage, _ := st.(bson.D)
		for _, el := range stage {
			target := el.Value
			switch el.Key {
			case "$merge":
				if spec, ok := target.(bson.D); ok {
					target = aggField(spec, "into")
				}
			case "$out":
			default:
				continue
			}
			if spec, ok := target.(bson.D); ok {
				target = aggField(spec, "coll")
			}
			name, _ := target.(string)
			summary += " writing to " + clipMarked(name, maxAuditName) + " (" + el.Key + ")"
		}
	}
	return summary
}

func aggField(d bson.D, key string) any {
	for _, el := range d {
		if el.Key == key {
			return el.Value
		}
	}
	return nil
}

// ---- Schema ----

var schemaSizes = []int{100, 500, 1000, 5000}

type schemaRow struct {
	explorer.FieldStat
	Parent string // dotted prefix shown muted, e.g. "address."
	Leaf   string
}

type schemaData struct {
	Info       *explorer.CollInfo
	Filter     string
	Size       int
	Sizes      []int
	Sampled    int64
	Rows       []schemaRow
	JSONSchema string
	Truncated  bool // some field paths were left out
	Error      string
}

func (s *Server) handleSchema(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	info, ok := s.analysisColl(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	d := schemaData{Info: info, Filter: q.Get("filter"), Size: 1000, Sizes: schemaSizes}
	if n, err := strconv.Atoi(q.Get("size")); err == nil && slices.Contains(schemaSizes, n) {
		d.Size = n
	}
	status := http.StatusOK
	sc, err := s.exp(r).AnalyzeSchema(r.Context(), db, coll, d.Filter, d.Size)
	if err != nil {
		if !analysisInlineErr(err) {
			s.serverError(w, r, err)
			return
		}
		d.Error = userMessage(err)
		status = http.StatusBadRequest
	} else {
		d.Sampled, d.Truncated = sc.Sampled, sc.Truncated
		d.Rows = make([]schemaRow, len(sc.Fields))
		for i, f := range sc.Fields {
			cut := strings.LastIndex(f.Path, ".") + 1
			d.Rows[i] = schemaRow{FieldStat: f, Parent: f.Path[:cut], Leaf: f.Path[cut:]}
		}
		if len(d.Rows) > 0 {
			if d.JSONSchema, err = explorer.JSONSchema(sc); err != nil {
				s.serverError(w, r, err)
				return
			}
		}
	}
	s.render(w, r, status, "schema", View{Title: coll, Subtitle: "Field paths, presence and value types inferred from a document sample.", Crumbs: s.analysisCrumbs(r, "Schema"), Data: d})
}

// ---- Indexes ----

// indexSnapshot describes an index for the audit log; "" when it can't be read.
func (s *Server) indexSnapshot(r *http.Request, name string) string {
	list, err := s.exp(r).ListIndexes(r.Context(), r.PathValue("db"), r.PathValue("coll"))
	if err != nil {
		return ""
	}
	i := slices.IndexFunc(list, func(ix explorer.IndexInfo) bool { return ix.Name == name })
	if i < 0 {
		return ""
	}
	ix := list[i]
	doc := bson.D{
		{Key: "name", Value: ix.Name}, {Key: "keys", Value: docsEJSON(ix.Keys)},
		{Key: "unique", Value: ix.Unique}, {Key: "sparse", Value: ix.Sparse}, {Key: "hidden", Value: ix.Hidden},
	}
	if ix.TTL != nil {
		doc = append(doc, bson.E{Key: "expireAfterSeconds", Value: *ix.TTL})
	}
	if ix.Partial != "" {
		doc = append(doc, bson.E{Key: "partialFilterExpression", Value: docsEJSON(ix.Partial)})
	}
	return explorer.ToJSON(doc, true)
}

const idxDefaultKeys = "{\n  \"field\": 1\n}"

type indexesData struct {
	Info        *explorer.CollInfo
	Indexes     []explorer.IndexInfo
	DefaultKeys string
}

func (s *Server) handleIndexes(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActListIndexes, db, coll) {
		return
	}
	info, ok := s.analysisColl(w, r)
	if !ok {
		return
	}
	d := indexesData{Info: info, DefaultKeys: idxDefaultKeys}
	if info.Type != "view" {
		var err error
		if d.Indexes, err = s.exp(r).ListIndexes(r.Context(), db, coll); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.render(w, r, http.StatusOK, "indexes", View{Title: coll, Subtitle: "Indexes, their size and how often queries use them.", Crumbs: s.analysisCrumbs(r, "Indexes"), Data: d})
}

func (s *Server) handleCreateIndex(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActCreateIndex, db, coll) {
		return
	}
	back := collURL(s.connID(r), db, coll) + "/indexes"
	o := explorer.IndexOpts{
		Keys:    r.PostFormValue("keys"),
		Name:    strings.TrimSpace(r.PostFormValue("name")),
		Partial: strings.TrimSpace(r.PostFormValue("partial")),
		Unique:  r.PostFormValue("unique") != "",
		Sparse:  r.PostFormValue("sparse") != "",
		Hidden:  r.PostFormValue("hidden") != "",
	}
	if t := strings.TrimSpace(r.PostFormValue("ttl")); t != "" {
		n, err := strconv.ParseInt(t, 10, 64)
		if err != nil || n < 0 {
			s.flashRedirect(w, r, back, "error", "TTL must be a whole number of seconds.")
			return
		}
		o.TTLSeconds = n
	}
	// A unique index fails on duplicate values, which probes documents (more so with a partial filter).
	if o.Unique && !s.can(w, r, auth.ActFind, db, coll) {
		return
	}
	// A TTL index deletes documents.
	if o.TTLSeconds > 0 && !s.can(w, r, auth.ActRemove, db, coll) {
		return
	}
	a := auditFrom(r)
	a.Target = o.Name
	name, err := s.exp(r).CreateIndex(r.Context(), db, coll, o)
	if err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	a.Target, a.Summary = name, "Created index "+name+" on "+db+"."+coll
	a.After = s.indexSnapshot(r, name)
	s.flashRedirect(w, r, back, "success", "Index \""+name+"\" created.")
}

func (s *Server) handleDropIndex(w http.ResponseWriter, r *http.Request) {
	db, coll, name := r.PathValue("db"), r.PathValue("coll"), r.PathValue("name")
	if !s.can(w, r, auth.ActDropIndex, db, coll) {
		return
	}
	back := collURL(s.connID(r), db, coll) + "/indexes"
	a := auditFrom(r)
	a.Target, a.Before = name, s.indexSnapshot(r, name)
	if err := s.exp(r).DropIndex(r.Context(), db, coll, name); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	a.Summary = "Dropped index " + name + " on " + db + "." + coll
	s.flashRedirect(w, r, back, "success", "Index \""+name+"\" dropped.")
}

func (s *Server) handleHideIndex(w http.ResponseWriter, r *http.Request) {
	db, coll, name := r.PathValue("db"), r.PathValue("coll"), r.PathValue("name")
	if !s.can(w, r, auth.ActCollMod, db, coll) {
		return
	}
	back := collURL(s.connID(r), db, coll) + "/indexes"
	hidden := r.PostFormValue("hidden") == "true"
	a := auditFrom(r)
	a.Target, a.Before = name, s.indexSnapshot(r, name)
	if err := s.exp(r).SetIndexHidden(r.Context(), db, coll, name, hidden); err != nil {
		s.flashRedirect(w, r, back, "error", userMessage(err))
		return
	}
	a.After = s.indexSnapshot(r, name)
	msg := "Index \"" + name + "\" is visible to the query planner again."
	a.Summary = "Unhid index " + name + " on " + db + "." + coll
	if hidden {
		msg = "Index \"" + name + "\" hidden from the query planner."
		a.Summary = "Hid index " + name + " on " + db + "." + coll
	}
	s.flashRedirect(w, r, back, "success", msg)
}

// ---- Validation ----

const validationTemplate = `{
  "$jsonSchema": {
    "bsonType": "object",
    "required": ["name", "email"],
    "properties": {
      "name": {
        "bsonType": "string",
        "description": "must be a string and is required"
      },
      "email": {
        "bsonType": "string",
        "pattern": "^.+@.+$",
        "description": "must be an email address and is required"
      },
      "age": {
        "bsonType": "int",
        "minimum": 0,
        "description": "must be a non-negative integer"
      }
    }
  }
}`

type validationData struct {
	Info        *explorer.CollInfo
	Validation  explorer.Validation
	CanEdit     bool
	CanGenerate bool
	Generated   int64 // documents sampled for the unsaved rules in the editor
	Notice      string
	Error       string
	Template    string
}

// validationSampleSize is how many documents "Generate from data" reads.
const validationSampleSize = 1000

func validationJSON(v explorer.Validation) string {
	return explorer.ToJSON(bson.D{
		{Key: "validationLevel", Value: v.Level}, {Key: "validationAction", Value: v.Action},
		{Key: "validator", Value: docsEJSON(v.Validator)},
	}, true)
}

func (s *Server) renderValidation(w http.ResponseWriter, r *http.Request, status int, d validationData) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	d.CanEdit = s.user(r).Can(auth.ActCollMod, s.connID(r), db, coll)
	d.CanGenerate = d.CanEdit && s.user(r).Can(auth.ActFind, s.connID(r), db, coll)
	d.Template = validationTemplate
	s.render(w, r, status, "validation", View{Title: coll, Subtitle: "Rules every inserted or updated document must satisfy.", Crumbs: s.analysisCrumbs(r, "Validation"), Data: d})
}

func (s *Server) handleValidation(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActListCollections, db, coll) {
		return
	}
	info, ok := s.analysisColl(w, r)
	if !ok {
		return
	}
	d := validationData{Info: info}
	status := http.StatusOK
	if info.Type != "view" {
		got, err := s.exp(r).GetValidation(r.Context(), db, coll)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		d.Validation = *got
		if r.URL.Query().Get("generate") != "" {
			// Sampling reads documents, which viewing the rules does not require.
			if !s.can(w, r, auth.ActFind, db, coll) {
				return
			}
			sc, err := s.exp(r).AnalyzeSchema(r.Context(), db, coll, "", validationSampleSize)
			switch {
			case err != nil:
				if !analysisInlineErr(err) {
					s.serverError(w, r, err)
					return
				}
				d.Error, status = userMessage(err), http.StatusBadRequest
			case sc.Sampled == 0:
				d.Notice = "There are no documents to generate rules from yet."
			default:
				if d.Validation.Validator, err = explorer.JSONSchema(sc); err != nil {
					s.serverError(w, r, err)
					return
				}
				d.Generated = sc.Sampled
			}
		}
	}
	s.renderValidation(w, r, status, d)
}

func (s *Server) handleSaveValidation(w http.ResponseWriter, r *http.Request) {
	db, coll := r.PathValue("db"), r.PathValue("coll")
	if !s.can(w, r, auth.ActCollMod, db, coll) {
		return
	}
	info, ok := s.analysisColl(w, r)
	if !ok {
		return
	}
	if info.Type == "view" {
		s.fail(w, r, http.StatusBadRequest, "Validation rules are not available for views.")
		return
	}
	v := explorer.Validation{
		Validator: r.PostFormValue("validator"),
		Level:     r.PostFormValue("level"),
		Action:    r.PostFormValue("action"),
	}
	a := auditFrom(r)
	a.Target = coll
	if old, err := s.exp(r).GetValidation(r.Context(), db, coll); err == nil {
		a.Before = validationJSON(*old)
	}
	a.After = validationJSON(v)
	if err := s.exp(r).SetValidation(r.Context(), db, coll, v); err != nil {
		if !analysisInlineErr(err) {
			s.serverError(w, r, err)
			return
		}
		a.Failed, a.Error = true, userMessage(err)
		s.renderValidation(w, r, http.StatusBadRequest, validationData{Info: info, Validation: v, Error: a.Error})
		return
	}
	a.Summary = "Changed validation rules of " + db + "." + coll
	s.flashRedirect(w, r, collURL(s.connID(r), db, coll)+"/validation", "success", "Validation rules saved.")
}
