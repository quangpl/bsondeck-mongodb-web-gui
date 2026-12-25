package explorer

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Explorer performs MongoDB operations on behalf of the web UI.
type Explorer struct{ Client *mongo.Client }

func New(c *mongo.Client) *Explorer { return &Explorer{Client: c} }

func (e *Explorer) Ping(ctx context.Context) error { return e.Client.Ping(ctx, nil) }

type ServerInfo struct {
	Version, Host, Process, StorageEngine, ReplicaSet                                               string
	IsWritablePrimary                                                                               bool
	Uptime                                                                                          time.Duration
	Connections, AvailableConnections, MemResidentMB, MemVirtualMB, NetworkInBytes, NetworkOutBytes int64
	Opcounters                                                                                      map[string]int64
}

func rawString(r bson.Raw, keys ...string) string {
	s, _ := r.Lookup(keys...).StringValueOK()
	return s
}

// ServerInfo requires buildInfo; hello and serverStatus are best effort since
// they may not be permitted for the connecting user.
func (e *Explorer) ServerInfo(ctx context.Context) (*ServerInfo, error) {
	admin := e.Client.Database("admin")
	bi, err := admin.RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}}).Raw()
	if err != nil {
		return nil, err
	}
	info := &ServerInfo{Version: rawString(bi, "version"), Opcounters: map[string]int64{}}

	if h, err := admin.RunCommand(ctx, bson.D{{Key: "hello", Value: 1}}).Raw(); err == nil {
		info.ReplicaSet = rawString(h, "setName")
		info.Host = rawString(h, "me")
		var ok bool
		if info.IsWritablePrimary, ok = h.Lookup("isWritablePrimary").BooleanOK(); !ok {
			info.IsWritablePrimary, _ = h.Lookup("ismaster").BooleanOK()
		}
	}

	ss, err := admin.RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Raw()
	if err != nil {
		return info, nil
	}
	if h := rawString(ss, "host"); h != "" {
		info.Host = h
	}
	info.Process = rawString(ss, "process")
	info.StorageEngine = rawString(ss, "storageEngine", "name")
	info.Uptime = time.Duration(toInt64(ss.Lookup("uptime"))) * time.Second
	info.Connections = toInt64(ss.Lookup("connections", "current"))
	info.AvailableConnections = toInt64(ss.Lookup("connections", "available"))
	info.MemResidentMB = toInt64(ss.Lookup("mem", "resident"))
	info.MemVirtualMB = toInt64(ss.Lookup("mem", "virtual"))
	info.NetworkInBytes = toInt64(ss.Lookup("network", "bytesIn"))
	info.NetworkOutBytes = toInt64(ss.Lookup("network", "bytesOut"))
	if oc, ok := ss.Lookup("opcounters").DocumentOK(); ok {
		if elems, err := oc.Elements(); err == nil {
			for _, el := range elems {
				info.Opcounters[el.Key()] = toInt64(el.Value())
			}
		}
	}
	return info, nil
}

type DBInfo struct {
	Name       string
	SizeOnDisk int64
	Empty      bool
}

func (e *Explorer) ListDatabases(ctx context.Context) ([]DBInfo, error) {
	res, err := e.Client.ListDatabases(ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	dbs := make([]DBInfo, len(res.Databases))
	for i, d := range res.Databases {
		dbs[i] = DBInfo{Name: d.Name, SizeOnDisk: d.SizeOnDisk, Empty: d.Empty}
	}
	sort.Slice(dbs, func(i, j int) bool { return dbs[i].Name < dbs[j].Name })
	return dbs, nil
}

type DBStats struct {
	Collections, Views, Objects, Indexes, DataSize, StorageSize, IndexSize, AvgObjSize int64
}

func (e *Explorer) DBStats(ctx context.Context, db string) (*DBStats, error) {
	r, err := e.Client.Database(db).RunCommand(ctx, bson.D{{Key: "dbStats", Value: 1}}).Raw()
	if err != nil {
		return nil, err
	}
	return &DBStats{
		Collections: toInt64(r.Lookup("collections")),
		Views:       toInt64(r.Lookup("views")),
		Objects:     toInt64(r.Lookup("objects")),
		Indexes:     toInt64(r.Lookup("indexes")),
		DataSize:    toInt64(r.Lookup("dataSize")),
		StorageSize: toInt64(r.Lookup("storageSize")),
		IndexSize:   toInt64(r.Lookup("indexSize")),
		AvgObjSize:  toInt64(r.Lookup("avgObjSize")),
	}, nil
}

type CollRef struct{ Name, Type string }

func (e *Explorer) CollectionNames(ctx context.Context, db string) ([]CollRef, error) {
	opts := options.ListCollections().SetNameOnly(true).SetAuthorizedCollections(true)
	specs, err := e.Client.Database(db).ListCollectionSpecifications(ctx, bson.D{}, opts)
	if err != nil {
		return nil, err
	}
	refs := make([]CollRef, 0, len(specs))
	for _, s := range specs {
		if !internalNamespace(s.Name) {
			refs = append(refs, CollRef{Name: s.Name, Type: s.Type})
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].Name < refs[j].Name })
	return refs, nil
}

// internalNamespace reports server-managed namespaces (time-series buckets,
// view definitions) that are noise in collection listings.
func internalNamespace(name string) bool {
	return strings.HasPrefix(name, "system.buckets.") || name == "system.views"
}

type CollInfo struct {
	Name, Type, ViewOn, Pipeline, Options                         string
	Capped, ReadOnly                                              bool
	Count, Size, StorageSize, AvgObjSize, TotalIndexSize, Indexes int64
}

func collInfoFromSpec(s mongo.CollectionSpecification) CollInfo {
	ci := CollInfo{Name: s.Name, Type: s.Type, ReadOnly: s.ReadOnly}
	o := s.Options
	if len(o) > 5 { // 5 bytes = empty BSON document
		// Compact: a listing holds these for every collection, and no page shows them.
		ci.Options = ToJSON(o, false)
		ci.ViewOn = rawString(o, "viewOn")
		ci.Capped, _ = o.Lookup("capped").BooleanOK()
		if p, err := o.LookupErr("pipeline"); err == nil {
			ci.Pipeline = ToJSON(p, false)
		}
	}
	return ci
}

// loadStats fills storage stats via $collStats, ignoring errors (e.g. missing
// privileges). Sharded clusters return one document per shard, so sum them.
func (e *Explorer) loadStats(ctx context.Context, db string, ci *CollInfo) {
	if ci.Type == "view" {
		return
	}
	pipeline := mongo.Pipeline{{{Key: "$collStats", Value: bson.D{{Key: "storageStats", Value: bson.D{}}}}}}
	cur, err := e.Client.Database(db).Collection(ci.Name).Aggregate(ctx, pipeline)
	if err != nil {
		return
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		st, ok := cur.Current.Lookup("storageStats").DocumentOK()
		if !ok {
			continue
		}
		ci.Count += toInt64(st.Lookup("count"))
		ci.Size += toInt64(st.Lookup("size"))
		ci.StorageSize += toInt64(st.Lookup("storageSize"))
		ci.TotalIndexSize += toInt64(st.Lookup("totalIndexSize"))
		if n := toInt64(st.Lookup("nindexes")); n > ci.Indexes {
			ci.Indexes = n
		}
	}
	if ci.Count > 0 {
		ci.AvgObjSize = ci.Size / ci.Count
	}
}

func (e *Explorer) ListCollections(ctx context.Context, db string) ([]CollInfo, error) {
	specs, err := e.Client.Database(db).ListCollectionSpecifications(ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	infos := make([]CollInfo, 0, len(specs))
	for _, s := range specs {
		if !internalNamespace(s.Name) {
			infos = append(infos, collInfoFromSpec(s))
		}
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name < infos[j].Name })

	// Bounded concurrency keeps databases with many collections responsive.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := range infos {
		wg.Add(1)
		sem <- struct{}{}
		go func(ci *CollInfo) {
			defer func() { <-sem; wg.Done() }()
			e.loadStats(ctx, db, ci)
		}(&infos[i])
	}
	wg.Wait()
	return infos, nil
}

func (e *Explorer) collSpec(ctx context.Context, db, coll string) (*mongo.CollectionSpecification, error) {
	specs, err := e.Client.Database(db).ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: coll}})
	if err != nil {
		return nil, err
	}
	if len(specs) == 0 {
		return nil, ErrNotFound
	}
	return &specs[0], nil
}

func (e *Explorer) CollInfo(ctx context.Context, db, coll string) (*CollInfo, error) {
	s, err := e.collSpec(ctx, db, coll)
	if err != nil {
		return nil, err
	}
	ci := collInfoFromSpec(*s)
	e.loadStats(ctx, db, &ci)
	return &ci, nil
}

type CreateCollOpts struct {
	Capped                                       bool
	SizeBytes, MaxDocs                           int64
	TimeField, MetaField, Granularity            string
	ExpireAfterSeconds                           int64
	Validator, ValidationLevel, ValidationAction string
	Collation                                    string // JSON document; empty = server default
	Clustered                                    bool   // store documents in a clustered index on _id
}

func (e *Explorer) CreateCollection(ctx context.Context, db, name string, o CreateCollOpts) error {
	if err := ValidateDBName(db); err != nil {
		return err
	}
	if err := ValidateCollName(name); err != nil {
		return err
	}
	opts := options.CreateCollection()
	if o.Capped {
		if o.SizeBytes <= 0 {
			return &InputError{Msg: "Capped collections need a maximum size in bytes."}
		}
		opts.SetCapped(true).SetSizeInBytes(o.SizeBytes)
		if o.MaxDocs > 0 {
			opts.SetMaxDocuments(o.MaxDocs)
		}
	}
	if tf := strings.TrimSpace(o.TimeField); tf != "" {
		ts := options.TimeSeries().SetTimeField(tf)
		if mf := strings.TrimSpace(o.MetaField); mf != "" {
			ts.SetMetaField(mf)
		}
		switch o.Granularity {
		case "":
		case "seconds", "minutes", "hours":
			ts.SetGranularity(o.Granularity)
		default:
			return &InputError{Msg: "Granularity must be seconds, minutes or hours."}
		}
		opts.SetTimeSeriesOptions(ts)
	} else if strings.TrimSpace(o.MetaField) != "" || o.Granularity != "" {
		return &InputError{Msg: "A time field is required for time series collections."}
	}
	if o.ExpireAfterSeconds < 0 {
		return &InputError{Msg: "Expire after seconds cannot be negative."}
	}
	if o.ExpireAfterSeconds > 0 {
		opts.SetExpireAfterSeconds(o.ExpireAfterSeconds)
	}
	validator, err := ParseDoc(o.Validator)
	if err != nil {
		return err
	}
	if len(validator) > 0 {
		opts.SetValidator(validator)
	}
	_, collation, err := parseCollation(o.Collation)
	if err != nil {
		return err
	}
	if collation != nil {
		opts.SetCollation(collation)
	}
	if o.Clustered {
		opts.SetClusteredIndex(bson.D{{Key: "key", Value: bson.D{{Key: "_id", Value: 1}}}, {Key: "unique", Value: true}})
	}
	if o.ValidationLevel != "" {
		if !validLevel(o.ValidationLevel) {
			return &InputError{Msg: "Validation level must be off, strict or moderate."}
		}
		opts.SetValidationLevel(o.ValidationLevel)
	}
	if o.ValidationAction != "" {
		if !validAction(o.ValidationAction) {
			return &InputError{Msg: "Validation action must be error or warn."}
		}
		opts.SetValidationAction(o.ValidationAction)
	}
	return e.Client.Database(db).CreateCollection(ctx, name, opts)
}

func (e *Explorer) CreateView(ctx context.Context, db, name, source, pipeline string) error {
	if err := ValidateDBName(db); err != nil {
		return err
	}
	if err := ValidateCollName(name); err != nil {
		return err
	}
	if strings.TrimSpace(source) == "" {
		return &InputError{Msg: "Choose a source collection for the view."}
	}
	p, err := ParseArray(pipeline)
	if err != nil {
		return err
	}
	return e.Client.Database(db).CreateView(ctx, name, source, p)
}

func (e *Explorer) RenameCollection(ctx context.Context, db, from, to string) error {
	// The server splits a namespace at its first dot, so db must not contain one.
	if err := ValidateDBName(db); err != nil {
		return err
	}
	if err := ValidateCollName(from); err != nil {
		return err
	}
	if err := ValidateCollName(to); err != nil {
		return err
	}
	if from == to {
		return &InputError{Msg: "The new name is the same as the current one."}
	}
	cmd := bson.D{
		{Key: "renameCollection", Value: db + "." + from},
		{Key: "to", Value: db + "." + to},
		{Key: "dropTarget", Value: false},
	}
	return e.Client.Database("admin").RunCommand(ctx, cmd).Err()
}

func (e *Explorer) DropCollection(ctx context.Context, db, name string) error {
	return e.Client.Database(db).Collection(name).Drop(ctx)
}

func (e *Explorer) DropDatabase(ctx context.Context, db string) error {
	return e.Client.Database(db).Drop(ctx)
}

type Validation struct{ Validator, Level, Action string }

func validLevel(s string) bool { return s == "off" || s == "strict" || s == "moderate" }

func validAction(s string) bool { return s == "error" || s == "warn" }

func (e *Explorer) GetValidation(ctx context.Context, db, coll string) (*Validation, error) {
	s, err := e.collSpec(ctx, db, coll)
	if err != nil {
		return nil, err
	}
	v := &Validation{Validator: "{}", Level: "strict", Action: "error"}
	if len(s.Options) == 0 {
		return v, nil
	}
	if d, ok := s.Options.Lookup("validator").DocumentOK(); ok {
		v.Validator = ToJSON(d, true)
	}
	if l := rawString(s.Options, "validationLevel"); l != "" {
		v.Level = l
	}
	if a := rawString(s.Options, "validationAction"); a != "" {
		v.Action = a
	}
	return v, nil
}

func (e *Explorer) SetValidation(ctx context.Context, db, coll string, v Validation) error {
	validator, err := ParseDoc(v.Validator)
	if err != nil {
		return err
	}
	level, action := v.Level, v.Action
	if level == "" {
		level = "strict"
	}
	if action == "" {
		action = "error"
	}
	if !validLevel(level) {
		return &InputError{Msg: "Validation level must be off, strict or moderate."}
	}
	if !validAction(action) {
		return &InputError{Msg: "Validation action must be error or warn."}
	}
	cmd := bson.D{
		{Key: "collMod", Value: coll},
		{Key: "validator", Value: validator},
		{Key: "validationLevel", Value: level},
		{Key: "validationAction", Value: action},
	}
	err = e.Client.Database(db).RunCommand(ctx, cmd).Err()
	var ce mongo.CommandError
	if errors.As(err, &ce) && ce.Code == 26 { // NamespaceNotFound
		return ErrNotFound
	}
	return err
}
