package explorer

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestJSONSchema(t *testing.T) {
	field := func(path string, depth int, count int64, types ...string) FieldStat {
		f := FieldStat{Path: path, Depth: depth, Count: count}
		if depth > 0 {
			f.parent = strings.LastIndexByte(path, '.') + 1
		}
		for _, typ := range types {
			f.Types = append(f.Types, TypeStat{Type: typ, Count: count / int64(len(types))})
		}
		return f
	}
	out, err := JSONSchema(&Schema{Sampled: 2, Fields: []FieldStat{
		field("_id", 0, 2, "objectId"),
		field("a", 0, 2, "object"),
		field("a.b", 1, 2, "string", "null"),
		field("a.c", 1, 1, "int"),
		field("opt", 0, 1, "array"),
		field("x.y", 0, 2, "long"), // a literal dotted field name, not nesting
	}})
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	const expected = `{"$jsonSchema": {"bsonType": "object", "required": ["_id", "a", "x.y"], "properties": {
		"_id": {"bsonType": "objectId"},
		"a": {"bsonType": "object", "required": ["b"], "properties": {
			"b": {"bsonType": ["string", "null"]}, "c": {"bsonType": "int"}}},
		"opt": {"bsonType": "array"},
		"x.y": {"bsonType": "long"}
	}}}`
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %s", out)
	}
}

func TestJSONSchemaLongDottedName(t *testing.T) {
	long := strings.Repeat("a.", 1<<20) + "z"
	raw, err := bson.Marshal(bson.D{{Key: "o", Value: bson.D{{Key: long, Value: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	acc := &schemaAcc{fields: map[string]*FieldStat{}}
	schemaWalk(acc, raw, "", 0)
	sc := &Schema{Sampled: 1, Fields: []FieldStat{*acc.fields["o"], *acc.fields["o."+long]}}
	out, err := JSONSchema(sc) // quadratic parent lookup would not finish
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Schema jsonSchemaNode `json:"$jsonSchema"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if o := got.Schema.Properties["o"]; o == nil || o.Properties[long] == nil {
		t.Error("long dotted name is not nested under its parent")
	}
}
