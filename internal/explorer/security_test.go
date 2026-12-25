package explorer

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

func wantInputErr(t *testing.T, name string, err error) {
	t.Helper()
	var ie *InputError
	if !errors.As(err, &ie) {
		t.Errorf("%s: expected *InputError, got %v", name, err)
	}
}

func TestCodeExportLimits(t *testing.T) {
	nest := func(n int, leaf string) string {
		return `{"a": ` + strings.Repeat("[", n) + leaf + strings.Repeat("]", n) + `}`
	}
	_, err := FindCode("shell", "db", "c", Query{Filter: nest(codeMaxDepth+1, "1")})
	wantInputErr(t, "depth", err)
	_, err = FindCode("shell", "db", "c", Query{Filter: nest(90, strings.Repeat("1,", 20000)+"1")})
	wantInputErr(t, "output", err)
	_, err = AggregateCode("go", "db", "c", `[{"$match": {"s": "`+strings.Repeat("x", codeMaxInput)+`"}}]`)
	wantInputErr(t, "input", err)
	if _, err := FindCode("java", "db", "c", Query{Filter: nest(10, "1")}); err != nil {
		t.Errorf("ordinary nesting: %v", err)
	}
}

func TestReadRawsBudget(t *testing.T) {
	doc := bson.D{{Key: "s", Value: strings.Repeat("x", 100)}}
	for budget, want := range map[int]int{1000: 3, 250: 2, 10: 0} {
		cur, err := mongo.NewCursorFromDocuments([]any{doc, doc, doc}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		raws, truncated, err := readRaws(context.Background(), cur, 0, budget)
		if err != nil || len(raws) != want || truncated != (want < 3) {
			t.Errorf("budget %d: %d docs, truncated %v, err %v", budget, len(raws), truncated, err)
		}
	}
}

// The importer has no collection, so these must fail before anything is inserted.
func TestCSVImportLimits(t *testing.T) {
	cols := make([]string, csvMaxColumns+1)
	for i := range cols {
		cols[i] = "c" + strconv.Itoa(i)
	}
	for name, input := range map[string]string{
		"columns": strings.Join(cols, ",") + "\n",
		"depth":   strings.Repeat("a.", csvMaxDepth) + "a\n1\n",
	} {
		im := &importer{ctx: context.Background()}
		wantInputErr(t, name, importCSV(bufio.NewReader(strings.NewReader(input)), im))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := importCSV(bufio.NewReader(strings.NewReader("a\n1\n")), &importer{ctx: ctx})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled import: %v", err)
	}
}

func TestCSVExportNeutralisesFormulas(t *testing.T) {
	cur, err := mongo.NewCursorFromDocuments([]any{bson.D{
		{Key: "=h", Value: "=1+1"}, {Key: "p", Value: "+1"}, {Key: "m", Value: "-x"}, {Key: "at", Value: "@a"},
		{Key: "tab", Value: "\tx"}, {Key: "sp", Value: "  =x"}, {Key: "n", Value: int32(-5)}, {Key: "ok", Value: "a=b"},
	}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	w := bufio.NewWriter(&b)
	if err := exportCSV(context.Background(), cur, w); err != nil {
		t.Fatal(err)
	}
	w.Flush()
	const want = "'=h,p,m,at,tab,sp,n,ok\n'=1+1,'+1,'-x,'@a,'\tx,'  =x,-5,a=b\n"
	if b.String() != want {
		t.Errorf("got %q, want %q", b.String(), want)
	}
}

func TestSchemaFieldCap(t *testing.T) {
	d := bson.D{}
	for i := range schemaMaxFields + 10 {
		d = append(d, bson.E{Key: "f" + strconv.Itoa(i), Value: 1})
	}
	raw, err := bson.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	acc := &schemaAcc{fields: map[string]*FieldStat{}}
	schemaWalk(acc, raw, "", 0)
	if len(acc.fields) != schemaMaxFields || !acc.truncated {
		t.Errorf("%d fields, truncated %v", len(acc.fields), acc.truncated)
	}
}

func TestInputSizeLimits(t *testing.T) {
	_, err := ParseArray("[" + strings.Repeat("1,", maxJSONValues) + "1]")
	wantInputErr(t, "values", err)
	if _, err := ParseDoc(`{"s": "` + strings.Repeat(",[{", maxJSONValues) + `"}`); err != nil {
		t.Errorf("text inside a string counted as values: %v", err)
	}
	nested := strings.Repeat("[", 20000) + strings.Repeat("]", 20000)
	_, err = DecodeID(base64.RawURLEncoding.EncodeToString([]byte(`{"_id":` + nested + `}`)))
	wantInputErr(t, "nested id", err)

	deep, err := ParseDoc(`{"a":` + strings.Repeat("[", 5000) + strings.Repeat("1,", 1000) + "1" + strings.Repeat("]", 5000) + `}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := ToJSON(deep, true); strings.Contains(got, "\n") {
		t.Errorf("deeply nested value indented to %d bytes", len(got))
	}
	wide := "a\n" + strings.Repeat(",", csvMaxColumns) + "\n"
	wantInputErr(t, "wide CSV record", importCSV(bufio.NewReader(strings.NewReader(wide)), &importer{ctx: context.Background()}))
}

// The explorer has no client, so reaching the server would panic.
func TestNamesRefusedBeforeServer(t *testing.T) {
	e := &Explorer{}
	ctx := context.Background()
	wantInputErr(t, "dotted database", e.RenameCollection(ctx, "a.b", "x", "y"))
	for _, n := range []string{".", ".."} {
		wantInputErr(t, "collection "+n, ValidateCollName(n))
		_, err := e.CreateIndex(ctx, "db", "c", IndexOpts{Keys: `{"a": 1}`, Name: n})
		wantInputErr(t, "index "+n, err)
	}
	wantInputErr(t, "NUL stage key", CheckPipeline(bson.A{bson.D{{Key: "$out\x00x", Value: "c"}}}, PipelinePolicy{}))
}

func TestIndexErrorHidesValues(t *testing.T) {
	err := redactValues(&InputError{Msg: `E11000 duplicate key error collection: db.c index: a_1 dup key: { a: "secret" }`})
	if strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "index: a_1") {
		t.Errorf("got %q", err)
	}
}

func TestIndexErrorCutsDocumentDumps(t *testing.T) {
	for name, msg := range map[string]string{
		"dump":            `Index build failed: c :: caused by :: bad point { loc: "secret" }`,
		"values in cause": `Index build failed :: caused by :: out of bounds, lng: secret :: caused by :: { a: 1 }`,
		"interval":        `point not in interval of [ -1, 1 ] :: caused by :: { loc: "secret" }`,
		"geo":             `Can't extract geo keys: { loc: "secret" } point not in interval`,
	} {
		err := redactValues(&InputError{Msg: msg})
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: got %q", name, err)
		}
	}
}

func TestPoolWaiterHonoursContext(t *testing.T) {
	p := NewPool()
	p.entries["c"] = &poolEntry{uri: "u", done: make(chan struct{})} // a connect still in flight
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := p.Get(ctx, "c", "u"); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}
