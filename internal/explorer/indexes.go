package explorer

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type IndexInfo struct {
	Name, Keys, Type, Partial string
	Unique, Sparse, Hidden    bool
	TTL                       *int64
	Size, Ops                 int64
	Since                     *time.Time
}

func (e *Explorer) ListIndexes(ctx context.Context, db, coll string) ([]IndexInfo, error) {
	c := e.Client.Database(db).Collection(coll)
	cur, err := c.Indexes().List(ctx)
	if err != nil {
		return nil, err
	}
	specs, _, err := readRaws(ctx, cur, 0, maxResultBytes)
	if err != nil {
		return nil, err
	}
	sizes := indexSizes(ctx, c)
	usage := indexUsage(ctx, c)

	out := make([]IndexInfo, 0, len(specs))
	for _, spec := range specs {
		name, _ := spec.Lookup("name").StringValueOK()
		keys, _ := spec.Lookup("key").DocumentOK()
		ix := IndexInfo{
			Name:   name,
			Keys:   ToJSON(keys, false),
			Type:   indexType(keys),
			Unique: truthy(spec.Lookup("unique")),
			Sparse: truthy(spec.Lookup("sparse")),
			Hidden: truthy(spec.Lookup("hidden")),
			Size:   sizes[name],
		}
		if pf, ok := spec.Lookup("partialFilterExpression").DocumentOK(); ok {
			ix.Partial = ToJSON(pf, false)
		}
		if ttl, ok := spec.Lookup("expireAfterSeconds").AsInt64OK(); ok {
			ix.TTL = &ttl
		}
		if u, ok := usage[name]; ok {
			ix.Ops = u.ops
			if !u.since.IsZero() {
				since := u.since
				ix.Since = &since
			}
		}
		out = append(out, ix)
	}
	return out, nil
}

func truthy(v bson.RawValue) bool {
	if b, ok := v.BooleanOK(); ok {
		return b
	}
	n, ok := v.AsFloat64OK()
	return ok && n != 0
}

func indexType(keys bson.Raw) string {
	elems, _ := keys.Elements()
	for _, el := range elems {
		switch s, _ := el.Value().StringValueOK(); s {
		case "text":
			return "text"
		case "2dsphere":
			return "2dsphere"
		case "2d", "geoHaystack":
			return "geo"
		case "hashed":
			return "hashed"
		}
	}
	for _, el := range elems {
		if strings.Contains(el.Key(), "$**") {
			return "wildcard"
		}
	}
	if len(elems) > 1 {
		return "compound"
	}
	return "regular"
}

// indexSizes is best effort: views, missing privileges or old servers just yield no sizes.
// Sharded collections report one document per shard, so sizes are summed.
func indexSizes(ctx context.Context, c *mongo.Collection) map[string]int64 {
	sizes := map[string]int64{}
	cur, err := c.Aggregate(ctx, bson.A{bson.D{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}}}}})
	if err != nil {
		return sizes
	}
	defer cur.Close(context.WithoutCancel(ctx))
	for cur.Next(ctx) {
		m, ok := cur.Current.Lookup("storageStats", "indexSizes").DocumentOK()
		if !ok {
			continue
		}
		elems, _ := m.Elements()
		for _, el := range elems {
			sizes[el.Key()] += rawInt(el.Value())
		}
	}
	return sizes
}

type indexUse struct {
	ops   int64
	since time.Time
}

func indexUsage(ctx context.Context, c *mongo.Collection) map[string]indexUse {
	usage := map[string]indexUse{}
	cur, err := c.Aggregate(ctx, bson.A{bson.D{{Key: "$indexStats", Value: bson.D{}}}})
	if err != nil {
		return usage
	}
	defer cur.Close(context.WithoutCancel(ctx))
	for cur.Next(ctx) {
		name, _ := cur.Current.Lookup("name").StringValueOK()
		u := usage[name]
		u.ops += rawInt(cur.Current.Lookup("accesses", "ops"))
		if t, ok := cur.Current.Lookup("accesses", "since").TimeOK(); ok && (u.since.IsZero() || t.Before(u.since)) {
			u.since = t
		}
		usage[name] = u
	}
	return usage
}

type IndexOpts struct {
	Keys, Name, Partial    string
	Unique, Sparse, Hidden bool
	TTLSeconds             int64
}

func (e *Explorer) CreateIndex(ctx context.Context, db, coll string, o IndexOpts) (string, error) {
	keys, err := ParseDoc(o.Keys)
	if err != nil {
		return "", fieldInputErr("Keys", err)
	}
	if len(keys) == 0 {
		return "", &InputError{Msg: `Index keys are required, e.g. {"email": 1} or {"name": "text"}.`}
	}
	opts := options.Index()
	if name := strings.TrimSpace(o.Name); name != "" {
		// A browser resolves such a name in the drop URL to another route.
		if name == "." || name == ".." {
			return "", &InputError{Msg: `An index cannot be named "." or "..".`}
		}
		opts.SetName(name)
	}
	if o.Unique {
		opts.SetUnique(true)
	}
	if o.Sparse {
		opts.SetSparse(true)
	}
	if o.Hidden {
		opts.SetHidden(true)
	}
	if o.TTLSeconds < 0 || o.TTLSeconds > math.MaxInt32 {
		return "", &InputError{Msg: "TTL must be between 0 and 2147483647 seconds."}
	}
	if o.TTLSeconds > 0 {
		opts.SetExpireAfterSeconds(int32(o.TTLSeconds))
	}
	partial, err := ParseDoc(o.Partial)
	if err != nil {
		return "", fieldInputErr("Partial filter", err)
	}
	if len(partial) > 0 {
		opts.SetPartialFilterExpression(partial)
	}
	name, err := e.Client.Database(db).Collection(coll).Indexes().CreateOne(ctx, mongo.IndexModel{Keys: keys, Options: opts})
	return name, redactValues(asInputErr(err))
}

// Server messages after which document values can be quoted, with their replacements.
var indexValueMarkers = [...]struct{ marker, text string }{
	{"dup key:", "duplicate values exist for this index key."},
	{"Can't extract geo keys", "Can't extract geo keys: a document has no valid location."},
	{"point not in interval", "a point is outside the index bounds."},
	{"language override unsupported", "language override unsupported."},
}

// redactValues cuts document values out of an index build error: creating an index does
// not grant reading documents.
func redactValues(err error) error {
	var ie *InputError
	if !errors.As(err, &ie) {
		return err
	}
	cut, text := len(ie.Msg), ""
	for _, m := range indexValueMarkers {
		if i := strings.Index(ie.Msg, m.marker); i >= 0 && i < cut {
			cut, text = i, m.text
		}
	}
	// Any message may append the document itself, and the "caused by" detail leading to
	// it can quote its values too.
	if i := strings.IndexByte(ie.Msg[:cut], '{'); i >= 0 {
		if j := strings.Index(ie.Msg[:i], "caused by"); j >= 0 {
			i = j
		}
		cut, text = i, "details omitted."
	}
	if cut == len(ie.Msg) {
		return err
	}
	return &InputError{Msg: ie.Msg[:cut] + text}
}

func (e *Explorer) DropIndex(ctx context.Context, db, coll, name string) error {
	if err := checkIndexName(name); err != nil {
		return err
	}
	return indexErr(e.Client.Database(db).Collection(coll).Indexes().DropOne(ctx, name))
}

func (e *Explorer) SetIndexHidden(ctx context.Context, db, coll, name string, hidden bool) error {
	if err := checkIndexName(name); err != nil {
		return err
	}
	return indexErr(e.Client.Database(db).RunCommand(ctx, bson.D{
		{Key: "collMod", Value: coll},
		{Key: "index", Value: bson.D{{Key: "name", Value: name}, {Key: "hidden", Value: hidden}}},
	}).Err())
}

func checkIndexName(name string) error {
	switch name {
	case "":
		return &InputError{Msg: "Index name is required."}
	case "_id_":
		return &InputError{Msg: "The _id index cannot be dropped or hidden."}
	case "*":
		return &InputError{Msg: "Name a single index."}
	}
	return nil
}

func indexErr(err error) error {
	var ce mongo.CommandError
	if errors.As(err, &ce) && ce.Code == 27 { // IndexNotFound
		return ErrNotFound
	}
	return asInputErr(err)
}
