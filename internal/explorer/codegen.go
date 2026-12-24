package explorer

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// CodeLanguages lists the targets of FindCode and AggregateCode.
var CodeLanguages = []struct{ ID, Label string }{
	{"shell", "MongoDB Shell"}, {"node", "Node.js"}, {"python", "Python"},
	{"java", "Java"}, {"csharp", "C#"}, {"go", "Go"},
}

// codeURI stands in for the real connection string, which snippets never contain.
const codeURI = "mongodb://localhost:27017"

// codeWidth is the longest list kept on one line.
const codeWidth = 72

// Limits of code export. Every level re-indents all it contains, so a small input can
// otherwise render into gigabytes.
const (
	codeMaxInput  = 1 << 20
	codeMaxDepth  = 100      // MongoDB's own nesting limit
	codeMaxWork   = 16 << 20 // literal bytes rendered, counted once per enclosing level
	codeMaxOutput = 4 << 20
)

var errCodeTooLarge = &InputError{Msg: "The query is too large or too deeply nested to export as code."}

type codeRequest struct {
	db, coll               string
	filter, project, sort  bson.D
	collDoc                bson.D
	collation              *options.Collation
	skip, limit, maxTimeMS int64
	aggregate              bool
	pipeline               []bson.D
}

var codeEmitters = map[string]func(*codeWriter, *codeRequest) (string, error){
	"shell":  (*codeWriter).shell,
	"node":   (*codeWriter).node,
	"python": (*codeWriter).python,
	"java":   (*codeWriter).java,
	"csharp": (*codeWriter).csharp,
	"go":     (*codeWriter).golang,
}

// FindCode renders a runnable snippet performing the query in the given language.
func FindCode(lang, db, coll string, q Query) (string, error) {
	if len(q.Filter)+len(q.Project)+len(q.Sort)+len(q.Collation) > codeMaxInput {
		return "", errCodeTooLarge
	}
	pq, err := parseQuery(q)
	if err != nil {
		return "", err
	}
	req := &codeRequest{
		db: db, coll: coll,
		filter: pq.filter, project: pq.project, sort: pq.sort, collDoc: pq.collDoc, collation: pq.collation,
		skip: max(q.Skip, 0), limit: max(q.Limit, 0),
	}
	if q.MaxTimeMS > 0 {
		req.maxTimeMS = maxTime(q.MaxTimeMS).Milliseconds()
	}
	return generateCode(lang, req)
}

// AggregateCode renders a runnable snippet performing the pipeline in the given language.
func AggregateCode(lang, db, coll, pipeline string) (string, error) {
	if len(pipeline) > codeMaxInput {
		return "", errCodeTooLarge
	}
	p, err := ParseArray(pipeline)
	if err != nil {
		return "", fieldInputErr("Pipeline", err)
	}
	req := &codeRequest{db: db, coll: coll, aggregate: true, pipeline: make([]bson.D, len(p))}
	for i, st := range p {
		d, ok := st.(bson.D)
		if !ok {
			return "", inputErrorf("Stage %d must be a document like {\"$match\": {…}}.", i+1)
		}
		req.pipeline[i] = d
	}
	return generateCode(lang, req)
}

func generateCode(lang string, req *codeRequest) (string, error) {
	emit, ok := codeEmitters[lang]
	if !ok {
		return "", inputErrorf("Unknown code language %q.", lang)
	}
	out, err := emit(&codeWriter{lang: lang, used: map[string]bool{}}, req)
	if err == nil && len(out) > codeMaxOutput {
		return "", errCodeTooLarge
	}
	return out, err
}

// codeWriter renders literals in one language and records which imports and helper
// functions they need.
type codeWriter struct {
	lang        string
	used        map[string]bool
	depth, work int
}

func (g *codeWriter) use(names ...string) {
	for _, n := range names {
		g.used[n] = true
	}
}

// names returns the recorded names carrying prefix, stripped of it and sorted.
func (g *codeWriter) names(prefix string) []string {
	var out []string
	for n := range g.used {
		if rest, ok := strings.CutPrefix(n, prefix); ok {
			out = append(out, rest)
		}
	}
	slices.Sort(out)
	return out
}

// quote renders s as a double-quoted string literal. JavaScript, Python, Java and C#
// never interpolate inside such literals.
func (g *codeWriter) quote(s string) string {
	if g.lang == "go" {
		return strconv.Quote(s)
	}
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case (r < 0x20 || r == 0x7f) && g.lang == "java":
			// Java expands \uXXXX before lexing, which would break the literal.
			fmt.Fprintf(&b, `\%03o`, r)
		case r < 0x20 || r == 0x7f || (g.lang != "java" && (r == 0x85 || r == 0x2028 || r == 0x2029)):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func (g *codeWriter) unit() string {
	switch g.lang {
	case "shell", "node":
		return "  "
	case "go":
		return "\t"
	}
	return "    "
}

// indent prefixes every line of s with n indentation units. Generated literals never
// contain raw newlines, so this cannot change a value.
func (g *codeWriter) indent(s string, n int) string {
	pad := strings.Repeat(g.unit(), n)
	return pad + strings.ReplaceAll(s, "\n", "\n"+pad)
}

// list joins items between open and end, on one line when short.
func (g *codeWriter) list(open, end string, items []string, spaced bool) string {
	if len(items) == 0 {
		return open + end
	}
	pad := ""
	if spaced {
		pad = " "
	}
	one := open + pad + strings.Join(items, ", ") + pad + end
	if utf8.RuneCountInString(one) <= codeWidth && !strings.Contains(one, "\n") {
		return one
	}
	trailing := ""
	if g.lang == "go" || g.lang == "python" {
		trailing = "," // Go requires it before a closing brace on its own line
	}
	return open + "\n" + g.indent(strings.Join(items, ",\n"), 1) + trailing + "\n" + end
}

// jsIdent reports whether s can be written as an unquoted JavaScript property name.
func jsIdent(s string) bool {
	if s == "" || isDigit(s[0]) {
		return false
	}
	for i := range len(s) {
		if !isIdentPart(s[i]) {
			return false
		}
	}
	return true
}

func (g *codeWriter) doc(d bson.D) (string, error) {
	items := make([]string, len(d))
	for i, el := range d {
		v, err := g.value(el.Value)
		if err != nil {
			return "", err
		}
		k := g.quote(el.Key)
		switch g.lang {
		case "shell", "node":
			switch {
			case el.Key == "__proto__": // otherwise sets the prototype instead of a field
				k = "[" + k + "]"
			case jsIdent(el.Key):
				k = el.Key
			}
			items[i] = k + ": " + v
		case "python":
			items[i] = k + ": " + v
		case "java":
			if i == 0 {
				items[i] = "new Document(" + k + ", " + v + ")"
			} else {
				items[i] = ".append(" + k + ", " + v + ")"
			}
		case "csharp":
			if len(d) == 1 {
				return "new BsonDocument(" + k + ", " + v + ")", nil
			}
			items[i] = "{ " + k + ", " + v + " }"
		case "go":
			items[i] = "{Key: " + k + ", Value: " + v + "}"
		}
	}
	switch g.lang {
	case "shell", "node":
		return g.list("{", "}", items, true), nil
	case "python":
		return g.list("{", "}", items, false), nil
	case "java":
		g.use("org.bson.Document")
		if len(items) == 0 {
			return "new Document()", nil
		}
		one := strings.Join(items, "")
		if len(items) == 1 || utf8.RuneCountInString(one) <= codeWidth && !strings.Contains(one, "\n") {
			return one, nil
		}
		return items[0] + "\n" + g.indent(strings.Join(items[1:], "\n"), 1), nil
	case "csharp":
		if len(items) == 0 {
			return "new BsonDocument()", nil
		}
		return g.list("new BsonDocument {", "}", items, true), nil
	}
	return g.list("bson.D{", "}", items, false), nil
}

func (g *codeWriter) array(a []any) (string, error) {
	items := make([]string, len(a))
	for i, v := range a {
		s, err := g.value(v)
		if err != nil {
			return "", err
		}
		items[i] = s
	}
	switch g.lang {
	case "java":
		g.use("java.util.Arrays")
		if len(items) == 1 && items[0] == "null" {
			items[0] = "(Object) null" // a bare null would be taken as the varargs array
		}
		return g.list("Arrays.asList(", ")", items, false), nil
	case "csharp":
		if len(items) == 0 {
			return "new BsonArray()", nil
		}
		return g.list("new BsonArray {", "}", items, true), nil
	case "go":
		return g.list("bson.A{", "}", items, false), nil
	}
	return g.list("[", "]", items, false), nil
}

// value renders any value ParseDoc can produce, within the depth and work limits.
func (g *codeWriter) value(v any) (string, error) {
	switch v.(type) {
	case bson.D, bson.A, bson.CodeWithScope:
		if g.depth >= codeMaxDepth {
			return "", errCodeTooLarge
		}
		g.depth++
		defer func() { g.depth-- }()
	}
	s, err := g.literal(v)
	if g.work += len(s); err == nil && g.work > codeMaxWork {
		return "", errCodeTooLarge
	}
	return s, err
}

func (g *codeWriter) literal(v any) (string, error) {
	switch x := v.(type) {
	case bson.D:
		return g.doc(x)
	case bson.A:
		return g.array(x)
	case string:
		return g.quote(x), nil
	case int32:
		return strconv.FormatInt(int64(x), 10), nil
	case int64:
		return g.long(x), nil
	case float64:
		return g.double(x), nil
	case bool:
		if g.lang == "python" {
			if x {
				return "True", nil
			}
			return "False", nil
		}
		return strconv.FormatBool(x), nil
	case nil, bson.Null:
		switch g.lang {
		case "python":
			return "None", nil
		case "csharp":
			return "BsonNull.Value", nil
		case "go":
			return "nil", nil
		}
		return "null", nil
	case bson.ObjectID:
		return g.objectID(x.Hex()), nil
	case bson.DateTime:
		return g.date(x), nil
	case bson.Decimal128:
		return g.decimal(x.String()), nil
	case bson.Regex:
		return g.regex(x), nil
	case bson.Binary:
		return g.binary(x), nil
	case bson.Timestamp:
		return g.timestamp(x), nil
	case bson.MinKey:
		return g.minMaxKey("Min"), nil
	case bson.MaxKey:
		return g.minMaxKey("Max"), nil
	case bson.JavaScript:
		return g.javascript(string(x), nil)
	case bson.CodeWithScope:
		scope, ok := x.Scope.(bson.D)
		if !ok {
			break
		}
		return g.javascript(string(x.Code), scope)
	case bson.Symbol:
		return g.symbol(string(x)), nil
	case bson.Undefined:
		switch g.lang {
		case "shell":
			return "undefined", nil
		case "csharp":
			return "BsonUndefined.Value", nil
		case "go":
			return "bson.Undefined{}", nil
		}
	}
	return "", inputErrorf("Code export does not support %T values.", v)
}

func (g *codeWriter) long(n int64) string {
	s := strconv.FormatInt(n, 10)
	switch g.lang {
	case "shell":
		return `Long("` + s + `")`
	case "node":
		g.use("bson:Long")
		return `Long.fromString("` + s + `")`
	case "python":
		g.use("bson:Int64")
		return "Int64(" + s + ")"
	case "go":
		return "int64(" + s + ")"
	}
	return s + "L"
}

func (g *codeWriter) double(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		var names [3]string // NaN, +Inf, -Inf
		switch g.lang {
		case "shell", "node":
			names = [3]string{"NaN", "Infinity", "-Infinity"}
		case "python":
			names = [3]string{`float("nan")`, `float("inf")`, `float("-inf")`}
		case "java":
			names = [3]string{"Double.NaN", "Double.POSITIVE_INFINITY", "Double.NEGATIVE_INFINITY"}
		case "csharp":
			names = [3]string{"double.NaN", "double.PositiveInfinity", "double.NegativeInfinity"}
		case "go":
			g.use("go:math")
			names = [3]string{"math.NaN()", "math.Inf(1)", "math.Inf(-1)"}
		}
		switch {
		case math.IsNaN(f):
			return names[0]
		case f > 0:
			return names[1]
		}
		return names[2]
	}
	s := strconv.FormatFloat(f, 'g', -1, 64)
	if strings.ContainsAny(s, ".e") {
		return s
	}
	// An integral double would otherwise be sent as an integer.
	switch g.lang {
	case "shell":
		return "Double(" + s + ")"
	case "node":
		g.use("bson:Double")
		return "new Double(" + s + ")"
	}
	return s + ".0"
}

func (g *codeWriter) objectID(h string) string {
	switch g.lang {
	case "shell":
		return `ObjectId("` + h + `")`
	case "node":
		g.use("bson:ObjectId")
		return `new ObjectId("` + h + `")`
	case "python":
		g.use("bson:ObjectId")
		return `ObjectId("` + h + `")`
	case "java":
		g.use("org.bson.types.ObjectId")
	case "go":
		g.use("helper:objectID")
		return `objectID("` + h + `")`
	}
	return `new ObjectId("` + h + `")`
}

func (g *codeWriter) date(d bson.DateTime) string {
	ms := int64(d)
	t := d.Time().UTC()
	// Most date types and ISO-8601 parsers stop at four-digit years.
	inRange := t.Year() >= 1 && t.Year() <= 9999
	iso := t.Format("2006-01-02T15:04:05.000Z")
	switch g.lang {
	case "shell":
		if inRange {
			return `ISODate("` + iso + `")`
		}
		return fmt.Sprintf("new Date(%d)", ms)
	case "node":
		if inRange {
			return `new Date("` + iso + `")`
		}
		return fmt.Sprintf("new Date(%d)", ms)
	case "python":
		if inRange {
			g.use("datetime")
			return fmt.Sprintf("datetime(%d, %d, %d, %d, %d, %d, %d, tzinfo=timezone.utc)",
				t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond()/1000)
		}
		g.use("bson:DatetimeMS")
		return fmt.Sprintf("DatetimeMS(%d)", ms)
	case "java":
		g.use("java.util.Date")
		if inRange {
			g.use("java.time.Instant")
			return `Date.from(Instant.parse("` + iso + `"))`
		}
		return fmt.Sprintf("new Date(%dL)", ms)
	case "csharp":
		if inRange {
			return fmt.Sprintf("new DateTime(%d, %d, %d, %d, %d, %d, %d, DateTimeKind.Utc)",
				t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond()/1e6)
		}
		return fmt.Sprintf("new BsonDateTime(%dL)", ms)
	}
	g.use("go:time")
	return fmt.Sprintf("time.Date(%d, %d, %d, %d, %d, %d, %d, time.UTC)",
		t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond())
}

func (g *codeWriter) decimal(s string) string {
	q := g.quote(s)
	switch g.lang {
	case "node":
		g.use("bson:Decimal128")
		return "Decimal128.fromString(" + q + ")"
	case "python":
		g.use("bson:Decimal128")
	case "java":
		g.use("org.bson.types.Decimal128")
		return "Decimal128.parse(" + q + ")"
	case "csharp":
		return "Decimal128.Parse(" + q + ")"
	case "go":
		g.use("helper:decimal128")
		return "decimal128(" + q + ")"
	}
	return "Decimal128(" + q + ")"
}

func (g *codeWriter) regex(r bson.Regex) string {
	args := "(" + g.quote(r.Pattern) + ", " + g.quote(r.Options) + ")"
	switch g.lang {
	case "shell":
		return "BSONRegExp" + args
	case "node":
		g.use("bson:BSONRegExp")
		return "new BSONRegExp" + args
	case "python":
		g.use("bson:Regex")
		return "Regex" + args
	case "java":
		g.use("org.bson.BsonRegularExpression")
	case "go":
		return "bson.Regex{Pattern: " + g.quote(r.Pattern) + ", Options: " + g.quote(r.Options) + "}"
	}
	return "new BsonRegularExpression" + args
}

func (g *codeWriter) binary(b bson.Binary) string {
	data := base64.StdEncoding.EncodeToString(b.Data)
	uuid := ""
	if b.Subtype == bson.TypeBinaryUUID && len(b.Data) == 16 {
		h := hex.EncodeToString(b.Data)
		uuid = h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	}
	switch g.lang {
	case "shell":
		if uuid != "" {
			return `UUID("` + uuid + `")`
		}
		return fmt.Sprintf(`BinData(%d, "%s")`, b.Subtype, data)
	case "node":
		if uuid != "" {
			g.use("bson:UUID")
			return `new UUID("` + uuid + `")`
		}
		g.use("bson:Binary")
		return fmt.Sprintf(`new Binary(Buffer.from("%s", "base64"), %d)`, data, b.Subtype)
	case "python":
		g.use("bson:Binary")
		if uuid != "" {
			g.use("uuid")
			return `Binary.from_uuid(uuid.UUID("` + uuid + `"))`
		}
		g.use("base64")
		return fmt.Sprintf(`Binary(base64.b64decode("%s"), %d)`, data, b.Subtype)
	case "java":
		// Not java.util.UUID: that needs a uuidRepresentation on the client.
		g.use("java.util.Base64", "org.bson.types.Binary")
		return fmt.Sprintf(`new Binary((byte) %d, Base64.getDecoder().decode("%s"))`, int8(b.Subtype), data)
	case "csharp":
		if uuid != "" {
			return `new BsonBinaryData(Guid.Parse("` + uuid + `"), GuidRepresentation.Standard)`
		}
		return fmt.Sprintf(`new BsonBinaryData(Convert.FromBase64String("%s"), (BsonBinarySubType)%d)`, data, b.Subtype)
	}
	g.use("helper:base64Bytes")
	return fmt.Sprintf(`bson.Binary{Subtype: %d, Data: base64Bytes("%s")}`, b.Subtype, data)
}

func (g *codeWriter) timestamp(ts bson.Timestamp) string {
	switch g.lang {
	case "shell":
		return fmt.Sprintf("Timestamp({ t: %d, i: %d })", ts.T, ts.I)
	case "node":
		g.use("bson:Timestamp")
		return fmt.Sprintf("new Timestamp({ t: %d, i: %d })", ts.T, ts.I)
	case "python":
		g.use("bson:Timestamp")
		return fmt.Sprintf("Timestamp(%d, %d)", ts.T, ts.I)
	case "go":
		return fmt.Sprintf("bson.Timestamp{T: %d, I: %d}", ts.T, ts.I)
	case "java":
		g.use("org.bson.BsonTimestamp")
	}
	// Java and C# take signed 32-bit parts.
	return fmt.Sprintf("new BsonTimestamp(%d, %d)", int32(ts.T), int32(ts.I))
}

func (g *codeWriter) minMaxKey(which string) string {
	name := which + "Key"
	switch g.lang {
	case "shell":
		return name + "()"
	case "node":
		g.use("bson:" + name)
		return "new " + name + "()"
	case "python":
		g.use("bson:" + name)
		return name + "()"
	case "java":
		g.use("org.bson.types." + name)
		return "new " + name + "()"
	case "csharp":
		return "Bson" + name + ".Value"
	}
	return "bson." + name + "{}"
}

// javascript renders server-side code; scope is nil for code without scope.
func (g *codeWriter) javascript(code string, scope bson.D) (string, error) {
	q := g.quote(code)
	s, args := "", q
	if scope != nil {
		var err error
		if s, err = g.doc(scope); err != nil {
			return "", err
		}
		args += ", " + s
	}
	switch g.lang {
	case "shell":
		return "Code(" + args + ")", nil
	case "node":
		g.use("bson:Code")
		return "new Code(" + args + ")", nil
	case "python":
		g.use("bson:Code")
		return "Code(" + args + ")", nil
	case "java":
		if scope != nil {
			g.use("org.bson.types.CodeWithScope")
			return "new CodeWithScope(" + args + ")", nil
		}
		g.use("org.bson.types.Code")
		return "new Code(" + args + ")", nil
	case "csharp":
		if scope != nil {
			return "new BsonJavaScriptWithScope(" + args + ")", nil
		}
		return "new BsonJavaScript(" + args + ")", nil
	}
	if scope != nil {
		return "bson.CodeWithScope{Code: " + q + ", Scope: " + s + "}", nil
	}
	return "bson.JavaScript(" + q + ")", nil
}

func (g *codeWriter) symbol(s string) string {
	q := g.quote(s)
	switch g.lang {
	case "shell":
		return "BSONSymbol(" + q + ")"
	case "node":
		g.use("bson:BSONSymbol")
		return "new BSONSymbol(" + q + ")"
	case "java":
		g.use("org.bson.types.Symbol")
		return "new Symbol(" + q + ")"
	case "csharp":
		return "BsonSymbolTable.Lookup(" + q + ")"
	case "go":
		return "bson.Symbol(" + q + ")"
	}
	return q // PyMongo reads symbols as plain strings
}

// pipelineItems renders each stage of the request.
func (g *codeWriter) pipelineItems(req *codeRequest) ([]string, error) {
	items := make([]string, len(req.pipeline))
	for i, d := range req.pipeline {
		s, err := g.doc(d)
		if err != nil {
			return nil, err
		}
		items[i] = s
	}
	return items, nil
}

// renderedQuery holds the query's documents as literals; absent parts are "".
type renderedQuery struct{ filter, project, sort, collation string }

func (g *codeWriter) query(req *codeRequest) (r renderedQuery, err error) {
	if r.filter, err = g.doc(req.filter); err != nil {
		return r, err
	}
	for _, p := range []struct {
		d   bson.D
		out *string
	}{{req.project, &r.project}, {req.sort, &r.sort}} {
		if len(p.d) > 0 {
			if *p.out, err = g.doc(p.d); err != nil {
				return r, err
			}
		}
	}
	// The typed drivers build collations from options.Collation instead.
	if len(req.collDoc) > 0 && (g.lang == "shell" || g.lang == "node" || g.lang == "python") {
		r.collation, err = g.doc(req.collDoc)
	}
	return r, err
}

func (g *codeWriter) shell(req *codeRequest) (string, error) {
	out := "// mongosh " + g.quote(codeURI) + "\n" +
		"db.getSiblingDB(" + g.quote(req.db) + ").getCollection(" + g.quote(req.coll) + ")"
	if req.aggregate {
		items, err := g.pipelineItems(req)
		if err != nil {
			return "", err
		}
		return out + ".aggregate(" + g.list("[", "]", items, false) + ")\n", nil
	}
	q, err := g.query(req)
	if err != nil {
		return "", err
	}
	args := []string{q.filter}
	if q.project != "" {
		args = append(args, q.project)
	}
	out += g.list(".find(", ")", args, false)
	chain := func(method, arg string) { out += "\n" + g.indent("."+method+"("+arg+")", 1) }
	if q.sort != "" {
		chain("sort", q.sort)
	}
	if q.collation != "" {
		chain("collation", q.collation)
	}
	if req.skip > 0 {
		chain("skip", strconv.FormatInt(req.skip, 10))
	}
	if req.limit > 0 {
		chain("limit", strconv.FormatInt(req.limit, 10))
	}
	if req.maxTimeMS > 0 {
		chain("maxTimeMS", strconv.FormatInt(req.maxTimeMS, 10))
	}
	return out + "\n", nil
}

// numberOptions returns "name<sep>value" for each of skip, limit and maxTimeMS that is set.
func numberOptions(req *codeRequest, sep string, names [3]string) []string {
	var out []string
	for i, n := range [3]int64{req.skip, req.limit, req.maxTimeMS} {
		if n > 0 {
			out = append(out, names[i]+sep+strconv.FormatInt(n, 10))
		}
	}
	return out
}

func (g *codeWriter) node(req *codeRequest) (string, error) {
	var call string
	if req.aggregate {
		items, err := g.pipelineItems(req)
		if err != nil {
			return "", err
		}
		call = "coll.aggregate(" + g.list("[", "]", items, false) + ")"
	} else {
		q, err := g.query(req)
		if err != nil {
			return "", err
		}
		var opts []string
		if q.project != "" {
			opts = append(opts, "projection: "+q.project)
		}
		if q.sort != "" {
			opts = append(opts, "sort: "+q.sort)
		}
		if q.collation != "" {
			opts = append(opts, "collation: "+q.collation)
		}
		opts = append(opts, numberOptions(req, ": ", [3]string{"skip", "limit", "maxTimeMS"})...)
		args := []string{q.filter}
		if len(opts) > 0 {
			args = append(args, g.list("{", "}", opts, true))
		}
		call = g.list("coll.find(", ")", args, false)
	}
	imports := append([]string{"MongoClient"}, g.names("bson:")...)
	return "const " + g.list("{", "}", imports, true) + ` = require("mongodb");

async function main() {
  const client = new MongoClient(` + g.quote(codeURI) + `);
  try {
    const coll = client.db(` + g.quote(req.db) + `).collection(` + g.quote(req.coll) + `);
` + g.indent("const cursor = "+call+";", 2) + `
    for await (const doc of cursor) {
      console.log(doc);
    }
  } finally {
    await client.close();
  }
}

main().catch(console.error);
`, nil
}

func (g *codeWriter) python(req *codeRequest) (string, error) {
	var call string
	if req.aggregate {
		items, err := g.pipelineItems(req)
		if err != nil {
			return "", err
		}
		call = "coll.aggregate(" + g.list("[", "]", items, false) + ")"
	} else {
		q, err := g.query(req)
		if err != nil {
			return "", err
		}
		args := []string{q.filter}
		if q.project != "" {
			args = append(args, "projection="+q.project)
		}
		if q.sort != "" {
			pairs := make([]string, len(req.sort))
			for i, el := range req.sort {
				v, err := g.value(el.Value)
				if err != nil {
					return "", err
				}
				pairs[i] = "(" + g.quote(el.Key) + ", " + v + ")"
			}
			args = append(args, "sort="+g.list("[", "]", pairs, false))
		}
		if q.collation != "" {
			args = append(args, "collation="+q.collation)
		}
		args = append(args, numberOptions(req, "=", [3]string{"skip", "limit", "max_time_ms"})...)
		call = g.list("coll.find(", ")", args, false)
	}
	var std, third strings.Builder
	if g.used["base64"] {
		std.WriteString("import base64\n")
	}
	if g.used["uuid"] {
		std.WriteString("import uuid\n")
	}
	if g.used["datetime"] {
		std.WriteString("from datetime import datetime, timezone\n")
	}
	if std.Len() > 0 {
		std.WriteString("\n")
	}
	if names := g.names("bson:"); len(names) > 0 {
		third.WriteString("from bson import " + strings.Join(names, ", ") + "\n")
	}
	third.WriteString("from pymongo import MongoClient\n")
	return std.String() + third.String() + `
client = MongoClient(` + g.quote(codeURI) + `)
coll = client[` + g.quote(req.db) + `][` + g.quote(req.coll) + `]

cursor = ` + call + `
for doc in cursor:
    print(doc)
`, nil
}

// collationFields lists the set options of a collation other than the locale, rendering
// each with format, keyed by the option name.
func collationFields(c *options.Collation, format map[string]func() string) []string {
	var out []string
	for _, f := range []struct {
		name string
		set  bool
	}{
		{"caseLevel", c.CaseLevel}, {"caseFirst", c.CaseFirst != ""}, {"strength", c.Strength != 0},
		{"numericOrdering", c.NumericOrdering}, {"alternate", c.Alternate != ""},
		{"maxVariable", c.MaxVariable != ""}, {"normalization", c.Normalization}, {"backwards", c.Backwards},
	} {
		if f.set {
			out = append(out, format[f.name]())
		}
	}
	return out
}

func (g *codeWriter) javaCollation(c *options.Collation) string {
	g.use("com.mongodb.client.model.Collation")
	enum := func(method, typ, factory, arg string) string {
		g.use("com.mongodb.client.model." + typ)
		return "." + method + "(" + typ + "." + factory + "(" + arg + "))"
	}
	flag := func(name string) func() string { return func() string { return "." + name + "(true)" } }
	calls := append([]string{".locale(" + g.quote(c.Locale) + ")"}, collationFields(c, map[string]func() string{
		"caseLevel": flag("caseLevel"),
		"caseFirst": func() string {
			return enum("collationCaseFirst", "CollationCaseFirst", "fromString", g.quote(c.CaseFirst))
		},
		"strength": func() string {
			return enum("collationStrength", "CollationStrength", "fromInt", strconv.Itoa(c.Strength))
		},
		"numericOrdering": flag("numericOrdering"),
		"alternate": func() string {
			return enum("collationAlternate", "CollationAlternate", "fromString", g.quote(c.Alternate))
		},
		"maxVariable": func() string {
			return enum("collationMaxVariable", "CollationMaxVariable", "fromString", g.quote(c.MaxVariable))
		},
		"normalization": flag("normalization"),
		"backwards":     flag("backwards"),
	})...)
	calls = append(calls, ".build()")
	return "Collation.builder()\n" + g.indent(strings.Join(calls, "\n"), 1)
}

func (g *codeWriter) java(req *codeRequest) (string, error) {
	g.use("com.mongodb.client.*", "org.bson.Document")
	var stmt string
	if req.aggregate {
		items, err := g.pipelineItems(req)
		if err != nil {
			return "", err
		}
		g.use("java.util.Arrays")
		stmt = "AggregateIterable<Document> results = coll.aggregate(" + g.list("Arrays.asList(", ")", items, false) + ");"
	} else {
		q, err := g.query(req)
		if err != nil {
			return "", err
		}
		stmt = "FindIterable<Document> results = coll.find(" + q.filter + ")"
		chain := func(method, arg string) { stmt += "\n" + g.indent("."+method+"("+arg+")", 1) }
		if q.project != "" {
			chain("projection", q.project)
		}
		if q.sort != "" {
			chain("sort", q.sort)
		}
		if req.collation != nil {
			chain("collation", g.javaCollation(req.collation))
		}
		if req.skip > 0 {
			chain("skip", strconv.FormatInt(min(req.skip, math.MaxInt32), 10))
		}
		if req.limit > 0 {
			chain("limit", strconv.FormatInt(min(req.limit, math.MaxInt32), 10))
		}
		if req.maxTimeMS > 0 {
			g.use("java.util.concurrent.TimeUnit")
			chain("maxTime", strconv.FormatInt(req.maxTimeMS, 10)+", TimeUnit.MILLISECONDS")
		}
		stmt += ";"
	}
	var imports strings.Builder
	for _, n := range g.names("") {
		imports.WriteString("import " + n + ";\n")
	}
	return imports.String() + `
public class Main {
    public static void main(String[] args) {
        try (MongoClient client = MongoClients.create(` + g.quote(codeURI) + `)) {
            MongoCollection<Document> coll = client
                .getDatabase(` + g.quote(req.db) + `)
                .getCollection(` + g.quote(req.coll) + `);

` + g.indent(stmt, 3) + `
            for (Document doc : results) {
                System.out.println(doc.toJson());
            }
        }
    }
}
`, nil
}

func (g *codeWriter) csharpCollation(c *options.Collation) (string, error) {
	var bad error
	enum := func(name, typ, value string, members map[string]string) string {
		m, ok := members[value]
		if !ok {
			bad = inputErrorf("Collation: unsupported %s %q.", name, value)
		}
		return name + ": " + typ + "." + m
	}
	flag := func(name string) func() string { return func() string { return name + ": true" } }
	args := append([]string{g.quote(c.Locale)}, collationFields(c, map[string]func() string{
		"caseLevel": flag("caseLevel"),
		"caseFirst": func() string {
			return enum("caseFirst", "CollationCaseFirst", c.CaseFirst, map[string]string{"upper": "Upper", "lower": "Lower", "off": "Off"})
		},
		"strength":        func() string { return "strength: (CollationStrength)" + strconv.Itoa(c.Strength) },
		"numericOrdering": flag("numericOrdering"),
		"alternate": func() string {
			return enum("alternate", "CollationAlternate", c.Alternate, map[string]string{"non-ignorable": "NonIgnorable", "shifted": "Shifted"})
		},
		"maxVariable": func() string {
			return enum("maxVariable", "CollationMaxVariable", c.MaxVariable, map[string]string{"punct": "Punctuation", "space": "Space"})
		},
		"normalization": flag("normalization"),
		"backwards":     flag("backwards"),
	})...)
	return g.list("new Collation(", ")", args, false), bad
}

func (g *codeWriter) csharp(req *codeRequest) (string, error) {
	var stmt string
	if req.aggregate {
		items, err := g.pipelineItems(req)
		if err != nil {
			return "", err
		}
		pipeline := "new BsonDocument[0]"
		if len(items) > 0 {
			pipeline = g.list("new BsonDocument[] {", "}", items, true)
		}
		stmt = "var pipeline = " + pipeline + ";\nvar results = coll.Aggregate<BsonDocument>(pipeline);"
	} else {
		q, err := g.query(req)
		if err != nil {
			return "", err
		}
		var opts []string
		if req.collation != nil {
			c, err := g.csharpCollation(req.collation)
			if err != nil {
				return "", err
			}
			opts = append(opts, "Collation = "+c)
		}
		if req.maxTimeMS > 0 {
			opts = append(opts, "MaxTime = TimeSpan.FromMilliseconds("+strconv.FormatInt(req.maxTimeMS, 10)+")")
		}
		args := []string{"filter"}
		if len(opts) > 0 {
			args = append(args, g.list("new FindOptions {", "}", opts, true))
		}
		stmt = "var filter = " + q.filter + ";\nvar results = " + g.list("coll.Find(", ")", args, false)
		chain := func(method, arg string) { stmt += "\n" + g.indent("."+method+"("+arg+")", 1) }
		if q.project != "" {
			chain("Project", q.project)
		}
		if q.sort != "" {
			chain("Sort", q.sort)
		}
		if req.skip > 0 {
			chain("Skip", strconv.FormatInt(min(req.skip, math.MaxInt32), 10))
		}
		if req.limit > 0 {
			chain("Limit", strconv.FormatInt(min(req.limit, math.MaxInt32), 10))
		}
		stmt += ";"
	}
	return `using System;
using MongoDB.Bson;
using MongoDB.Driver;

var client = new MongoClient(` + g.quote(codeURI) + `);
var coll = client.GetDatabase(` + g.quote(req.db) + `).GetCollection<BsonDocument>(` + g.quote(req.coll) + `);

` + stmt + `
foreach (var doc in results.ToEnumerable())
{
    Console.WriteLine(doc);
}
`, nil
}

var goHelpers = []struct{ name, src string }{
	{"objectID", `func objectID(hex string) bson.ObjectID {
	id, err := bson.ObjectIDFromHex(hex)
	if err != nil {
		log.Fatal(err)
	}
	return id
}`},
	{"decimal128", `func decimal128(s string) bson.Decimal128 {
	d, err := bson.ParseDecimal128(s)
	if err != nil {
		log.Fatal(err)
	}
	return d
}`},
	{"base64Bytes", `func base64Bytes(s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		log.Fatal(err)
	}
	return b
}`},
}

func (g *codeWriter) golang(req *codeRequest) (string, error) {
	var stmt string
	if req.aggregate {
		items, err := g.pipelineItems(req)
		if err != nil {
			return "", err
		}
		// bson.A rather than mongo.Pipeline so an empty pipeline still uses the bson import.
		stmt = "pipeline := " + g.list("bson.A{", "}", items, false) + "\ncur, err := coll.Aggregate(ctx, pipeline)"
	} else {
		q, err := g.query(req)
		if err != nil {
			return "", err
		}
		var sets []string
		if q.project != "" {
			sets = append(sets, "SetProjection("+q.project+")")
		}
		if q.sort != "" {
			sets = append(sets, "SetSort("+q.sort+")")
		}
		if c := req.collation; c != nil {
			flag := func(name string) func() string { return func() string { return name + ": true" } }
			fields := append([]string{"Locale: " + g.quote(c.Locale)}, collationFields(c, map[string]func() string{
				"caseLevel":       flag("CaseLevel"),
				"caseFirst":       func() string { return "CaseFirst: " + g.quote(c.CaseFirst) },
				"strength":        func() string { return "Strength: " + strconv.Itoa(c.Strength) },
				"numericOrdering": flag("NumericOrdering"),
				"alternate":       func() string { return "Alternate: " + g.quote(c.Alternate) },
				"maxVariable":     func() string { return "MaxVariable: " + g.quote(c.MaxVariable) },
				"normalization":   flag("Normalization"),
				"backwards":       flag("Backwards"),
			})...)
			sets = append(sets, "SetCollation("+g.list("&options.Collation{", "}", fields, false)+")")
		}
		if req.skip > 0 {
			sets = append(sets, "SetSkip("+strconv.FormatInt(req.skip, 10)+")")
		}
		if req.limit > 0 {
			sets = append(sets, "SetLimit("+strconv.FormatInt(req.limit, 10)+")")
		}
		stmt = "filter := " + q.filter
		args := "ctx, filter"
		if len(sets) > 0 {
			stmt += "\nopts := options.Find().\n" + g.indent(strings.Join(sets, ".\n"), 1)
			args += ", opts"
		}
		stmt += "\ncur, err := coll.Find(" + args + ")"
	}

	ctx := "ctx := context.Background()"
	if req.maxTimeMS > 0 {
		g.use("go:time")
		ctx = "ctx, cancel := context.WithTimeout(context.Background(), " + strconv.FormatInt(req.maxTimeMS, 10) +
			"*time.Millisecond)\ndefer cancel()"
	}
	if g.used["helper:base64Bytes"] {
		g.use("go:encoding/base64")
	}
	std := append([]string{"context", "fmt", "log"}, g.names("go:")...)
	slices.Sort(std)
	var b strings.Builder
	b.WriteString("package main\n\nimport (\n")
	for _, n := range std {
		b.WriteString("\t" + g.quote(n) + "\n")
	}
	b.WriteString(`
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func main() {
` + g.indent(ctx, 1) + `
	client, err := mongo.Connect(options.Client().ApplyURI(` + g.quote(codeURI) + `))
	if err != nil {
		log.Fatal(err)
	}
	defer client.Disconnect(context.Background())
	coll := client.Database(` + g.quote(req.db) + `).Collection(` + g.quote(req.coll) + `)

` + g.indent(stmt, 1) + `
	if err != nil {
		log.Fatal(err)
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		fmt.Println(cur.Current)
	}
	if err := cur.Err(); err != nil {
		log.Fatal(err)
	}
}
`)
	for _, h := range goHelpers {
		if g.used["helper:"+h.name] {
			b.WriteString("\n" + h.src + "\n")
		}
	}
	return b.String(), nil
}
