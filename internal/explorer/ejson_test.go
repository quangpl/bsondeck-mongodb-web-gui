package explorer

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func lookup(t *testing.T, d bson.D, key string) any {
	t.Helper()
	for _, e := range d {
		if e.Key == key {
			return e.Value
		}
	}
	t.Fatalf("key %q missing in %v", key, d)
	return nil
}

func TestParseDocShellHelpers(t *testing.T) {
	in := `{
		"id": ObjectId("5f1d7f3e9c1a4b2d3e4f5a6b"),
		"at": ISODate("2024-01-31T12:00:00Z"),
		"day": new Date("2024-01-31"),
		"d2": Date('2024-01-31T12:00:00.500Z'),
		"long": NumberLong("9007199254740993"),
		"long2": NumberLong(42),
		"int": NumberInt(7),
		"dec": NumberDecimal("1.50"),
		"uuid": UUID("123e4567-e89b-12d3-a456-426614174000"),
		"ts": Timestamp(1700000000, 3),
		"note": "ObjectId(\"abc\") and NumberInt(1) stay as text",
		"exp": 1e3
	}`
	d, err := ParseDoc(in)
	if err != nil {
		t.Fatal(err)
	}
	oid, _ := bson.ObjectIDFromHex("5f1d7f3e9c1a4b2d3e4f5a6b")
	if got := lookup(t, d, "id"); got != oid {
		t.Errorf("id = %#v", got)
	}
	want := time.Date(2024, 1, 31, 12, 0, 0, 0, time.UTC)
	if got := lookup(t, d, "at"); got != bson.NewDateTimeFromTime(want) {
		t.Errorf("at = %#v", got)
	}
	if got := lookup(t, d, "day"); got != bson.NewDateTimeFromTime(time.Date(2024, 1, 31, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("day = %#v", got)
	}
	if got := lookup(t, d, "d2"); got != bson.NewDateTimeFromTime(want.Add(500*time.Millisecond)) {
		t.Errorf("d2 = %#v", got)
	}
	if got := lookup(t, d, "long"); got != int64(9007199254740993) {
		t.Errorf("long = %#v", got)
	}
	if got := lookup(t, d, "long2"); got != int64(42) {
		t.Errorf("long2 = %#v", got)
	}
	if got := lookup(t, d, "int"); got != int32(7) {
		t.Errorf("int = %#v", got)
	}
	if got, ok := lookup(t, d, "dec").(bson.Decimal128); !ok || got.String() != "1.50" {
		t.Errorf("dec = %#v", lookup(t, d, "dec"))
	}
	if got, ok := lookup(t, d, "uuid").(bson.Binary); !ok || got.Subtype != 4 || len(got.Data) != 16 {
		t.Errorf("uuid = %#v", lookup(t, d, "uuid"))
	}
	if got := lookup(t, d, "ts"); got != (bson.Timestamp{T: 1700000000, I: 3}) {
		t.Errorf("ts = %#v", got)
	}
	if got := lookup(t, d, "note"); got != `ObjectId("abc") and NumberInt(1) stay as text` {
		t.Errorf("note = %#v", got)
	}
	if got := lookup(t, d, "exp"); got != float64(1000) {
		t.Errorf("exp = %#v", got)
	}
}

func TestParseDocEmptyAndErrors(t *testing.T) {
	d, err := ParseDoc("  \n ")
	if err != nil || d == nil || len(d) != 0 {
		t.Fatalf("empty input: %v %v", d, err)
	}
	for _, in := range []string{
		`{"a": 1,}`,
		`{a: 1}`,
		`{'a': 1}`,
		`[1, 2]`,
		`{"a": ObjectId("xyz")}`,
		`{"a": NumberInt("x")}`,
		`{"a": {"$oid": "nothex"}}`,
		`{"a": 1} {"b": 2}`,
	} {
		_, err := ParseDoc(in)
		var ie *InputError
		if !errors.As(err, &ie) || ie.Msg == "" {
			t.Errorf("ParseDoc(%q) err = %v, want *InputError", in, err)
		}
	}
}

func TestParseArray(t *testing.T) {
	a, err := ParseArray(`[{"$match": {"_id": ObjectId("5f1d7f3e9c1a4b2d3e4f5a6b")}}, {"$limit": 5}]`)
	if err != nil || len(a) != 2 {
		t.Fatalf("ParseArray = %v, %v", a, err)
	}
	if _, ok := a[0].(bson.D); !ok {
		t.Errorf("stage type %T, want bson.D", a[0])
	}
	a, err = ParseArray(`{"$limit": 1}`)
	if err != nil || len(a) != 1 {
		t.Fatalf("single object: %v, %v", a, err)
	}
	if a, err = ParseArray(""); err != nil || len(a) != 0 {
		t.Fatalf("empty: %v, %v", a, err)
	}
	var ie *InputError
	if _, err := ParseArray(`"x"`); !errors.As(err, &ie) {
		t.Errorf("scalar err = %v", err)
	}
}

func TestEncodeDecodeID(t *testing.T) {
	for _, id := range []any{bson.NewObjectID(), "abc/def?x=1", int32(42), int64(42)} {
		enc := EncodeID(id)
		if enc == "" {
			t.Fatalf("EncodeID(%#v) empty", id)
		}
		got, err := DecodeID(enc)
		if err != nil {
			t.Fatalf("DecodeID(%q): %v", enc, err)
		}
		if !reflect.DeepEqual(got, id) {
			t.Errorf("round trip %#v → %#v", id, got)
		}
	}
	var ie *InputError
	if _, err := DecodeID("!!not-base64"); !errors.As(err, &ie) {
		t.Errorf("bad id err = %v", err)
	}
}

func TestToJSON(t *testing.T) {
	if got := ToJSON(bson.D{{Key: "a", Value: int32(1)}}, false); got != `{"a":1}` {
		t.Errorf("doc = %s", got)
	}
	if got := ToJSON("x", false); got != `"x"` {
		t.Errorf("string = %s", got)
	}
	if got := ToJSON(bson.A{int32(1), int32(2)}, true); got != "[\n  1,\n  2\n]" {
		t.Errorf("indented array = %q", got)
	}
}

func mustRaw(t *testing.T, d bson.D) bson.Raw {
	t.Helper()
	b, err := bson.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestColumns(t *testing.T) {
	docs := []bson.Raw{
		mustRaw(t, bson.D{{Key: "b", Value: 1}, {Key: "a", Value: 1}}),
		mustRaw(t, bson.D{{Key: "c", Value: 1}, {Key: "_id", Value: 1}, {Key: "a", Value: 1}}),
		mustRaw(t, bson.D{{Key: "d", Value: 1}}),
	}
	if got, want := Columns(docs, 0), []string{"_id", "b", "a", "c", "d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Columns = %v, want %v", got, want)
	}
	if got, want := Columns(docs, 3), []string{"_id", "b", "a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Columns max 3 = %v, want %v", got, want)
	}
}

func TestDocFromCells(t *testing.T) {
	long := ""
	for range 100 {
		long += "é"
	}
	oid := bson.NewObjectID()
	doc := DocFrom(mustRaw(t, bson.D{
		{Key: "_id", Value: oid},
		{Key: "s", Value: long},
		{Key: "n", Value: 3.5},
		{Key: "o", Value: bson.D{{Key: "x", Value: true}}},
		{Key: "z", Value: nil},
	}), "s", "n", "o", "z")
	if doc.IDText != "ObjectId('"+oid.Hex()+"')" {
		t.Errorf("IDText = %s", doc.IDText)
	}
	if got, _ := DecodeID(doc.ID); got != oid {
		t.Errorf("ID decodes to %#v", got)
	}
	if c := doc.Cells["s"]; c.Type != "string" || len([]rune(c.Text)) != 80 {
		t.Errorf("s cell = %+v", c)
	}
	if c := doc.Cells["n"]; c.Type != "number" || c.Text != "3.5" {
		t.Errorf("n cell = %+v", c)
	}
	if c := doc.Cells["o"]; c.Type != "object" || c.Text != `{"x":true}` {
		t.Errorf("o cell = %+v", c)
	}
	if c := doc.Cells["z"]; c.Type != "null" {
		t.Errorf("z cell = %+v", c)
	}
}

func TestValidateNames(t *testing.T) {
	for _, n := range []string{"shop", "my_db-1"} {
		if err := ValidateDBName(n); err != nil {
			t.Errorf("ValidateDBName(%q) = %v", n, err)
		}
	}
	for _, n := range []string{"", "a.b", "a b", "a/b", "a$b", string(make([]byte, 64))} {
		var ie *InputError
		if !errors.As(ValidateDBName(n), &ie) {
			t.Errorf("ValidateDBName(%q) accepted", n)
		}
	}
	for _, n := range []string{"users", "a.b", "with space"} {
		if err := ValidateCollName(n); err != nil {
			t.Errorf("ValidateCollName(%q) = %v", n, err)
		}
	}
	for _, n := range []string{"", "a$b", "system.users", "a\x00b"} {
		var ie *InputError
		if !errors.As(ValidateCollName(n), &ie) {
			t.Errorf("ValidateCollName(%q) accepted", n)
		}
	}
}

func TestToInt64(t *testing.T) {
	r := mustRaw(t, bson.D{{Key: "a", Value: int32(5)}, {Key: "b", Value: 2.9}, {Key: "c", Value: "x"}})
	if toInt64(r.Lookup("a")) != 5 || toInt64(r.Lookup("b")) != 2 || toInt64(r.Lookup("c")) != 0 || toInt64(int64(7)) != 7 {
		t.Error("toInt64 mismatch")
	}
}
