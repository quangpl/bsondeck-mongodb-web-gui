package explorer

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// ErrNotFound is returned when a database object or document does not exist.
var ErrNotFound = errors.New("not found")

// InputError is a user-facing problem with submitted input.
type InputError struct{ Msg string }

func (e *InputError) Error() string { return e.Msg }

func inputErrorf(format string, a ...any) *InputError {
	return &InputError{Msg: fmt.Sprintf(format, a...)}
}

// ParseDoc parses a relaxed Extended JSON object, accepting common shell helpers
// such as ObjectId("…") or ISODate("…"). Empty input yields an empty document.
func ParseDoc(s string) (bson.D, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return bson.D{}, nil
	}
	if s[0] != '{' {
		return nil, &InputError{Msg: `Expected a JSON object, e.g. {"field": "value"}.`}
	}
	js, err := rewriteShell(s)
	if err != nil {
		return nil, err
	}
	if err := checkJSON(js); err != nil {
		return nil, err
	}
	var d bson.D
	if err := bson.UnmarshalExtJSON([]byte(js), false, &d); err != nil {
		return nil, inputErrorf("Invalid value: %v.", err)
	}
	if d == nil {
		d = bson.D{}
	}
	return d, nil
}

// ParseArray parses a JSON array (same helpers as ParseDoc). A single object is
// wrapped into a one-element array; empty input yields an empty array.
func ParseArray(s string) (bson.A, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return bson.A{}, nil
	}
	if s[0] == '{' {
		d, err := ParseDoc(s)
		if err != nil {
			return nil, err
		}
		return bson.A{d}, nil
	}
	if s[0] != '[' {
		return nil, &InputError{Msg: `Expected a JSON array, e.g. [{"$match": {}}].`}
	}
	js, err := rewriteShell(s)
	if err != nil {
		return nil, err
	}
	if err := checkJSON(js); err != nil {
		return nil, err
	}
	// Extended JSON only parses documents at the top level, so wrap the array.
	var d bson.D
	if err := bson.UnmarshalExtJSON([]byte(`{"a":`+js+`}`), false, &d); err != nil {
		return nil, inputErrorf("Invalid value: %v.", err)
	}
	if len(d) == 1 {
		if a, ok := d[0].Value.(bson.A); ok {
			return a, nil
		}
	}
	return bson.A{}, nil
}

// checkJSON validates plain JSON syntax so users get a position-aware message.
func checkJSON(js string) error {
	if json.Valid([]byte(js)) {
		if tooManyValues(js) {
			return inputErrorf("Too many values in one input (over %d). Split it into smaller batches, or import one document per line.", maxJSONValues)
		}
		return nil
	}
	var raw json.RawMessage
	err := json.Unmarshal([]byte(js), &raw)
	var se *json.SyntaxError
	if !errors.As(err, &se) {
		return &InputError{Msg: "Invalid JSON."}
	}
	line, col := lineCol(js, int(se.Offset))
	msg := fmt.Sprintf("Invalid JSON at line %d, column %d: %s.", line, col, se.Error())
	switch {
	case strings.Contains(se.Error(), `'\''`):
		msg += " Strings and keys must use double quotes."
	case strings.Contains(se.Error(), "looking for beginning of object key string"):
		msg += " Keys must be double-quoted and trailing commas are not allowed."
	case strings.Contains(se.Error(), "looking for beginning of value"):
		msg += " Check for trailing commas or unsupported values."
	}
	return &InputError{Msg: msg}
}

// maxJSONValues bounds one parsed input: a BSON tree of tiny values costs many times the size of
// its text. A 16 MB document rarely holds this many.
const maxJSONValues = 2_000_000

// tooManyValues counts the members and elements of valid JSON before any of it is built.
func tooManyValues(js string) bool {
	n, quoted := 0, false
	for i := 0; i < len(js); i++ {
		switch c := js[i]; {
		case quoted:
			if c == '\\' {
				i++
			} else if c == '"' {
				quoted = false
			}
		case c == '"':
			quoted = true
		case c == '{' || c == '[' || c == ',':
			if n++; n > maxJSONValues {
				return true
			}
		}
	}
	return false
}

func lineCol(s string, off int) (int, int) {
	if off > len(s) {
		off = len(s)
	}
	before := s[:off]
	line := strings.Count(before, "\n") + 1
	col := utf8.RuneCountInString(before[strings.LastIndexByte(before, '\n')+1:])
	if col == 0 {
		col = 1
	}
	return line, col
}

// rewriteShell converts shell helper calls into Extended JSON. JSON string
// literals are copied verbatim so text inside strings is never rewritten.
func rewriteShell(s string) (string, error) {
	if !strings.Contains(s, "(") {
		return s, nil
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '"':
			j, _ := skipString(s, i)
			b.WriteString(s[i:j])
			i = j
		case isDigit(c):
			j := i + 1
			for j < len(s) && isIdentPart(s[j]) {
				j++
			}
			b.WriteString(s[i:j])
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < len(s) && isIdentPart(s[j]) {
				j++
			}
			name, end := s[i:j], j
			if name == "new" {
				k := skipSpace(s, j)
				if k > j && strings.HasPrefix(s[k:], "Date") && (k+4 == len(s) || !isIdentPart(s[k+4])) {
					name, end = "Date", k+4
				}
			}
			if p := skipSpace(s, end); isShellHelper(name) && p < len(s) && s[p] == '(' {
				args, next, err := scanArgs(s, p+1)
				if err != nil {
					return "", inputErrorf("%s(…): %v", name, err)
				}
				out, err := helperJSON(name, args)
				if err != nil {
					return "", inputErrorf("%s(…): %v", name, err)
				}
				b.WriteString(out)
				i = next
				continue
			}
			b.WriteString(s[i:j])
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), nil
}

// skipString returns the index just past the double-quoted literal starting at i.
func skipString(s string, i int) (int, bool) {
	for j := i + 1; j < len(s); j++ {
		switch s[j] {
		case '\\':
			j++
		case '"':
			return j + 1, true
		}
	}
	return len(s), false
}

func skipSpace(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isIdentStart(c byte) bool {
	return c == '_' || c == '$' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isIdentPart(c byte) bool { return isIdentStart(c) || isDigit(c) }

func isShellHelper(name string) bool {
	switch name {
	case "ObjectId", "ISODate", "Date", "NumberLong", "NumberInt", "NumberDecimal", "UUID", "Timestamp":
		return true
	}
	return false
}

type shellArg struct {
	quoted bool
	v      string
}

// scanArgs reads helper arguments starting after "(" and returns the index after ")".
func scanArgs(s string, p int) ([]shellArg, int, error) {
	var args []shellArg
	for {
		p = skipSpace(s, p)
		if p >= len(s) {
			return nil, 0, errors.New("missing closing parenthesis")
		}
		switch s[p] {
		case ')':
			return args, p + 1, nil
		case '"':
			j, ok := skipString(s, p)
			if !ok {
				return nil, 0, errors.New("unterminated string")
			}
			var v string
			if err := json.Unmarshal([]byte(s[p:j]), &v); err != nil {
				return nil, 0, errors.New("invalid string argument")
			}
			args = append(args, shellArg{quoted: true, v: v})
			p = j
		case '\'':
			j := strings.IndexByte(s[p+1:], '\'')
			if j < 0 {
				return nil, 0, errors.New("unterminated string")
			}
			args = append(args, shellArg{quoted: true, v: s[p+1 : p+1+j]})
			p += j + 2
		default:
			j := p
			for j < len(s) && !strings.ContainsRune(",) \t\r\n", rune(s[j])) {
				j++
			}
			if j == p {
				return nil, 0, fmt.Errorf("unexpected %q", s[p])
			}
			args = append(args, shellArg{v: s[p:j]})
			p = j
		}
		p = skipSpace(s, p)
		if p < len(s) && s[p] == ',' {
			p++
			continue
		}
		if p < len(s) && s[p] == ')' {
			return args, p + 1, nil
		}
		return nil, 0, errors.New("expected ',' or ')'")
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func helperJSON(name string, args []shellArg) (string, error) {
	one := func() (string, error) {
		if len(args) != 1 {
			return "", errors.New("expects exactly one argument")
		}
		return args[0].v, nil
	}
	switch name {
	case "ObjectId":
		if len(args) == 0 {
			return `{"$oid":"` + bson.NewObjectID().Hex() + `"}`, nil
		}
		v, err := one()
		if err != nil {
			return "", err
		}
		if _, err := bson.ObjectIDFromHex(v); err != nil {
			return "", errors.New("expects a 24-character hex string")
		}
		return `{"$oid":"` + v + `"}`, nil
	case "ISODate", "Date":
		var ms int64
		switch {
		case len(args) == 0:
			ms = time.Now().UnixMilli()
		case len(args) == 1 && !args[0].quoted:
			n, err := strconv.ParseInt(args[0].v, 10, 64)
			if err != nil {
				return "", errors.New("expects a date string or milliseconds since epoch")
			}
			ms = n
		case len(args) == 1:
			t, err := parseShellDate(args[0].v)
			if err != nil {
				return "", fmt.Errorf("cannot parse %q as a date; use ISO-8601 like \"2024-01-31T12:00:00Z\"", args[0].v)
			}
			ms = t.UnixMilli()
		default:
			return "", errors.New("expects one argument")
		}
		return fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, ms), nil
	case "NumberLong":
		v, err := one()
		if err != nil {
			return "", err
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return "", errors.New("expects a 64-bit integer")
		}
		return fmt.Sprintf(`{"$numberLong":"%d"}`, n), nil
	case "NumberInt":
		v, err := one()
		if err != nil {
			return "", err
		}
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil {
			return "", errors.New("expects a 32-bit integer")
		}
		return strconv.FormatInt(n, 10), nil
	case "NumberDecimal":
		v, err := one()
		if err != nil {
			return "", err
		}
		if _, err := bson.ParseDecimal128(v); err != nil {
			return "", errors.New("expects a decimal number")
		}
		return `{"$numberDecimal":` + jsonString(v) + `}`, nil
	case "UUID":
		v, err := one()
		if err != nil {
			return "", err
		}
		h := strings.ReplaceAll(v, "-", "")
		if _, err := hex.DecodeString(h); err != nil || len(h) != 32 {
			return "", errors.New("expects a UUID like \"123e4567-e89b-12d3-a456-426614174000\"")
		}
		return `{"$uuid":"` + h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:] + `"}`, nil
	case "Timestamp":
		if len(args) != 2 {
			return "", errors.New("expects two arguments (seconds, increment)")
		}
		t, err1 := strconv.ParseUint(args[0].v, 10, 32)
		i, err2 := strconv.ParseUint(args[1].v, 10, 32)
		if err1 != nil || err2 != nil {
			return "", errors.New("expects two unsigned 32-bit integers")
		}
		return fmt.Sprintf(`{"$timestamp":{"t":%d,"i":%d}}`, t, i), nil
	}
	return "", fmt.Errorf("unknown helper %s", name)
}

var shellDateLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999Z0700",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04",
	"2006-01-02",
}

func parseShellDate(s string) (time.Time, error) {
	for _, layout := range shellDateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("unrecognized date")
}

// ToJSON renders v as relaxed Extended JSON; indent uses two spaces. The result stays on one
// line when indenting it would exceed indentMaxBytes.
func ToJSON(v any, indent bool) string {
	// Extended JSON only encodes documents at the top level, so wrap and unwrap.
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: v}}, false, false)
	if err != nil {
		return fmt.Sprintf("<unable to encode: %v>", err)
	}
	b = b[len(`{"v":`) : len(b)-1]
	if !indent || !indentFits(b, indentMaxBytes) {
		return string(b)
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, b, "", "  "); err != nil {
		return string(b)
	}
	return buf.String()
}

// indentFits reports whether indenting compact JSON b by two spaces stays within about limit bytes.
func indentFits(b []byte, limit int) bool {
	n, depth, quoted := len(b), 0, false
	for i := 0; i < len(b) && n <= limit; i++ {
		switch c := b[i]; {
		case quoted:
			if c == '\\' {
				i++
			} else if c == '"' {
				quoted = false
			}
		case c == '"':
			quoted = true
		case c == '{' || c == '[':
			depth++
			n += 1 + 2*depth
		case c == ',':
			n += 1 + 2*depth
		case c == '}' || c == ']':
			depth--
			n += 1 + 2*depth
		case c == ':':
			n++
		}
	}
	return n <= limit
}

// EncodeID turns an _id value into a URL-safe path segment. Canonical Extended
// JSON is used so the exact BSON type (e.g. int64 vs int32) survives DecodeID.
func EncodeID(id any) string {
	b, err := bson.MarshalExtJSON(bson.D{{Key: "_id", Value: id}}, true, false)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// DecodeID is the inverse of EncodeID.
func DecodeID(s string) (any, error) {
	b, err := base64.RawURLEncoding.DecodeString(s)
	// json.Valid also bounds the nesting: the driver limits it for objects only, and a URL of
	// nested arrays would take gigabytes of stack.
	if err != nil || !json.Valid(b) {
		return nil, &InputError{Msg: "Invalid document id."}
	}
	var d bson.D
	if err := bson.UnmarshalExtJSON(b, false, &d); err != nil || len(d) != 1 || d[0].Key != "_id" {
		return nil, &InputError{Msg: "Invalid document id."}
	}
	return d[0].Value, nil
}

// Cell is a short, typed rendering of a value for table views.
type Cell struct{ Text, Type string }

// Doc is a document prepared for display.
type Doc struct {
	ID     string
	IDText string
	JSON   string
	Cells  map[string]Cell
	Raw    bson.Raw
}

const (
	cellMaxRunes = 80
	// Indentation can multiply the size of a deeply nested document many times over.
	indentMaxBytes = 1 << 20 // of one indented result
	indentPageSize = 8 << 20 // of the documents of one result; later ones stay on one line
)

// DocFrom prepares a raw document for display, with a table cell for each of the columns.
func DocFrom(raw bson.Raw, columns ...string) Doc { return docFrom(raw, true, columns) }

func docFrom(raw bson.Raw, indent bool, columns []string) Doc {
	d := Doc{Raw: raw, JSON: ToJSON(raw, indent), Cells: map[string]Cell{}}
	if elems, err := raw.Elements(); err == nil && len(columns) > 0 {
		for _, el := range elems {
			if key := el.Key(); slices.Contains(columns, key) {
				d.Cells[key] = cellOf(el.Value())
			}
		}
	}
	if id, err := raw.LookupErr("_id"); err == nil {
		d.ID = EncodeID(id)
		d.IDText = idText(id)
	}
	return d
}

func idText(v bson.RawValue) string {
	switch v.Type {
	case bson.TypeObjectID:
		return "ObjectId('" + v.ObjectID().Hex() + "')"
	case bson.TypeString:
		return jsonString(v.StringValue())
	}
	return ToJSON(v, false)
}

func cellOf(v bson.RawValue) Cell {
	switch v.Type {
	case bson.TypeString:
		return Cell{truncRunes(v.StringValue(), cellMaxRunes), "string"}
	case bson.TypeInt32, bson.TypeInt64, bson.TypeDouble:
		return Cell{ToJSON(v, false), "number"}
	case bson.TypeDecimal128:
		return Cell{v.Decimal128().String(), "number"}
	case bson.TypeBoolean:
		return Cell{strconv.FormatBool(v.Boolean()), "bool"}
	case bson.TypeNull, bson.TypeUndefined:
		return Cell{"null", "null"}
	case bson.TypeObjectID:
		return Cell{v.ObjectID().Hex(), "objectId"}
	case bson.TypeDateTime:
		return Cell{v.Time().UTC().Format("2006-01-02T15:04:05.000Z"), "date"}
	case bson.TypeEmbeddedDocument:
		return Cell{truncRunes(ToJSON(v, false), cellMaxRunes), "object"}
	case bson.TypeArray:
		return Cell{truncRunes(ToJSON(v, false), cellMaxRunes), "array"}
	case bson.TypeBinary:
		return Cell{truncRunes(ToJSON(v, false), cellMaxRunes), "binary"}
	}
	return Cell{truncRunes(ToJSON(v, false), cellMaxRunes), "other"}
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}

// Columns returns the union of top-level keys in first-seen order with "_id"
// first, capped at max (max <= 0 means no cap).
func Columns(docs []bson.Raw, max int) []string {
	var cols []string
	seen := map[string]bool{}
	for _, r := range docs {
		if _, err := r.LookupErr("_id"); err == nil {
			cols, seen["_id"] = append(cols, "_id"), true
			break
		}
	}
	for _, r := range docs {
		elems, err := r.Elements()
		if err != nil {
			continue
		}
		for _, el := range elems {
			k := el.Key()
			if seen[k] {
				continue
			}
			seen[k] = true
			cols = append(cols, k)
			if max > 0 && len(cols) >= max {
				return cols
			}
		}
	}
	if max > 0 && len(cols) > max {
		cols = cols[:max]
	}
	return cols
}

// ValidateDBName checks MongoDB's database naming rules.
func ValidateDBName(name string) error {
	switch {
	case name == "":
		return &InputError{Msg: "Database name is required."}
	case len(name) >= 64:
		return &InputError{Msg: "Database name must be shorter than 64 bytes."}
	case strings.ContainsAny(name, "/\\. \"$*<>:|?\x00"):
		return &InputError{Msg: `Database name cannot contain spaces or any of / \ . " $ * < > : | ?`}
	}
	return nil
}

// ValidateCollName checks MongoDB's collection naming rules.
func ValidateCollName(name string) error {
	switch {
	case name == "":
		return &InputError{Msg: "Collection name is required."}
	case len(name) > 255:
		return &InputError{Msg: "Collection name must be at most 255 bytes."}
	case name == "." || name == "..":
		return &InputError{Msg: `Collection name cannot be "." or "..".`}
	case strings.Contains(name, "$"):
		return &InputError{Msg: "Collection name cannot contain \"$\"."}
	case strings.Contains(name, "\x00"):
		return &InputError{Msg: "Collection name cannot contain null characters."}
	case strings.HasPrefix(name, "system."):
		return &InputError{Msg: "Collection names starting with \"system.\" are reserved."}
	}
	return nil
}

// toInt64 reads any numeric value from decoded BSON (int32, int64, double,
// decimal, or a RawValue holding one); non-numbers yield 0.
func toInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int32:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	case float32:
		return int64(n)
	case bson.Decimal128:
		if f, err := strconv.ParseFloat(n.String(), 64); err == nil {
			return int64(f)
		}
	case bson.RawValue:
		if i, ok := n.AsInt64OK(); ok {
			return i
		}
		if n.Type == bson.TypeDecimal128 {
			return toInt64(n.Decimal128())
		}
	}
	return 0
}
