package explorer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Query is the user-facing query bar state. All document fields are Extended JSON strings.
// MaxTimeMS 0 means the default deadline (none for exports); see maxTime.
type Query struct {
	Filter, Project, Sort, Collation string
	Skip, Limit, MaxTimeMS           int64
}

const (
	defaultMaxTime = time.Minute
	maxMaxTime     = 10 * time.Minute
)

// maxTime turns a user-supplied maxTimeMS into an operation deadline.
func maxTime(ms int64) time.Duration {
	switch {
	case ms <= 0:
		return defaultMaxTime
	case ms >= maxMaxTime.Milliseconds():
		return maxMaxTime
	}
	return time.Duration(ms) * time.Millisecond
}

func (q *Query) normalize() {
	switch {
	case q.Limit <= 0:
		q.Limit = 20
	case q.Limit > 1000:
		q.Limit = 1000
	}
	if q.Skip < 0 {
		q.Skip = 0
	}
}

// Page is one page of query results plus pagination math for the UI.
type Page struct {
	Docs                         []Doc
	Columns                      []string
	Total                        int64
	Skip, Limit                  int64
	Took                         time.Duration
	HasPrev, HasNext             bool
	PrevSkip, NextSkip, From, To int64
	Truncated                    bool // the page was cut short at maxResultBytes
}

type parsedQuery struct {
	filter, project, sort, collDoc bson.D
	collation                      *options.Collation
}

func parseQuery(q Query) (*parsedQuery, error) {
	var pq parsedQuery
	var err error
	if pq.filter, err = ParseDoc(q.Filter); err != nil {
		return nil, fieldInputErr("Filter", err)
	}
	if pq.project, err = ParseDoc(q.Project); err != nil {
		return nil, fieldInputErr("Projection", err)
	}
	if pq.sort, err = ParseDoc(q.Sort); err != nil {
		return nil, fieldInputErr("Sort", err)
	}
	if pq.collDoc, pq.collation, err = parseCollation(q.Collation); err != nil {
		return nil, err
	}
	return &pq, nil
}

// parseCollation parses a collation document; empty input yields a nil collation.
func parseCollation(s string) (bson.D, *options.Collation, error) {
	d, err := ParseDoc(s)
	if err != nil {
		return nil, nil, fieldInputErr("Collation", err)
	}
	if len(d) == 0 {
		return d, nil, nil
	}
	raw, err := bson.Marshal(d)
	if err != nil {
		return nil, nil, &InputError{Msg: "Collation: " + err.Error()}
	}
	c := &options.Collation{}
	if err := bson.Unmarshal(raw, c); err != nil {
		return nil, nil, &InputError{Msg: "Collation: " + err.Error()}
	}
	if c.Locale == "" {
		return nil, nil, &InputError{Msg: `Collation: "locale" is required, e.g. {"locale": "en", "strength": 2}`}
	}
	return d, c, nil
}

func (pq *parsedQuery) findOptions() *options.FindOptionsBuilder {
	o := options.Find()
	if len(pq.project) > 0 {
		o.SetProjection(pq.project)
	}
	if len(pq.sort) > 0 {
		o.SetSort(pq.sort)
	}
	if pq.collation != nil {
		o.SetCollation(pq.collation)
	}
	return o
}

func (pq *parsedQuery) count(ctx context.Context, c *mongo.Collection) (int64, error) {
	if len(pq.filter) == 0 {
		return c.EstimatedDocumentCount(ctx)
	}
	o := options.Count()
	if pq.collation != nil {
		o.SetCollation(pq.collation)
	}
	return c.CountDocuments(ctx, pq.filter, o)
}

func fieldInputErr(field string, err error) error {
	var ie *InputError
	if errors.As(err, &ie) {
		return &InputError{Msg: field + ": " + ie.Msg}
	}
	return err
}

// asInputErr turns server-side rejections of user-supplied input (unknown operators, parse
// errors, duplicate keys, validation failures, time limits) into *InputError so the UI shows
// the server's explanation instead of a generic failure.
func asInputErr(err error) error {
	if err == nil {
		return nil
	}
	var ie *InputError
	if errors.As(err, &ie) {
		return err
	}
	var we mongo.WriteException
	if errors.As(err, &we) && len(we.WriteErrors) > 0 {
		return &InputError{Msg: we.WriteErrors[0].Message}
	}
	var bwe mongo.BulkWriteException
	if errors.As(err, &bwe) && len(bwe.WriteErrors) > 0 {
		return &InputError{Msg: bwe.WriteErrors[0].Message}
	}
	if mongo.IsTimeout(err) {
		return &InputError{Msg: "The operation exceeded its time limit. Narrow the filter, add an index, or raise the max time."}
	}
	var ce mongo.CommandError
	// 13 = Unauthorized: a server-side permission problem, not bad input.
	if errors.As(err, &ce) && ce.Code != 13 && !ce.HasErrorLabel("NetworkError") && ce.Message != "" {
		return &InputError{Msg: ce.Message}
	}
	return err
}

// maxResultBytes bounds the BSON buffered for one result; it exceeds the largest document.
const maxResultBytes = 32 << 20

// readRaws drains cur into owned copies. It stops after limit documents (when limit > 0)
// or before the copies would exceed budget bytes, and reports whether it left any behind.
func readRaws(ctx context.Context, cur *mongo.Cursor, limit, budget int) ([]bson.Raw, bool, error) {
	defer cur.Close(context.WithoutCancel(ctx))
	var out []bson.Raw
	for cur.Next(ctx) {
		budget -= len(cur.Current)
		if limit > 0 && len(out) == limit || budget < 0 {
			return out, true, nil
		}
		out = append(out, slices.Clone(cur.Current))
	}
	return out, false, cur.Err()
}

func docsFrom(raws []bson.Raw, columns []string) []Doc {
	docs := make([]Doc, len(raws))
	budget := indentPageSize
	for i, r := range raws {
		docs[i] = docFrom(r, budget > 0, columns)
		budget -= len(docs[i].JSON)
	}
	return docs
}

func (e *Explorer) Find(ctx context.Context, db, coll string, q Query) (*Page, error) {
	q.normalize()
	pq, err := parseQuery(q)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, maxTime(q.MaxTimeMS))
	defer cancel()
	c := e.Client.Database(db).Collection(coll)

	start := time.Now()
	cur, err := c.Find(ctx, pq.filter, pq.findOptions().SetSkip(q.Skip).SetLimit(q.Limit))
	if err != nil {
		return nil, asInputErr(err)
	}
	raws, truncated, err := readRaws(ctx, cur, 0, maxResultBytes)
	if err != nil {
		return nil, asInputErr(err)
	}
	took := time.Since(start)

	total, err := pq.count(ctx, c)
	if err != nil {
		return nil, asInputErr(err)
	}
	n := int64(len(raws))
	columns := Columns(raws, 12)
	p := &Page{
		Docs:     docsFrom(raws, columns),
		Columns:  columns,
		Total:    max(total, q.Skip+n), // estimated counts can lag behind
		Skip:     q.Skip,
		Limit:    q.Limit,
		Took:     took,
		HasPrev:  q.Skip > 0,
		PrevSkip: max(0, q.Skip-q.Limit),
		NextSkip: q.Skip + q.Limit,
		To:       q.Skip + n,

		Truncated: truncated,
	}
	if truncated {
		p.NextSkip = p.To // don't skip over the documents that did not fit
	}
	p.HasNext = p.To < p.Total
	if n > 0 {
		p.From = q.Skip + 1
	}
	return p, nil
}

func (e *Explorer) Count(ctx context.Context, db, coll, filter string) (int64, error) {
	f, err := ParseDoc(filter)
	if err != nil {
		return 0, fieldInputErr("Filter", err)
	}
	ctx, cancel := context.WithTimeout(ctx, defaultMaxTime)
	defer cancel()
	n, err := e.Client.Database(db).Collection(coll).CountDocuments(ctx, f)
	return n, asInputErr(err)
}

func (e *Explorer) GetDoc(ctx context.Context, db, coll, id string) (*Doc, error) {
	idv, err := DecodeID(id)
	if err != nil {
		return nil, err
	}
	raw, err := e.Client.Database(db).Collection(coll).FindOne(ctx, bson.D{{Key: "_id", Value: idv}}).Raw()
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	d := DocFrom(raw)
	return &d, nil
}

func (e *Explorer) InsertDocs(ctx context.Context, db, coll, input string) ([]string, error) {
	arr, err := ParseArray(input)
	if err != nil {
		return nil, err
	}
	if len(arr) == 0 {
		return nil, &InputError{Msg: "Nothing to insert: provide a document or an array of documents."}
	}
	for i, v := range arr {
		switch v.(type) {
		case bson.D, bson.M, bson.Raw:
		default:
			return nil, &InputError{Msg: fmt.Sprintf("Item %d is not a document.", i+1)}
		}
	}
	res, err := e.Client.Database(db).Collection(coll).InsertMany(ctx, arr)
	if err != nil {
		return nil, asInputErr(err)
	}
	ids := make([]string, len(res.InsertedIDs))
	for i, id := range res.InsertedIDs {
		ids[i] = EncodeID(id)
	}
	return ids, nil
}

func (e *Explorer) ReplaceDoc(ctx context.Context, db, coll, id, input string) error {
	idv, err := DecodeID(id)
	if err != nil {
		return err
	}
	doc, err := ParseDoc(input)
	if err != nil {
		return err
	}
	// Drop a matching _id so type drift from the JSON round trip (int64 → int32) can't alter it.
	if i := slices.IndexFunc(doc, func(el bson.E) bool { return el.Key == "_id" }); i >= 0 {
		if !idEqual(doc[i].Value, idv) {
			return &InputError{Msg: "The _id field cannot be changed. Remove it or keep the original value; use Clone to copy a document under a new _id."}
		}
		doc = slices.Delete(doc, i, i+1)
	}
	res, err := e.Client.Database(db).Collection(coll).ReplaceOne(ctx, bson.D{{Key: "_id", Value: idv}}, doc)
	if err != nil {
		return asInputErr(err)
	}
	if res.MatchedCount == 0 {
		return ErrNotFound
	}
	return nil
}

func idEqual(a, b any) bool {
	ra, err1 := bson.Marshal(bson.D{{Key: "_id", Value: a}})
	rb, err2 := bson.Marshal(bson.D{{Key: "_id", Value: b}})
	if err1 != nil || err2 != nil {
		return false
	}
	va, vb := bson.Raw(ra).Lookup("_id"), bson.Raw(rb).Lookup("_id")
	if va.Equal(vb) {
		return true
	}
	fa, okA := va.AsFloat64OK()
	fb, okB := vb.AsFloat64OK()
	return okA && okB && fa == fb
}

func (e *Explorer) DeleteDoc(ctx context.Context, db, coll, id string) error {
	idv, err := DecodeID(id)
	if err != nil {
		return err
	}
	res, err := e.Client.Database(db).Collection(coll).DeleteOne(ctx, bson.D{{Key: "_id", Value: idv}})
	if err != nil {
		return asInputErr(err)
	}
	if res.DeletedCount == 0 {
		return ErrNotFound
	}
	return nil
}

type UpdateResult struct{ Matched, Modified, Upserted int64 }

func (e *Explorer) UpdateMany(ctx context.Context, db, coll, filter, update string, upsert bool) (*UpdateResult, error) {
	f, err := ParseDoc(filter)
	if err != nil {
		return nil, fieldInputErr("Filter", err)
	}
	var upd any
	if strings.HasPrefix(strings.TrimSpace(update), "[") {
		arr, err := ParseArray(update)
		if err != nil {
			return nil, fieldInputErr("Update", err)
		}
		if len(arr) == 0 {
			return nil, &InputError{Msg: "Update pipeline is empty."}
		}
		upd = arr
	} else {
		d, err := ParseDoc(update)
		if err != nil {
			return nil, fieldInputErr("Update", err)
		}
		if len(d) == 0 {
			return nil, &InputError{Msg: `Update is empty. Example: {"$set": {"status": "active"}}`}
		}
		for _, el := range d {
			if !strings.HasPrefix(el.Key, "$") {
				return nil, &InputError{Msg: fmt.Sprintf(`update must use operators like $set (found field %q). Example: {"$set": {%q: …}}`, el.Key, el.Key)}
			}
		}
		upd = d
	}
	res, err := e.Client.Database(db).Collection(coll).UpdateMany(ctx, f, upd, options.UpdateMany().SetUpsert(upsert))
	if err != nil {
		return nil, asInputErr(err)
	}
	return &UpdateResult{Matched: res.MatchedCount, Modified: res.ModifiedCount, Upserted: res.UpsertedCount}, nil
}

func (e *Explorer) DeleteMany(ctx context.Context, db, coll, filter string) (int64, error) {
	f, err := ParseDoc(filter)
	if err != nil {
		return 0, fieldInputErr("Filter", err)
	}
	res, err := e.Client.Database(db).Collection(coll).DeleteMany(ctx, f)
	if err != nil {
		return 0, asInputErr(err)
	}
	return res.DeletedCount, nil
}

type ExplainSummary struct {
	Stage, IndexName                                       string
	NReturned, DocsExamined, KeysExamined, ExecutionMillis int64
}

type Explain struct {
	Summary ExplainSummary
	Plan    *PlanStage // nil when the output has no recognizable plan
	JSON    string
}

func (e *Explorer) ExplainFind(ctx context.Context, db, coll string, q Query) (*Explain, error) {
	q.normalize()
	pq, err := parseQuery(q)
	if err != nil {
		return nil, err
	}
	find := bson.D{{Key: "find", Value: coll}, {Key: "filter", Value: pq.filter}}
	if len(pq.project) > 0 {
		find = append(find, bson.E{Key: "projection", Value: pq.project})
	}
	if len(pq.sort) > 0 {
		find = append(find, bson.E{Key: "sort", Value: pq.sort})
	}
	if q.Skip > 0 {
		find = append(find, bson.E{Key: "skip", Value: q.Skip})
	}
	find = append(find, bson.E{Key: "limit", Value: q.Limit})
	if len(pq.collDoc) > 0 {
		find = append(find, bson.E{Key: "collation", Value: pq.collDoc})
	}
	ctx, cancel := context.WithTimeout(ctx, maxTime(q.MaxTimeMS))
	defer cancel()
	return e.runExplain(ctx, db, find, "executionStats")
}

func (e *Explorer) runExplain(ctx context.Context, db string, cmd bson.D, verbosity string) (*Explain, error) {
	raw, err := e.Client.Database(db).RunCommand(ctx, bson.D{
		{Key: "explain", Value: cmd},
		{Key: "verbosity", Value: verbosity},
	}).Raw()
	if err != nil {
		return nil, asInputErr(err)
	}
	return &Explain{Summary: explainSummary(raw), Plan: explainPlan(raw), JSON: ToJSON(raw, true)}, nil
}

// explainRoot finds the sub-document holding queryPlanner/executionStats across the output
// shapes of find, aggregate ($cursor stage) and sharded explains.
func explainRoot(out bson.Raw) bson.Raw {
	if _, ok := out.Lookup("queryPlanner").DocumentOK(); ok {
		return out
	}
	if stages, ok := out.Lookup("stages").ArrayOK(); ok {
		if first, err := stages.IndexErr(0); err == nil {
			if d, ok := first.DocumentOK(); ok {
				if c, ok := d.Lookup("$cursor").DocumentOK(); ok {
					return c
				}
			}
		}
	}
	if shards, ok := out.Lookup("shards").DocumentOK(); ok {
		if elems, err := shards.Elements(); err == nil && len(elems) > 0 {
			if d, ok := elems[0].Value().DocumentOK(); ok {
				return explainRoot(d)
			}
		}
	}
	return out
}

func explainSummary(out bson.Raw) ExplainSummary {
	root := explainRoot(out)
	plan, _ := root.Lookup("queryPlanner", "winningPlan").DocumentOK()
	var s ExplainSummary
	s.Stage, s.IndexName = explainScan(plan)
	if s.Stage == "" {
		s.Stage, _ = plan.Lookup("stage").StringValueOK()
	}
	if s.Stage == "" {
		s.Stage, _ = plan.Lookup("queryPlan", "stage").StringValueOK()
	}
	if s.Stage == "" {
		if stages, ok := out.Lookup("stages").ArrayOK(); ok {
			if first, err := stages.IndexErr(0); err == nil {
				if d, ok := first.DocumentOK(); ok {
					if el, err := d.IndexErr(0); err == nil {
						s.Stage = el.Key()
					}
				}
			}
		}
	}
	stats, _ := root.Lookup("executionStats").DocumentOK()
	s.NReturned = rawInt(stats.Lookup("nReturned"))
	s.DocsExamined = rawInt(stats.Lookup("totalDocsExamined"))
	s.KeysExamined = rawInt(stats.Lookup("totalKeysExamined"))
	s.ExecutionMillis = rawInt(stats.Lookup("executionTimeMillis"))
	return s
}

// explainScan walks a plan tree depth-first for the access stage (index or collection scan).
func explainScan(plan bson.Raw) (stage, index string) {
	if len(plan) == 0 {
		return "", ""
	}
	if st, _ := plan.Lookup("stage").StringValueOK(); strings.Contains(st, "SCAN") || st == "IDHACK" || strings.HasPrefix(st, "EXPRESS") {
		index, _ = plan.Lookup("indexName").StringValueOK()
		return st, index
	}
	for _, key := range []string{"queryPlan", "inputStage", "winningPlan"} {
		if d, ok := plan.Lookup(key).DocumentOK(); ok {
			if st, ix := explainScan(d); st != "" {
				return st, ix
			}
		}
	}
	for _, key := range []string{"inputStages", "shards"} {
		arr, ok := plan.Lookup(key).ArrayOK()
		if !ok {
			continue
		}
		vals, _ := arr.Values()
		for _, v := range vals {
			if d, ok := v.DocumentOK(); ok {
				if st, ix := explainScan(d); st != "" {
					return st, ix
				}
			}
		}
	}
	return "", ""
}

func rawInt(v bson.RawValue) int64 {
	n, _ := v.AsInt64OK()
	return n
}

type TypeStat struct {
	Type    string
	Count   int64
	Percent float64
}

type FieldStat struct {
	Path    string
	Depth   int
	Count   int64
	Percent float64
	Types   []TypeStat
	Samples []string

	parent int // bytes of Path before the field's own name, including the joining dot
}

type Schema struct {
	Sampled   int64
	Fields    []FieldStat
	Truncated bool // some field paths were left out
}

const (
	schemaMaxDepth     = 4
	schemaMaxParent    = 1024 // bytes; longer paths are not descended into
	schemaMaxFields    = 5000
	schemaMaxPathBytes = 4 << 20 // nested paths repeat their parents' names
)

// schemaAcc collects the field statistics of the sampled documents.
type schemaAcc struct {
	fields    map[string]*FieldStat
	pathBytes int
	truncated bool
}

func (e *Explorer) AnalyzeSchema(ctx context.Context, db, coll, filter string, sampleSize int) (*Schema, error) {
	if sampleSize <= 0 {
		sampleSize = 1000
	}
	sampleSize = min(sampleSize, 10000)
	f, err := ParseDoc(filter)
	if err != nil {
		return nil, fieldInputErr("Filter", err)
	}
	pipeline := bson.A{}
	if len(f) > 0 {
		pipeline = append(pipeline, bson.D{{Key: "$match", Value: f}})
	}
	pipeline = append(pipeline, bson.D{{Key: "$sample", Value: bson.D{{Key: "size", Value: sampleSize}}}})
	cur, err := e.Client.Database(db).Collection(coll).Aggregate(ctx, pipeline, options.Aggregate().SetAllowDiskUse(true))
	if err != nil {
		return nil, asInputErr(err)
	}
	defer cur.Close(context.WithoutCancel(ctx))

	acc := &schemaAcc{fields: map[string]*FieldStat{}}
	var sampled int64
	for cur.Next(ctx) {
		sampled++
		schemaWalk(acc, cur.Current, "", 0)
	}
	if err := cur.Err(); err != nil {
		return nil, asInputErr(err)
	}

	s := &Schema{Sampled: sampled, Fields: make([]FieldStat, 0, len(acc.fields)), Truncated: acc.truncated}
	for _, fs := range acc.fields {
		fs.Percent = pct(fs.Count, sampled)
		for i := range fs.Types {
			fs.Types[i].Percent = pct(fs.Types[i].Count, fs.Count)
		}
		slices.SortStableFunc(fs.Types, func(a, b TypeStat) int { return int(b.Count - a.Count) })
		s.Fields = append(s.Fields, *fs)
	}
	// Segment-wise so "a.b" stays right under "a" even when "a-x" exists.
	slices.SortFunc(s.Fields, func(a, b FieldStat) int {
		return slices.Compare(strings.Split(a.Path, "."), strings.Split(b.Path, "."))
	})
	return s, nil
}

func pct(n, of int64) float64 {
	if of == 0 {
		return 0
	}
	return float64(n) * 100 / float64(of)
}

func schemaWalk(acc *schemaAcc, doc bson.Raw, prefix string, depth int) {
	elems, err := doc.Elements()
	if err != nil {
		return
	}
	for _, el := range elems {
		path := prefix + el.Key()
		v := el.Value()
		fs := acc.fields[path]
		if fs == nil {
			if len(acc.fields) >= schemaMaxFields || acc.pathBytes+len(path) > schemaMaxPathBytes {
				acc.truncated = true
				continue
			}
			acc.pathBytes += len(path)
			fs = &FieldStat{Path: path, Depth: depth, parent: len(prefix)}
			acc.fields[path] = fs
		}
		fs.Count++
		t := schemaTypeName(v.Type)
		if i := slices.IndexFunc(fs.Types, func(ts TypeStat) bool { return ts.Type == t }); i >= 0 {
			fs.Types[i].Count++
		} else {
			fs.Types = append(fs.Types, TypeStat{Type: t, Count: 1})
		}
		switch v.Type {
		case bson.TypeEmbeddedDocument:
			if depth+1 >= schemaMaxDepth {
				break
			}
			if len(path) > schemaMaxParent {
				acc.truncated = true
			} else {
				schemaWalk(acc, v.Document(), path+".", depth+1)
			}
		case bson.TypeArray:
		default:
			if len(fs.Samples) < 3 {
				if sample := truncateRunes(ToJSON(v, false), 40); !slices.Contains(fs.Samples, sample) {
					fs.Samples = append(fs.Samples, sample)
				}
			}
		}
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func schemaTypeName(t bson.Type) string {
	switch t {
	case bson.TypeDouble:
		return "double"
	case bson.TypeString:
		return "string"
	case bson.TypeEmbeddedDocument:
		return "object"
	case bson.TypeArray:
		return "array"
	case bson.TypeBinary:
		return "binData"
	case bson.TypeUndefined:
		return "undefined"
	case bson.TypeObjectID:
		return "objectId"
	case bson.TypeBoolean:
		return "bool"
	case bson.TypeDateTime:
		return "date"
	case bson.TypeNull:
		return "null"
	case bson.TypeRegex:
		return "regex"
	case bson.TypeDBPointer:
		return "dbPointer"
	case bson.TypeJavaScript, bson.TypeCodeWithScope:
		return "javascript"
	case bson.TypeSymbol:
		return "symbol"
	case bson.TypeInt32:
		return "int"
	case bson.TypeTimestamp:
		return "timestamp"
	case bson.TypeInt64:
		return "long"
	case bson.TypeDecimal128:
		return "decimal"
	case bson.TypeMinKey:
		return "minKey"
	case bson.TypeMaxKey:
		return "maxKey"
	}
	return t.String()
}
