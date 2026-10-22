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
	"time"
	"unicode"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const importBatch = 1000

// importer buffers parsed documents and inserts them in ordered batches.
type importer struct {
	ctx      context.Context
	c        *mongo.Collection
	batch    []any
	labels   []string // where each buffered document came from, for error messages
	inserted int64
}

func (im *importer) add(doc bson.D, label string) error {
	im.batch = append(im.batch, doc)
	im.labels = append(im.labels, label)
	if len(im.batch) >= importBatch {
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
	im.batch, im.labels = im.batch[:0], im.labels[:0]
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

func importCSV(br *bufio.Reader, im *importer) error {
	cr := csv.NewReader(br)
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
		cols[i] = strings.Split(h, ".")
	}
	for {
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
		ctx, cancel = context.WithTimeout(ctx, time.Duration(q.MaxTimeMS)*time.Millisecond)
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
	for len(head) < importBatch && cur.Next(ctx) {
		row := map[string]string{}
		csvFlatten(cur.Current, "", row, func(k string) {
			if !seen[k] {
				seen[k] = true
				cols = append(cols, k)
			}
		})
		head = append(head, row)
	}
	cw := csv.NewWriter(bw)
	if err := cw.Write(cols); err != nil {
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
		csvFlatten(cur.Current, "", row, func(string) {})
		if err := writeRow(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

func csvFlatten(doc bson.Raw, prefix string, row map[string]string, onKey func(string)) {
	elems, _ := doc.Elements()
	for _, el := range elems {
		key := prefix + el.Key()
		v := el.Value()
		if sub, ok := v.DocumentOK(); ok {
			if inner, _ := sub.Elements(); len(inner) > 0 {
				csvFlatten(sub, key+".", row, onKey)
				continue
			}
		}
		onKey(key)
		row[key] = csvCell(v)
	}
}

func csvCell(v bson.RawValue) string {
	switch v.Type {
	case bson.TypeNull, bson.TypeUndefined:
		return ""
	case bson.TypeString:
		return v.StringValue()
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
