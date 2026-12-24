package explorer

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"strconv"
	"strings"
	"testing"
)

// checkGoSnippet parses a generated Go program and rejects unused imports, the usual
// way for a generator to emit code that does not compile.
func checkGoSnippet(t *testing.T, code string) {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", code, 0)
	if err != nil {
		t.Fatalf("%v\n%s", err, code)
	}
	used := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok {
			if id, ok := s.X.(*ast.Ident); ok {
				used[id.Name] = true
			}
		}
		return true
	})
	for _, im := range f.Imports {
		p, _ := strconv.Unquote(im.Path.Value)
		if !used[path.Base(p)] {
			t.Errorf("unused import %s in\n%s", p, code)
		}
	}
}

func TestCodeStringEscaping(t *testing.T) {
	const tricky = "MARK \"q\" 'a' \\ back\\u0041 line\nnext\r\ttab </script> ${x} #{y} \x01 \u2028 é"
	enc, err := json.Marshal(tricky)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range CodeLanguages {
		t.Run(l.ID, func(t *testing.T) {
			code, err := FindCode(l.ID, "db", "coll", Query{Filter: `{"s": ` + string(enc) + `}`})
			if err != nil {
				t.Fatal(err)
			}
			start := strings.Index(code, `"MARK`)
			if start < 0 {
				t.Fatalf("value missing:\n%s", code)
			}
			end := start + 1
			for end < len(code) && code[end] != '"' {
				if code[end] == '\\' {
					end++
				}
				end++
			}
			lit := code[start : end+1]
			if strings.ContainsAny(lit, "\n\r") {
				t.Fatalf("raw line break in literal %q", lit)
			}
			var got string
			switch l.ID {
			case "go":
				checkGoSnippet(t, code)
				got, err = strconv.Unquote(lit)
			case "java":
				// \uXXXX is expanded before lexing in Java, so it must never be used.
				if strings.Contains(strings.ReplaceAll(lit, `\\`, ""), `\u`) {
					t.Fatalf("unicode escape in Java literal %s", lit)
				}
				err = json.Unmarshal([]byte(strings.ReplaceAll(lit, `\001`, `\u0001`)), &got)
			default:
				err = json.Unmarshal([]byte(lit), &got)
			}
			if err != nil || got != tricky {
				t.Fatalf("literal %s decodes to %q (%v)", lit, got, err)
			}
		})
	}
}

func TestCodeTypedValues(t *testing.T) {
	q := Query{
		Filter: `{"_id": ObjectId("5f1d7f3e9c1a4b2d3e4f5a6b"), "at": ISODate("2024-01-31T12:00:00.500Z"),
			"n": NumberLong("9007199254740993"), "d": NumberDecimal("1.50"), "f": 2.0,
			"re": {"$regularExpression": {"pattern": "^a/b", "options": "i"}},
			"u": UUID("123e4567-e89b-12d3-a456-426614174000"), "z": null, "arr": [[1, null], []],
			"b": {"$binary": {"base64": "AQID", "subType": "80"}}, "ts": Timestamp(1, 2), "mn": {"$minKey": 1}}`,
		Project: `{"a": 1}`, Sort: `{"a": -1}`, Collation: `{"locale": "en", "strength": 2}`,
		Skip: 5, Limit: 7, MaxTimeMS: 1500,
	}
	want := map[string][]string{
		"shell": {`ObjectId("5f1d7f3e9c1a4b2d3e4f5a6b")`, `ISODate("2024-01-31T12:00:00.500Z")`, `Long("9007199254740993")`,
			`Decimal128("1.50")`, `Double(2)`, `BSONRegExp("^a/b", "i")`, `UUID("123e4567-e89b-12d3-a456-426614174000")`,
			`z: null`, `BinData(128, "AQID")`, `.sort({ a: -1 })`, `.skip(5)`, `.limit(7)`, `.maxTimeMS(1500)`, `.collation(`},
		"node": {`new ObjectId("`, `new Date("2024-01-31T12:00:00.500Z")`, `Long.fromString("9007199254740993")`,
			`Decimal128.fromString("1.50")`, `new Double(2)`, `new BSONRegExp("^a/b", "i")`, `new UUID("`, `z: null`,
			`sort: { a: -1 }`, `maxTimeMS: 1500`},
		"python": {`ObjectId("`, `datetime(2024, 1, 31, 12, 0, 0, 500000, tzinfo=timezone.utc)`, `Int64(9007199254740993)`,
			`Decimal128("1.50")`, `"f": 2.0`, `Regex("^a/b", "i")`, `Binary.from_uuid(`, `"z": None`, "import uuid\n",
			`sort=[("a", -1)]`, `max_time_ms=1500`},
		"java": {`new ObjectId("`, `Date.from(Instant.parse("2024-01-31T12:00:00.500Z"))`, `9007199254740993L`,
			`Decimal128.parse("1.50")`, `new BsonRegularExpression("^a/b", "i")`, `new Binary((byte) 4, `,
			`Arrays.asList(Arrays.asList(1, null), Arrays.asList())`, "import org.bson.types.ObjectId;",
			`.collationStrength(CollationStrength.fromInt(2))`, `.maxTime(1500, TimeUnit.MILLISECONDS)`},
		"csharp": {`new ObjectId("`, `new DateTime(2024, 1, 31, 12, 0, 0, 500, DateTimeKind.Utc)`, `9007199254740993L`,
			`Decimal128.Parse("1.50")`, `new BsonRegularExpression("^a/b", "i")`, `GuidRepresentation.Standard`,
			`BsonNull.Value`, `strength: (CollationStrength)2`, `.Limit(7)`},
		"go": {`objectID("5f1d7f3e9c1a4b2d3e4f5a6b")`, `time.Date(2024, 1, 31, 12, 0, 0, 500000000, time.UTC)`,
			`int64(9007199254740993)`, `decimal128("1.50")`, `Value: 2.0`, `bson.Regex{Pattern: "^a/b", Options: "i"}`,
			`base64Bytes("`, `Value: nil`, `func objectID(`, `SetLimit(7)`, `1500*time.Millisecond`},
	}
	for _, l := range CodeLanguages {
		t.Run(l.ID, func(t *testing.T) {
			code, err := FindCode(l.ID, "db", "coll", q)
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range append(want[l.ID], codeURI) {
				if !strings.Contains(code, s) {
					t.Errorf("missing %s in\n%s", s, code)
				}
			}
			if l.ID == "go" {
				checkGoSnippet(t, code)
			}
		})
	}
}

func TestAggregateCode(t *testing.T) {
	for _, l := range CodeLanguages {
		for _, p := range []string{"", `[{"$limit": 5}]`, `[{"$match": {"a": NumberDecimal("1")}}, {"$sort": {"a": 1}}]`} {
			code, err := AggregateCode(l.ID, "db", "coll", p)
			if err != nil {
				t.Fatalf("%s %s: %v", l.ID, p, err)
			}
			if l.ID == "go" {
				checkGoSnippet(t, code)
			}
		}
	}
	var ie *InputError
	for name, err := range map[string]error{
		"unknown language": errOnly(AggregateCode("cobol", "db", "coll", "[]")),
		"non-document":     errOnly(AggregateCode("go", "db", "coll", `["$match"]`)),
		"bad filter":       errOnly(FindCode("go", "db", "coll", Query{Filter: "{"})),
	} {
		if !errors.As(err, &ie) {
			t.Errorf("%s: expected *InputError, got %v", name, err)
		}
	}
}

func errOnly(_ string, err error) error { return err }
