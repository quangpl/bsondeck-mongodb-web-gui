package explorer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const (
	previewLimit     = 10
	previewMaxLimit  = 50
	previewMaxStages = 30
)

// StagePreview is the output of a pipeline up to and including one stage.
type StagePreview struct {
	Index       int    // 1-based position in the pipeline
	Name, Stage string // operator such as "$match", and the whole stage as JSON
	Docs        []Doc
	Columns     []string
	Took        time.Duration
	Error       string
	Skipped     bool // not executed: the prefix would write data
}

// PreviewStages runs every prefix of the pipeline with a small $limit appended. The whole
// pipeline is checked against pol first. $out and $merge are never executed, and the
// preview ends at the first failing stage.
func (e *Explorer) PreviewStages(ctx context.Context, db, coll, pipeline string, pol PipelinePolicy, limit int) ([]StagePreview, error) {
	if limit <= 0 {
		limit = previewLimit
	}
	limit = min(limit, previewMaxLimit)
	p, err := parsePipeline(pipeline, pol)
	if err != nil {
		return nil, err
	}
	if len(p) > previewMaxStages {
		return nil, inputErrorf("Stage preview supports at most %d stages.", previewMaxStages)
	}
	// One deadline for the whole preview, not per stage.
	ctx, cancel := context.WithTimeout(ctx, defaultMaxTime)
	defer cancel()

	out := make([]StagePreview, 0, len(p))
	writes := false
	budget := maxResultBytes // shared by all stages, which are all held at once
	for i, st := range p {
		d, _ := aggDoc(st) // CheckPipeline guarantees documents
		sp := StagePreview{Index: i + 1, Stage: ToJSON(d, true)}
		if len(d) > 0 {
			sp.Name = d[0].Key
		}
		if writes = writes || writesData(d); writes {
			sp.Skipped = true
			out = append(out, sp)
			continue
		}
		prefix := append(p[:i+1:i+1], bson.D{{Key: "$limit", Value: limit}})
		start := time.Now()
		raws, tooLarge, err := e.previewRun(ctx, db, coll, prefix, budget)
		sp.Took = time.Since(start)
		if err != nil {
			var ie *InputError
			if !errors.As(asInputErr(err), &ie) {
				return nil, err
			}
			sp.Error = ie.Msg
			return append(out, sp), nil
		}
		if tooLarge {
			sp.Error = fmt.Sprintf("Preview stopped: the stage documents exceed %d MB in total. Add a $project or $unset stage earlier.", maxResultBytes>>20)
			return append(out, sp), nil
		}
		for _, r := range raws {
			budget -= len(r)
		}
		sp.Columns = Columns(raws, 12)
		sp.Docs = docsFrom(raws, sp.Columns)
		out = append(out, sp)
	}
	return out, nil
}

// previewRun runs a prefix ending in $limit and reports whether its output exceeds budget.
func (e *Explorer) previewRun(ctx context.Context, db, coll string, p bson.A, budget int) ([]bson.Raw, bool, error) {
	opts := options.Aggregate().SetAllowDiskUse(true).SetBatchSize(previewMaxLimit + 1)
	cur, err := e.Client.Database(db).Collection(coll).Aggregate(ctx, p, opts)
	if err != nil {
		return nil, false, err
	}
	return readRaws(ctx, cur, 0, budget)
}
