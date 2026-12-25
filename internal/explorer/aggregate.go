package explorer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// PipelinePolicy decides which collections of the current database a pipeline may read
// from or write to. A nil func denies everything.
type PipelinePolicy struct{ Read, Write func(coll string) bool }

func (p PipelinePolicy) canRead(c string) bool  { return p.Read != nil && p.Read(c) }
func (p PipelinePolicy) canWrite(c string) bool { return p.Write != nil && p.Write(c) }

// CheckPipeline rejects stages that would reach collections the policy does not allow,
// including those nested in $lookup, $facet and $unionWith sub-pipelines, and any
// cross-database access.
func CheckPipeline(p bson.A, pol PipelinePolicy) error {
	// BSON keys end at the first NUL, so the server would read a different key than the
	// one checked here.
	if hasNULKey(p) {
		return &InputError{Msg: "Pipeline keys cannot contain null characters."}
	}
	return checkStages(p, pol)
}

func hasNULKey(v any) bool {
	if d, ok := aggDoc(v); ok {
		return slices.ContainsFunc(d, func(el bson.E) bool {
			return strings.IndexByte(el.Key, 0) >= 0 || hasNULKey(el.Value)
		})
	}
	a, ok := aggArray(v)
	return ok && slices.ContainsFunc(a, hasNULKey)
}

func checkStages(p bson.A, pol PipelinePolicy) error {
	for i, st := range p {
		stage, ok := aggDoc(st)
		if !ok {
			return &InputError{Msg: fmt.Sprintf("Stage %d must be a document like {\"$match\": {…}}.", i+1)}
		}
		for _, el := range stage {
			if err := checkStage(el.Key, el.Value, pol); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkStage(name string, v any, pol PipelinePolicy) error {
	switch name {
	case "$lookup", "$graphLookup", "$unionWith":
		var spec bson.D
		if s, ok := v.(string); ok && name == "$unionWith" {
			spec = bson.D{{Key: "coll", Value: s}}
		} else if spec, ok = aggDoc(v); !ok {
			return &InputError{Msg: name + " must be a document."}
		}
		collKey := "from"
		if name == "$unionWith" {
			collKey = "coll"
		}
		for _, el := range spec {
			switch el.Key {
			case "db":
				return &InputError{Msg: "Cross-database " + name + " is not allowed."}
			case collKey:
				c, ok := el.Value.(string)
				if !ok {
					return &InputError{Msg: fmt.Sprintf("%s.%s must be a collection name in this database.", name, collKey)}
				}
				if !pol.canRead(c) {
					return &InputError{Msg: fmt.Sprintf("%s: you do not have read access to collection %q.", name, c)}
				}
			case "pipeline":
				sub, ok := aggArray(el.Value)
				if !ok {
					return &InputError{Msg: name + ".pipeline must be an array."}
				}
				if err := checkStages(sub, pol); err != nil {
					return err
				}
			}
		}
	case "$facet":
		spec, ok := aggDoc(v)
		if !ok {
			return &InputError{Msg: "$facet must be a document of named pipelines."}
		}
		for _, el := range spec {
			sub, ok := aggArray(el.Value)
			if !ok {
				return &InputError{Msg: fmt.Sprintf("$facet.%s must be an array.", el.Key)}
			}
			if err := checkStages(sub, pol); err != nil {
				return err
			}
		}
	case "$out", "$merge":
		target := v
		if name == "$merge" {
			if spec, ok := aggDoc(v); ok {
				target = nil
				for _, el := range spec {
					if el.Key == "into" {
						target = el.Value
					}
				}
			}
		}
		var c string
		switch t := target.(type) {
		case string:
			c = t
		default:
			spec, ok := aggDoc(t)
			if !ok {
				return &InputError{Msg: name + " needs a target collection name."}
			}
			for _, el := range spec {
				switch el.Key {
				case "db":
					return &InputError{Msg: "Cross-database " + name + " is not allowed."}
				case "coll":
					c, _ = el.Value.(string)
				}
			}
		}
		if c == "" {
			return &InputError{Msg: name + " needs a target collection name."}
		}
		if !pol.canWrite(c) {
			return &InputError{Msg: fmt.Sprintf("%s: you do not have write access to collection %q.", name, c)}
		}
	}
	return nil
}

func aggDoc(v any) (bson.D, bool) {
	switch d := v.(type) {
	case bson.D:
		return d, true
	case bson.M:
		out := make(bson.D, 0, len(d))
		for k, val := range d {
			out = append(out, bson.E{Key: k, Value: val})
		}
		return out, true
	}
	return nil, false
}

func aggArray(v any) (bson.A, bool) {
	switch a := v.(type) {
	case bson.A:
		return a, true
	case []any:
		return a, true
	case []bson.D:
		out := make(bson.A, len(a))
		for i := range a {
			out[i] = a[i]
		}
		return out, true
	}
	return nil, false
}

// writesData reports whether stage is one that writes its input to a collection.
func writesData(stage any) bool {
	d, _ := aggDoc(stage)
	return slices.ContainsFunc(d, func(el bson.E) bool { return el.Key == "$out" || el.Key == "$merge" })
}

type AggResult struct {
	Docs      []Doc
	Columns   []string
	Took      time.Duration
	Truncated bool // more documents exist than are shown
	TooLarge  bool // Truncated because of maxResultBytes rather than the limit
}

func parsePipeline(pipeline string, pol PipelinePolicy) (bson.A, error) {
	p, err := ParseArray(pipeline)
	if err != nil {
		return nil, fieldInputErr("Pipeline", err)
	}
	if err := CheckPipeline(p, pol); err != nil {
		return nil, err
	}
	return p, nil
}

func (e *Explorer) Aggregate(ctx context.Context, db, coll, pipeline string, pol PipelinePolicy, limit int) (*AggResult, error) {
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 1000)
	p, err := parsePipeline(pipeline, pol)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, defaultMaxTime)
	defer cancel()
	start := time.Now()
	opts := options.Aggregate().SetAllowDiskUse(true).SetBatchSize(int32(limit + 1))
	cur, err := e.Client.Database(db).Collection(coll).Aggregate(ctx, p, opts)
	if err != nil {
		return nil, asInputErr(err)
	}
	raws, truncated, err := readRaws(ctx, cur, limit, maxResultBytes)
	if err != nil {
		return nil, asInputErr(err)
	}
	columns := Columns(raws, 12)
	return &AggResult{Docs: docsFrom(raws, columns), Columns: columns, Took: time.Since(start),
		Truncated: truncated, TooLarge: truncated && len(raws) < limit}, nil
}

func (e *Explorer) ExplainAggregate(ctx context.Context, db, coll, pipeline string, pol PipelinePolicy) (*Explain, error) {
	p, err := parsePipeline(pipeline, pol)
	if err != nil {
		return nil, err
	}
	// executionStats would run the pipeline; never do that for stages that write.
	verbosity := "executionStats"
	if slices.ContainsFunc(p, writesData) {
		verbosity = "queryPlanner"
	}
	cmd := bson.D{
		{Key: "aggregate", Value: coll},
		{Key: "pipeline", Value: p},
		{Key: "cursor", Value: bson.D{}},
		{Key: "allowDiskUse", Value: true},
	}
	ctx, cancel := context.WithTimeout(ctx, defaultMaxTime)
	defer cancel()
	return e.runExplain(ctx, db, cmd, verbosity)
}
