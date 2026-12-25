package explorer

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	importBatch      = 1000
	importBatchBytes = 16 << 20 // documents of a wide file fill memory long before importBatch
)

const (
	csvMaxColumns = 4000 // matching a cell to its field is quadratic in the columns
	csvMaxDepth   = 100  // MongoDB's nesting limit; csvSet recurses once per level
	csvMaxPath    = 1024 // bytes of a dotted column name; nested paths repeat their parents' names
)

// importer buffers parsed documents and inserts them in ordered batches.
type importer struct {
	ctx      context.Context
	c        *mongo.Collection
	batch    []any    // bson.Raw
	bytes    int      // marshalled size of batch
	labels   []string // where each buffered document came from, for error messages
	inserted int64
}

func (im *importer) add(doc bson.D, label string) error {
	raw, err := bson.Marshal(doc)
	if err != nil {
		return &InputError{Msg: fmt.Sprintf("Import stopped at %s: %v", label, err)}
	}
	im.batch = append(im.batch, bson.Raw(raw))
	im.labels = append(im.labels, label)
	im.bytes += len(raw)
	if len(im.batch) >= importBatch || im.bytes >= importBatchBytes {
		return im.flush()
	}
	return nil
}

func (im *importer) flush() error {
	if len(im.batch) == 0 {
		return nil
	}
	_, err := im.c.InsertMany(im.ctx, im.batch, options.InsertMany().SetOrdered(true))
	if err != nil {
		var bwe mongo.BulkWriteException
		if errors.As(err, &bwe) && len(bwe.WriteErrors) > 0 {
			we := bwe.WriteErrors[0]
			im.inserted += int64(we.Index)
			label := "a document"
			if we.Index >= 0 && we.Index < len(im.labels) {
				label = im.labels[we.Index]
			}
			return &InputError{Msg: fmt.Sprintf("Import stopped at %s after %d documents were inserted: %s", label, im.inserted, we.Message)}
		}
		return asInputErr(err)
	}
	im.inserted += int64(len(im.batch))
	clear(im.batch) // release the documents
	im.batch, im.labels, im.bytes = im.batch[:0], im.labels[:0], 0
	return nil
}

func (e *Explorer) Import(ctx context.Context, db, coll string, r io.Reader, format string) (int64, error) {
	im := &importer{ctx: ctx, c: e.Client.Database(db).Collection(coll)}
	br := bufio.NewReader(r)
	var err error
	switch format {
	case "json":
		err = importJSON(br, im)
	case "csv":
		err = importCSV(br, im)
	default:
		return 0, &InputError{Msg: fmt.Sprintf("Unsupported import format %q; use json or csv.", format)}
	}
	if err == nil {
		err = im.flush()
	}
	return im.inserted, err
}

// skipBlank consumes leading whitespace and a UTF-8 BOM, returning the first meaningful rune
// and how many newlines were skipped.
func skipBlank(br *bufio.Reader) (rune, int64, error) {
	var lines int64
	for {
		c, _, err := br.ReadRune()
		if err != nil {
			return 0, lines, err
		}
		if c == '\n' {
			lines++
		}
		if unicode.IsSpace(c) || c == '\uFEFF' {
			continue
		}
		return c, lines, br.UnreadRune()
	}
}

// lineCounter counts newlines handed to the JSON decoder so errors can name a line.
type lineCounter struct {
	r     io.Reader
	lines int64
}

func (l *lineCounter) Read(p []byte) (int, error) {
	// Small reads keep the decoder's read-ahead, copied for every line number, small even
	// after a large value has grown its buffer.
	p = p[:min(len(p), 4096)]
	n, err := l.r.Read(p)
	l.lines += int64(bytes.Count(p[:n], []byte{'\n'}))
	return n, err
}

func importJSON(br *bufio.Reader, im *importer) error {
	first, skipped, err := skipBlank(br)
	if errors.Is(err, io.EOF) {
		return &InputError{Msg: "The file is empty."}
	}
	if err != nil {
		return err
	}
	lc := &lineCounter{r: br}
	dec := json.NewDecoder(lc)
	// The decoder reads ahead; subtract newlines it has buffered but not yet consumed.
	line := func() int64 {
		buffered, _ := io.ReadAll(dec.Buffered())
		return 1 + skipped + lc.lines - int64(bytes.Count(buffered, []byte{'\n'}))
	}
	inArray := first == '['
	if inArray {
		if _, err := dec.Token(); err != nil {
			return &InputError{Msg: "Invalid JSON: " + err.Error()}
		}
	}
	// Without a leading '[' the input is NDJSON or a single (possibly multi-line) object:
	// the decoder reads consecutive top-level values either way.
	for n := 1; ; n++ {
		if inArray && !dec.More() {
			break
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if !inArray && errors.Is(err, io.EOF) {
				break
			}
			return &InputError{Msg: fmt.Sprintf("Document %d (line %d): invalid JSON: %v", n, line(), err)}
		}
		label := fmt.Sprintf("document %d (line %d)", n, line())
		doc, err := ParseDoc(string(raw))
		if err != nil {
			return fieldInputErr("Import stopped at "+label, err)
		}
		if err := im.add(doc, label); err != nil {
			return err
		}
	}
	if inArray {
		if _, err := dec.Token(); err != nil {
			return &InputError{Msg: fmt.Sprintf("Invalid JSON (line %d): the array is not closed with ']'.", line())}
		}
	}
	return nil
}

// csvGuard fails a record that has too many fields before encoding/csv has built all of them.
type csvGuard struct {
	r      io.Reader
	commas int
	quoted bool
}

func (g *csvGuard) Read(p []byte) (int, error) {
	n, err := g.r.Read(p)
	for i, c := range p[:n] {
		switch {
		case c == '"':
			g.quoted = !g.quoted
		case g.quoted:
		case c == '\n':
			g.commas = 0
		case c == ',':
			if g.commas++; g.commas >= csvMaxColumns {
				return i, fmt.Errorf("a line has more than %d columns", csvMaxColumns)
			}
		}
	}
	return n, err
}

func importCSV(br *bufio.Reader, im *importer) error {
	cr := csv.NewReader(&csvGuard{r: br})
	cr.ReuseRecord = true
	header, err := cr.Read()
	if errors.Is(err, io.EOF) {
		return &InputError{Msg: "The file is empty."}
	}
	if err != nil {
		return &InputError{Msg: "Invalid CSV: " + err.Error()}
	}
	cols := make([][]string, len(header))
	seen := map[string]bool{}
	for i, h := range header {
		h = strings.TrimSpace(strings.TrimPrefix(h, "\uFEFF"))
		if h == "" {
			return &InputError{Msg: fmt.Sprintf("CSV header: column %d has no name.", i+1)}
		}
		if seen[h] {
			return &InputError{Msg: fmt.Sprintf("CSV header: column %q appears twice.", h)}
		}
		seen[h] = true
		if strings.Count(h, ".") >= csvMaxDepth {
			return &InputError{Msg: fmt.Sprintf("CSV header: column %d is nested more than %d levels.", i+1, csvMaxDepth)}
		}
		cols[i] = strings.Split(h, ".")
	}
	for {
		if err := im.ctx.Err(); err != nil {
			return err
		}
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return &InputError{Msg: "Invalid CSV: " + err.Error()}
		}
		line, _ := cr.FieldPos(0)
		doc := bson.D{}
		for i, cell := range rec {
			// Empty cells are omitted rather than stored as "" so sparse sheets stay sparse.
			if cell == "" {
				continue
			}
			if doc, err = csvSet(doc, cols[i], csvValue(cell)); err != nil {
				return &InputError{Msg: fmt.Sprintf("CSV line %d: %v", line, err)}
			}
		}
		if err := im.add(doc, fmt.Sprintf("CSV line %d", line)); err != nil {
			return err
		}
	}
}

func csvSet(doc bson.D, path []string, v any) (bson.D, error) {
	i := slices.IndexFunc(doc, func(el bson.E) bool { return el.Key == path[0] })
	if len(path) == 1 {
		if i >= 0 {
			return nil, fmt.Errorf("field %q is set by more than one column", path[0])
		}
		return append(doc, bson.E{Key: path[0], Value: v}), nil
	}
	if i < 0 {
		sub, err := csvSet(bson.D{}, path[1:], v)
		return append(doc, bson.E{Key: path[0], Value: sub}), err
	}
	sub, ok := doc[i].Value.(bson.D)
	if !ok {
		return nil, fmt.Errorf("field %q is both a value and an object", path[0])
	}
	sub, err := csvSet(sub, path[1:], v)
	doc[i].Value = sub
	return doc, err
}

func csvValue(s string) any {
	switch {
	case s == "null":
		return nil
	case strings.EqualFold(s, "true"):
		return true
	case strings.EqualFold(s, "false"):
		return false
	}
	// Leading zeros (zip codes, phone numbers) are identifiers, not numbers.
	if len(s) > 1 && s[0] == '0' && s[1] != '.' {
		return s
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n >= math.MinInt32 && n <= math.MaxInt32 {
			return int32(n)
		}
		return n
	}
	if strings.ContainsAny(s, "0123456789") {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	}
	if s[0] == '[' {
		if a, err := ParseArray(s); err == nil {
			return a
		}
	}
	return s
}

func (e *Explorer) Export(ctx context.Context, db, coll string, q Query, format string, w io.Writer) error {
	if format != "json" && format != "ndjson" && format != "csv" {
		return &InputError{Msg: fmt.Sprintf("Unsupported export format %q; use json, ndjson or csv.", format)}
	}
	pq, err := parseQuery(q)
	if err != nil {
		return err
	}
	if q.MaxTimeMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, maxTime(q.MaxTimeMS))
		defer cancel()
	}
	o := pq.findOptions().SetBatchSize(importBatch)
	if q.Skip > 0 {
		o.SetSkip(q.Skip)
	}
	if q.Limit > 0 {
		o.SetLimit(q.Limit)
	}
	cur, err := e.Client.Database(db).Collection(coll).Find(ctx, pq.filter, o)
	if err != nil {
		return asInputErr(err)
	}
	defer cur.Close(context.WithoutCancel(ctx))

	bw := bufio.NewWriter(w)
	switch format {
	case "json":
		err = exportJSON(ctx, cur, bw)
	case "ndjson":
		for cur.Next(ctx) {
			if _, err = bw.WriteString(ToJSON(cur.Current, false) + "\n"); err != nil {
				return err
			}
		}
	case "csv":
		err = exportCSV(ctx, cur, bw)
	}
	if err != nil {
		return err
	}
	if err := cur.Err(); err != nil {
		return asInputErr(err)
	}
	return bw.Flush()
}

func exportJSON(ctx context.Context, cur *mongo.Cursor, bw *bufio.Writer) error {
	if _, err := bw.WriteString("["); err != nil {
		return err
	}
	sep := "\n  "
	for cur.Next(ctx) {
		doc := strings.ReplaceAll(ToJSON(cur.Current, true), "\n", "\n  ")
		if _, err := bw.WriteString(sep + doc); err != nil {
			return err
		}
		sep = ",\n  "
	}
	_, err := bw.WriteString("\n]\n")
	return err
}

func exportCSV(ctx context.Context, cur *mongo.Cursor, bw *bufio.Writer) error {
	// Columns come from the first batch; later documents' extra fields are dropped.
	var head []map[string]string
	var cols []string
	seen := map[string]bool{}
	for size := 0; len(head) < importBatch && size < maxResultBytes && cur.Next(ctx); {
		size += len(cur.Current)
		row := map[string]string{}
		err := csvFlatten(cur.Current, "", row, func(k string) {
			size += len(k) // every row holds its own copy of its paths
			if !seen[k] {
				seen[k] = true
				cols = append(cols, k)
			}
		})
		if err != nil {
			return err
		}
		if len(cols) > csvMaxColumns {
			return errCSVColumns()
		}
		head = append(head, row)
	}
	cw := csv.NewWriter(bw)
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = csvSafe(c)
	}
	if err := cw.Write(names); err != nil {
		return err
	}
	rec := make([]string, len(cols))
	writeRow := func(row map[string]string) error {
		for i, c := range cols {
			rec[i] = row[c]
		}
		return cw.Write(rec)
	}
	for _, row := range head {
		if err := writeRow(row); err != nil {
			return err
		}
	}
	for cur.Next(ctx) {
		row := map[string]string{}
		if err := csvFlatten(cur.Current, "", row, func(string) {}); err != nil {
			return err
		}
		if err := writeRow(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

func errCSVColumns() error {
	return &InputError{Msg: fmt.Sprintf("CSV export supports at most %d columns. Use a projection or export JSON.", csvMaxColumns)}
}

// csvFlatten fills row with doc's leaf values by dotted path. It stops at the first path
// or column count over the limits, before building the rest.
func csvFlatten(doc bson.Raw, prefix string, row map[string]string, onKey func(string)) error {
	elems, _ := doc.Elements()
	for _, el := range elems {
		name := el.Key()
		if len(prefix)+len(name) > csvMaxPath {
			return &InputError{Msg: fmt.Sprintf("CSV export supports field paths of at most %d bytes. Use a projection or export JSON.", csvMaxPath)}
		}
		key := prefix + name
		v := el.Value()
		if sub, ok := v.DocumentOK(); ok {
			if inner, _ := sub.Elements(); len(inner) > 0 {
				if err := csvFlatten(sub, key+".", row, onKey); err != nil {
					return err
				}
				continue
			}
		}
		onKey(key)
		row[key] = csvCell(v)
		if len(row) > csvMaxColumns {
			return errCSVColumns()
		}
	}
	return nil
}

func csvCell(v bson.RawValue) string {
	switch v.Type {
	case bson.TypeNull, bson.TypeUndefined:
		return ""
	case bson.TypeString:
		return csvSafe(v.StringValue())
	case bson.TypeBoolean:
		return strconv.FormatBool(v.Boolean())
	case bson.TypeInt32:
		return strconv.FormatInt(int64(v.Int32()), 10)
	case bson.TypeInt64:
		return strconv.FormatInt(v.Int64(), 10)
	case bson.TypeDouble:
		return strconv.FormatFloat(v.Double(), 'f', -1, 64)
	case bson.TypeDecimal128:
		return v.Decimal128().String()
	case bson.TypeObjectID:
		return v.ObjectID().Hex()
	case bson.TypeDateTime:
		return v.Time().UTC().Format("2006-01-02T15:04:05.000Z07:00")
	}
	return ToJSON(v, false)
}

// csvSafe quotes text that a spreadsheet would run as a formula.
func csvSafe(s string) string {
	if t := strings.TrimLeft(s, " \n"); t != "" && strings.IndexByte("=+-@\t\r", t[0]) >= 0 {
		return "'" + s
	}
	return s
}
