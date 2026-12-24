package explorer

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// ModelField is one field path of a collection in the data model.
type ModelField struct {
	Name, Path string
	Depth      int
	Type       string // dominant type, or "a | b"
	Percent    float64
	Ref        string // referenced collection, "" if none
}

// ModelCollection is one entity of the data model.
type ModelCollection struct {
	Name, Type string
	Sampled    int64
	Fields     []ModelField
	Hidden     int // fields left out
	Error      string
}

// ModelRelation is an inferred reference from a field to another collection's _id.
type ModelRelation struct {
	From, Field /* dotted path */, To string
	Many                              bool // field is an array
	Matched, Checked                  int
}

// DataModel is what sampling a database says about its collections and how they relate.
type DataModel struct {
	Collections []ModelCollection
	Relations   []ModelRelation
	Omitted     int  // collections over the cap
	Partial     bool // some references could not be checked
}

const (
	modelMaxColls      = 30
	modelSampleSize    = 100
	modelMaxFields     = 60
	modelMaxPath       = 256 // bytes; fields with longer paths are left out
	modelMaxCandidates = 100 // reference fields followed per collection
	modelMaxValues     = 20  // distinct values checked per reference field
	modelMaxValueBytes = 128 // longer strings are not treated as ids
	modelMaxLookups    = 300
	modelParallel      = 4
	modelTimeout       = 30 * time.Second
)

// DataModel samples the collections and time series among colls and infers the
// references between them. The caller passes only collections the user may read.
// A collection that can't be read carries an Error; the call itself fails only
// when ctx is done.
func (e *Explorer) DataModel(ctx context.Context, db string, colls []CollRef) (*DataModel, error) {
	colls, omitted := modelSelect(colls)
	m := &DataModel{Collections: make([]ModelCollection, len(colls)), Omitted: omitted}
	targets := make([]string, len(colls))
	for i, c := range colls {
		targets[i] = c.Name
	}

	bounded, cancel := context.WithTimeout(ctx, modelTimeout)
	defer cancel()

	refs := make([]*refCollector, len(colls))
	var wg sync.WaitGroup
	sem := make(chan struct{}, modelParallel)
	for i, c := range colls {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			m.Collections[i], refs[i] = e.modelCollection(bounded, db, c, targets)
		}()
	}
	wg.Wait()

	m.Relations, m.Partial = inferRelations(colls, refs, func(target string, values []bson.RawValue) (int, error) {
		return e.countIDs(bounded, db, target, values)
	})
	m.Partial = m.Partial || bounded.Err() != nil
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	setRefs(m)
	return m, nil
}

// modelSelect keeps collections and time series, sorted by name and capped.
func modelSelect(colls []CollRef) (kept []CollRef, omitted int) {
	for _, c := range colls {
		if (c.Type == "collection" || c.Type == "timeseries") && !strings.HasPrefix(c.Name, "system.") {
			kept = append(kept, c)
		}
	}
	slices.SortFunc(kept, func(a, b CollRef) int { return strings.Compare(a.Name, b.Name) })
	if n := len(kept) - modelMaxColls; n > 0 {
		return kept[:modelMaxColls], n
	}
	return kept, 0
}

func (e *Explorer) modelCollection(ctx context.Context, db string, c CollRef, targets []string) (ModelCollection, *refCollector) {
	mc := ModelCollection{Name: c.Name, Type: c.Type}
	acc := &schemaAcc{fields: map[string]*FieldStat{}}
	refs := newRefCollector(targets)
	err := func() error {
		pipeline := bson.A{bson.D{{Key: "$sample", Value: bson.D{{Key: "size", Value: modelSampleSize}}}}}
		cur, err := e.Client.Database(db).Collection(c.Name).Aggregate(ctx, pipeline, options.Aggregate().SetAllowDiskUse(true))
		if err != nil {
			return err
		}
		defer cur.Close(context.WithoutCancel(ctx))
		for cur.Next(ctx) {
			mc.Sampled++
			schemaWalk(acc, cur.Current, "", 0)
			refs.walk(cur.Current, "", 0)
		}
		return cur.Err()
	}()
	if err != nil {
		mc.Sampled = 0
		mc.Error = "Could not read this collection."
		if errors.Is(err, context.DeadlineExceeded) {
			mc.Error = "Reading this collection took too long."
		}
		return mc, nil
	}
	mc.Fields, mc.Hidden = modelFields(acc, mc.Sampled)
	return mc, refs
}

// modelFields orders the sampled field paths, _id first, and caps them.
func modelFields(acc *schemaAcc, sampled int64) (fields []ModelField, hidden int) {
	type entry struct {
		stat *FieldStat
		segs []string
	}
	all := make([]entry, 0, len(acc.fields))
	for _, fs := range acc.fields {
		if len(fs.Path) > modelMaxPath {
			hidden++
			continue
		}
		all = append(all, entry{fs, strings.Split(fs.Path, ".")})
	}
	notID := func(e entry) int {
		if e.segs[0] == "_id" {
			return 0
		}
		return 1
	}
	// Segment-wise so "a.b" stays right under "a" even when "a-x" exists.
	slices.SortFunc(all, func(a, b entry) int {
		return cmp.Or(notID(a)-notID(b), slices.Compare(a.segs, b.segs))
	})
	if n := len(all) - modelMaxFields; n > 0 {
		all, hidden = all[:modelMaxFields], hidden+n
	}
	fields = make([]ModelField, len(all))
	for i, e := range all {
		fs := e.stat
		fields[i] = ModelField{
			Name:    fs.Path[fs.parent:],
			Path:    fs.Path,
			Depth:   fs.Depth,
			Type:    modelType(fs),
			Percent: pct(fs.Count, sampled),
		}
	}
	return fields, hidden
}

// modelType names the type of at least 90% of a field's non-null values,
// else the most common ones joined with " | ".
func modelType(fs *FieldStat) string {
	types := slices.Clone(fs.Types)
	total := fs.Count
	if len(types) > 1 {
		types = slices.DeleteFunc(types, func(t TypeStat) bool {
			if t.Type != "null" {
				return false
			}
			total -= t.Count
			return true
		})
	}
	slices.SortStableFunc(types, func(a, b TypeStat) int { return cmp.Compare(b.Count, a.Count) })
	if len(types) == 0 {
		return ""
	}
	if types[0].Count*10 >= total*9 {
		return types[0].Type
	}
	names := make([]string, min(len(types), 3))
	for i := range names {
		names[i] = types[i].Type
	}
	return strings.Join(names, " | ")
}

// ---- reference candidates ----

// refCandidate is a field that may hold ids of another collection.
type refCandidate struct {
	path   string
	named  []int // indexes of the targets whose name matches the field
	values []bson.RawValue
	many   bool
	oid    bool // holds ObjectIds, so it is worth trying against any target
}

// refCollector gathers, from sampled documents, a few values of every field that
// may be a reference.
type refCollector struct {
	targets []string // folded collection names
	byPath  map[string]*refCandidate
	names   map[string]nameMatch // by field name
	dropped bool                 // a candidate was over the cap
}

type nameMatch struct {
	targets  []int
	suffixed bool
}

func newRefCollector(targets []string) *refCollector {
	folded := make([]string, len(targets))
	for i, t := range targets {
		folded[i] = foldName(t)
	}
	return &refCollector{targets: folded, byPath: map[string]*refCandidate{}, names: map[string]nameMatch{}}
}

func (c *refCollector) walk(doc bson.Raw, prefix string, depth int) {
	elems, err := doc.Elements()
	if err != nil {
		return
	}
	for _, el := range elems {
		key, v := el.Key(), el.Value()
		// Checked before any concatenation: a key can be megabytes long.
		if (depth == 0 && key == "_id") || len(prefix)+len(key) > modelMaxPath {
			continue
		}
		path := prefix + key
		switch v.Type {
		case bson.TypeEmbeddedDocument:
			if depth+1 < schemaMaxDepth {
				c.walk(v.Document(), path+".", depth+1)
			}
		case bson.TypeArray:
			values, err := v.Array().Values()
			if err != nil {
				continue
			}
			for _, item := range values {
				c.add(path, key, item, true)
			}
		default:
			c.add(path, key, v, false)
		}
	}
}

func (c *refCollector) add(path, key string, v bson.RawValue, many bool) {
	switch v.Type {
	case bson.TypeObjectID, bson.TypeInt32, bson.TypeInt64:
	case bson.TypeString:
		if len(v.Value) <= 5 || len(v.Value) > modelMaxValueBytes+5 { // length prefix and NUL
			return
		}
	case bson.TypeBinary:
		if sub, _, ok := v.BinaryOK(); !ok || (sub != bson.TypeBinaryUUID && sub != bson.TypeBinaryUUIDOld) || len(v.Value) != 21 {
			return
		}
	default:
		return
	}

	var match nameMatch
	if v.Type != bson.TypeObjectID {
		match = c.match(key)
		// A bare "orders: 3" is a count, not a reference.
		isInt := v.Type == bson.TypeInt32 || v.Type == bson.TypeInt64
		if len(match.targets) == 0 || (isInt && !match.suffixed) {
			return
		}
	}

	cand := c.byPath[path]
	if cand == nil {
		if len(c.byPath) >= modelMaxCandidates {
			c.dropped = true
			return
		}
		if v.Type == bson.TypeObjectID {
			match = c.match(key)
		}
		cand = &refCandidate{path: path, named: match.targets}
		c.byPath[path] = cand
	}
	cand.many = cand.many || many
	cand.oid = cand.oid || v.Type == bson.TypeObjectID
	if len(cand.values) >= modelMaxValues ||
		slices.ContainsFunc(cand.values, func(o bson.RawValue) bool { return o.Type == v.Type && bytes.Equal(o.Value, v.Value) }) {
		return
	}
	// v points into the cursor's buffer.
	cand.values = append(cand.values, bson.RawValue{Type: v.Type, Value: bytes.Clone(v.Value)})
}

func (c *refCollector) match(field string) nameMatch {
	if m, ok := c.names[field]; ok {
		return m
	}
	var m nameMatch
	base, suffixed := refBase(field)
	m.suffixed = suffixed
	if base != "" {
		for i, t := range c.targets {
			if sameName(base, t) {
				m.targets = append(m.targets, i)
			}
		}
	}
	if len(c.names) < schemaMaxFields {
		c.names[field] = m
	}
	return m
}

// refBase strips an id suffix from a field name and folds what is left.
func refBase(field string) (base string, suffixed bool) {
	for _, s := range []string{"_ids", "_id", "Ids", "IDs", "Id", "ID"} {
		if rest, ok := strings.CutSuffix(field, s); ok {
			return foldName(rest), true
		}
	}
	return foldName(field), false
}

var nameSeparators = strings.NewReplacer("_", "", "-", "", " ", "")

// foldName makes snake_case, kebab-case and camelCase spellings equal.
func foldName(s string) string {
	return strings.ToLower(nameSeparators.Replace(s))
}

// sameName reports whether two folded names are equal up to an English plural.
func sameName(a, b string) bool {
	if len(a) > len(b) {
		a, b = b, a
	}
	if a == "" {
		return false
	}
	if a == b || b == a+"s" || b == a+"es" {
		return true
	}
	stem, ok := strings.CutSuffix(a, "y")
	return ok && b == stem+"ies"
}

// ---- verification ----

// inferRelations checks candidates against their targets; lookup returns how
// many of the values are _ids in the target. Name-matched targets are tried for
// every field before ObjectId fields are tried against the rest, so the lookup
// cap cuts the guesses first. partial reports that something went unchecked.
func inferRelations(colls []CollRef, refs []*refCollector, lookup func(target string, values []bson.RawValue) (int, error)) (out []ModelRelation, partial bool) {
	type pending struct {
		from string
		*refCandidate
		to      int // index of the best target so far
		matched int // 0 while none
	}
	var all []*pending
	for i, c := range refs {
		if c == nil {
			continue
		}
		partial = partial || c.dropped
		start := len(all)
		for _, cand := range c.byPath {
			all = append(all, &pending{from: colls[i].Name, refCandidate: cand})
		}
		slices.SortFunc(all[start:], func(a, b *pending) int { return strings.Compare(a.path, b.path) })
	}

	lookups := 0
	try := func(p *pending, target int) {
		// Time series have no _id index, and their _ids are not what gets referenced.
		if p.matched == len(p.values) || colls[target].Type == "timeseries" {
			return
		}
		if lookups >= modelMaxLookups {
			partial = true
			return
		}
		lookups++
		n, err := lookup(colls[target].Name, p.values)
		if err != nil {
			partial = true
			return
		}
		if n = min(n, len(p.values)); n > p.matched {
			p.to, p.matched = target, n
		}
	}
	// "user" and "users" may both exist: the one holding most of the ids wins.
	for _, p := range all {
		for _, t := range p.named {
			try(p, t)
		}
	}
	// An ObjectId is unique, so the first other collection that has one settles it.
	for _, p := range all {
		if !p.oid {
			continue
		}
		for t := range colls {
			if p.matched > 0 {
				break
			}
			if !slices.Contains(p.named, t) {
				try(p, t)
			}
		}
	}
	for _, p := range all {
		if p.matched > 0 {
			out = append(out, ModelRelation{From: p.from, Field: p.path, To: colls[p.to].Name, Many: p.many, Matched: p.matched, Checked: len(p.values)})
		}
	}
	slices.SortFunc(out, func(a, b ModelRelation) int {
		return cmp.Or(strings.Compare(a.From, b.From), strings.Compare(a.Field, b.Field))
	})
	return out, partial
}

// countIDs returns how many of values are _ids of coll.
func (e *Explorer) countIDs(ctx context.Context, db, coll string, values []bson.RawValue) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	in := make(bson.A, len(values))
	for i, v := range values {
		in[i] = v
	}
	cur, err := e.Client.Database(db).Collection(coll).Find(ctx,
		bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: in}}}},
		options.Find().SetProjection(bson.D{{Key: "_id", Value: 1}}).SetLimit(int64(len(values))))
	if err != nil {
		return 0, err
	}
	defer cur.Close(context.WithoutCancel(ctx))
	n := 0
	for cur.Next(ctx) {
		n++
	}
	return n, cur.Err()
}

// setRefs marks the listed fields that carry a relation.
func setRefs(m *DataModel) {
	for _, r := range m.Relations {
		for i := range m.Collections {
			if m.Collections[i].Name != r.From {
				continue
			}
			for j := range m.Collections[i].Fields {
				if f := &m.Collections[i].Fields[j]; f.Path == r.Field {
					f.Ref = r.To
				}
			}
		}
	}
}

// ---- Mermaid ----

// Mermaid renders the model as a Mermaid erDiagram. Names come from the
// database, so none is written without being reduced to characters that cannot
// end its token.
func Mermaid(m *DataModel) string {
	var b strings.Builder
	b.WriteString("erDiagram\n")
	entities := make(map[string]string, len(m.Collections))
	used := make(map[string]bool, len(m.Collections))
	for _, c := range m.Collections {
		base := mermaidText(c.Name)
		name := base
		for n := 2; used[name]; n++ {
			name = base + "_" + strconv.Itoa(n)
		}
		used[name] = true
		entities[c.Name] = `"` + name + `"`

		b.WriteString("    " + entities[c.Name])
		if len(c.Fields) == 0 {
			b.WriteByte('\n')
			continue
		}
		b.WriteString(" {\n")
		for _, f := range c.Fields {
			attr := mermaidWord(f.Path)
			b.WriteString("        " + mermaidWord(strings.ReplaceAll(f.Type, " | ", "_or_")) + " " + attr)
			switch {
			case f.Path == "_id":
				b.WriteString(" PK")
			case f.Ref != "":
				b.WriteString(" FK")
			}
			if attr != f.Path {
				b.WriteString(` "` + mermaidText(f.Path) + `"`)
			}
			b.WriteByte('\n')
		}
		b.WriteString("    }\n")
	}
	for _, r := range m.Relations {
		from, to := entities[r.From], entities[r.To]
		if from == "" || to == "" {
			continue
		}
		card := " }o--o| "
		if r.Many {
			card = " }o--o{ "
		}
		b.WriteString("    " + from + card + to + ` : "` + mermaidText(r.Field) + "\"\n")
	}
	return b.String()
}

// mermaidText makes s safe inside a quoted Mermaid string.
func mermaidText(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r < ' ', r == 0x7f, r == '\u2028', r == '\u2029', strings.ContainsRune("\"\\%<>`", r):
			return '_'
		}
		return r
	}, s)
	if s == "" {
		return "_"
	}
	return s
}

// mermaidWord makes s a bare attribute type or name.
func mermaidWord(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, s)
	// It must start with a letter or "_", and not lex as a key marker.
	head, _, _ := strings.Cut(strings.ToUpper(s), "-")
	if s == "" || s[0] == '-' || (s[0] >= '0' && s[0] <= '9') || head == "PK" || head == "FK" || head == "UK" {
		return "_" + s
	}
	return s
}
