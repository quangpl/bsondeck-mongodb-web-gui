package explorer

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// ViewDefinition returns the source collection and pipeline (indented JSON) of a view.
func (e *Explorer) ViewDefinition(ctx context.Context, db, name string) (source, pipeline string, err error) {
	s, err := e.collSpec(ctx, db, name)
	if err != nil {
		return "", "", err
	}
	if s.Type != "view" {
		return "", "", &InputError{Msg: fmt.Sprintf("%q is not a view.", name)}
	}
	pipeline = "[]"
	if p, err := s.Options.LookupErr("pipeline"); err == nil {
		pipeline = ToJSON(p, true)
	}
	return rawString(s.Options, "viewOn"), pipeline, nil
}

// UpdateView replaces the source and pipeline of an existing view. pol must allow reading
// the source and everything the pipeline reaches.
func (e *Explorer) UpdateView(ctx context.Context, db, name, source, pipeline string, pol PipelinePolicy) error {
	if err := ValidateDBName(db); err != nil {
		return err
	}
	if err := ValidateCollName(name); err != nil {
		return err
	}
	if strings.TrimSpace(source) == "" {
		return &InputError{Msg: "Choose a source collection for the view."}
	}
	if !pol.canRead(source) {
		return &InputError{Msg: fmt.Sprintf("You do not have read access to collection %q.", source)}
	}
	p, err := parsePipeline(pipeline, pol)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(p, writesData) {
		return &InputError{Msg: "A view pipeline cannot contain $out or $merge."}
	}
	ctx, cancel := context.WithTimeout(ctx, defaultMaxTime)
	defer cancel()
	err = e.Client.Database(db).RunCommand(ctx, bson.D{
		{Key: "collMod", Value: name},
		{Key: "viewOn", Value: source},
		{Key: "pipeline", Value: p},
	}).Err()
	var ce mongo.CommandError
	if errors.As(err, &ce) && ce.Code == 26 { // NamespaceNotFound
		return ErrNotFound
	}
	return asInputErr(err)
}
