package explorer

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestModelNameMatching(t *testing.T) {
	for _, tc := range []struct {
		field, coll string
		want        bool
	}{
		{"userId", "users", true},
		{"user_id", "User", true},
		{"categoryIds", "categories", true},
		{"category_ids", "category", true},
		{"boxID", "boxes", true},
		{"orderItemId", "order_items", true},
		{"order_item_id", "orderItems", true},
		{"customer", "customers", true},
		{"userId", "user_groups", false},
		{"_id", "users", false},
		{"id", "users", false},
		{"paid", "pas", false},
	} {
		base, _ := refBase(tc.field)
		if got := sameName(base, foldName(tc.coll)); got != tc.want {
			t.Errorf("field %q vs collection %q: got %v, want %v", tc.field, tc.coll, got, tc.want)
		}
	}
}

func rawDoc(t *testing.T, d bson.D) bson.Raw {
	t.Helper()
	b, err := bson.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestModelReferenceCandidates(t *testing.T) {
	id := bson.NewObjectID()
	uuid := bson.Binary{Subtype: bson.TypeBinaryUUID, Data: make([]byte, 16)}
	c := newRefCollector([]string{"orders", "products", "users"})
	doc := rawDoc(t, bson.D{
		{Key: "_id", Value: id},
		{Key: "buyer", Value: id},
		{Key: "productIds", Value: bson.A{id, id, bson.NewObjectID()}},
		{Key: "meta", Value: bson.D{{Key: "user_id", Value: "u-1"}, {Key: "_id", Value: id}}},
		{Key: "orderId", Value: uuid},
		{Key: "userId", Value: int32(7)},
		{Key: "users", Value: int32(3)},    // a count
		{Key: "note", Value: "hello"},      // no matching collection
		{Key: "product", Value: ""},        // empty
		{Key: "orderIds", Value: bson.A{}}, // nothing to check
	})
	c.walk(doc, "", 0)
	clear(doc) // the cursor reuses its buffer; kept values must not point into it

	var got []string
	for path, cand := range c.byPath {
		got = append(got, fmt.Sprintf("%s values=%d many=%v oid=%v", path, len(cand.values), cand.many, cand.oid))
		for _, v := range cand.values {
			if v.Type == bson.TypeObjectID && v.ObjectID().IsZero() {
				t.Errorf("%s: value aliases the document buffer", path)
			}
		}
	}
	slices.Sort(got)
	want := []string{
		"buyer values=1 many=false oid=true",
		"meta._id values=1 many=false oid=true",
		"meta.user_id values=1 many=false oid=false",
		"orderId values=1 many=false oid=false",
		"productIds values=2 many=true oid=true",
		"userId values=1 many=false oid=false",
	}
	if !slices.Equal(got, want) {
		t.Errorf("candidates:\n got %q\nwant %q", got, want)
	}
}

func TestModelReferenceValuesAreBounded(t *testing.T) {
	c := newRefCollector(nil)
	for range modelMaxValues + 10 {
		c.walk(rawDoc(t, bson.D{{Key: "ref", Value: bson.NewObjectID()}}), "", 0)
	}
	if n := len(c.byPath["ref"].values); n != modelMaxValues {
		t.Errorf("kept %d values, want %d", n, modelMaxValues)
	}
}

func TestInferRelations(t *testing.T) {
	colls := []CollRef{{"a", "collection"}, {"orders", "collection"}, {"users", "collection"}}
	c := newRefCollector([]string{"a", "orders", "users"})
	userID := bson.NewObjectID()
	c.walk(rawDoc(t, bson.D{{Key: "userId", Value: userID}, {Key: "parent", Value: bson.NewObjectID()}}), "", 0)

	var tried []string
	got, partial := inferRelations(colls, []*refCollector{nil, c, nil}, func(target string, values []bson.RawValue) (int, error) {
		tried = append(tried, target)
		if target == "users" && values[0].ObjectID() == userID {
			return len(values), nil
		}
		return 0, nil
	})
	if partial || len(got) != 1 || got[0] != (ModelRelation{From: "orders", Field: "userId", To: "users", Matched: 1, Checked: 1}) {
		t.Errorf("relations = %+v", got)
	}
	// The name match goes first and settles userId; parent is tried everywhere.
	if want := []string{"users", "a", "orders", "users"}; !slices.Equal(tried, want) {
		t.Errorf("lookups = %v, want %v", tried, want)
	}
}

func TestInferRelationsPicksBestNameMatch(t *testing.T) {
	colls := []CollRef{{"user", "collection"}, {"users", "collection"}}
	c := newRefCollector([]string{"user", "users"})
	for range 3 {
		c.walk(rawDoc(t, bson.D{{Key: "userId", Value: bson.NewObjectID()}}), "", 0)
	}
	refs := []*refCollector{c, nil}
	got, partial := inferRelations(colls, refs, func(target string, _ []bson.RawValue) (int, error) {
		if target == "users" {
			return 3, nil
		}
		return 1, nil
	})
	if partial || len(got) != 1 || got[0].To != "users" || got[0].Matched != 3 {
		t.Errorf("relations = %+v, partial = %v", got, partial)
	}

	_, partial = inferRelations(colls, refs, func(string, []bson.RawValue) (int, error) {
		return 0, errors.New("boom")
	})
	if !partial {
		t.Error("a failed lookup must mark the result partial")
	}
}

func TestModelLongFieldNames(t *testing.T) {
	long := strings.Repeat("k", modelMaxPath+1)
	doc := rawDoc(t, bson.D{
		{Key: long, Value: bson.A{bson.NewObjectID()}},
		{Key: "o", Value: bson.D{{Key: long[:modelMaxPath-1], Value: bson.NewObjectID()}}},
		{Key: "ref", Value: bson.NewObjectID()},
	})
	c := newRefCollector(nil)
	c.walk(doc, "", 0)
	if len(c.byPath) != 1 || c.byPath["ref"] == nil {
		t.Errorf("got %d candidates, want only ref", len(c.byPath))
	}

	acc := &schemaAcc{fields: map[string]*FieldStat{}}
	schemaWalk(acc, doc, "", 0)
	fields, hidden := modelFields(acc, 1)
	if len(fields) != 2 || hidden != 2 {
		t.Errorf("fields=%d hidden=%d, want 2 and 2", len(fields), hidden)
	}
}

func TestModelFieldOrderAndCaps(t *testing.T) {
	d := bson.D{{Key: "a-x", Value: 1}, {Key: "a", Value: bson.D{{Key: "b", Value: "s"}}}}
	for i := range modelMaxFields {
		d = append(d, bson.E{Key: fmt.Sprintf("f%02d", i), Value: int32(i)})
	}
	d = append(d, bson.E{Key: "_id", Value: bson.NewObjectID()})
	acc := &schemaAcc{fields: map[string]*FieldStat{}}
	schemaWalk(acc, rawDoc(t, d), "", 0)

	fields, hidden := modelFields(acc, 1)
	if len(fields) != modelMaxFields || hidden != 4 {
		t.Fatalf("fields=%d hidden=%d", len(fields), hidden)
	}
	var head []string
	for _, f := range fields[:4] {
		head = append(head, f.Path+":"+f.Name)
	}
	if want := []string{"_id:_id", "a:a", "a.b:b", "a-x:a-x"}; !slices.Equal(head, want) {
		t.Errorf("order = %q, want %q", head, want)
	}

	colls := []CollRef{{"v", "view"}, {"system.profile", "collection"}}
	for i := range modelMaxColls + 2 {
		colls = append(colls, CollRef{fmt.Sprintf("c%02d", modelMaxColls+1-i), "collection"})
	}
	kept, omitted := modelSelect(colls)
	if len(kept) != modelMaxColls || omitted != 2 || kept[0].Name != "c00" {
		t.Errorf("kept=%d omitted=%d first=%v", len(kept), omitted, kept[0])
	}
}

func TestModelType(t *testing.T) {
	for want, types := range map[string][]TypeStat{
		"string":       {{Type: "null", Count: 5}, {Type: "string", Count: 5}},
		"int":          {{Type: "long", Count: 1}, {Type: "int", Count: 9}},
		"string | int": {{Type: "int", Count: 4}, {Type: "string", Count: 6}},
		"null":         {{Type: "null", Count: 10}},
	} {
		if got := modelType(&FieldStat{Count: 10, Types: types}); got != want {
			t.Errorf("modelType(%v) = %q, want %q", types, got, want)
		}
	}
}

func TestMermaidEscaping(t *testing.T) {
	evil := "x\"\n}\nclick y %%"
	m := &DataModel{
		Collections: []ModelCollection{
			{Name: evil, Fields: []ModelField{
				{Path: "_id", Type: "objectId"},
				{Path: evil, Type: "string | int", Ref: "my shop.users-v2"},
				{Path: "pk", Type: "bool"},
				{Path: "1st", Type: "int"},
			}},
			{Name: "my shop.users-v2"},
			{Name: "a\"b"},
			{Name: "a\\b"},
		},
		Relations: []ModelRelation{
			{From: evil, Field: evil, To: "my shop.users-v2", Many: true},
			{From: evil, Field: "gone", To: "not included"},
		},
	}
	got := Mermaid(m)

	entity := `"[^"%\\\r\n]+"`
	word := `[A-Za-z_][A-Za-z0-9_-]*`
	line := regexp.MustCompile(`^(erDiagram|    ` + entity + `( \{)?|        ` + word + ` ` + word + `( PK| FK)?( "[^"%\\]*")?|    \}|    ` +
		entity + ` \}o--o[{|] ` + entity + ` : "[^"%\\]+")$`)
	for _, l := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
		if !line.MatchString(l) {
			t.Errorf("unexpected line %q", l)
		}
	}
	for _, want := range []string{`"my shop.users-v2"`, `"a_b"`, `"a_b_2"`, "bool _pk", `int _1st "1st"`, "string_or_int", " FK "} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "not included") || strings.Count(got, "}o--") != 1 {
		t.Errorf("relations wrong:\n%s", got)
	}
}
