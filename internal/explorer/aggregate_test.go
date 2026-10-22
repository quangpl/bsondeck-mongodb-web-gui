package explorer

import (
	"errors"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestCheckPipeline(t *testing.T) {
	only := func(names ...string) func(string) bool {
		return func(c string) bool {
			for _, n := range names {
				if n == c {
					return true
				}
			}
			return false
		}
	}
	readOnly := PipelinePolicy{Read: only("a", "b")}
	readWrite := PipelinePolicy{Read: only("a", "b"), Write: only("a", "b")}
	stage := func(name string, v any) bson.A { return bson.A{bson.D{{Key: name, Value: v}}} }
	lookup := func(from string) bson.D {
		return bson.D{{Key: "$lookup", Value: bson.D{
			{Key: "from", Value: from}, {Key: "localField", Value: "x"},
			{Key: "foreignField", Value: "_id"}, {Key: "as", Value: "j"},
		}}}
	}

	cases := []struct {
		name string
		p    bson.A
		pol  PipelinePolicy
		ok   bool
	}{
		{"match only", stage("$match", bson.D{{Key: "x", Value: 1}}), PipelinePolicy{}, true},
		{"$out denied without write", stage("$out", "a"), readOnly, false},
		{"$out allowed with write", stage("$out", "a"), readWrite, true},
		{"$out to other collection denied", stage("$out", "z"), readWrite, false},
		{"$out cross-db rejected", stage("$out", bson.D{{Key: "db", Value: "other"}, {Key: "coll", Value: "a"}}), readWrite, false},
		{"$merge string allowed", stage("$merge", "b"), readWrite, true},
		{"$merge into coll allowed", stage("$merge", bson.D{{Key: "into", Value: "b"}}), readWrite, true},
		{"$merge cross-db rejected", stage("$merge", bson.D{{Key: "into", Value: bson.D{{Key: "db", Value: "other"}, {Key: "coll", Value: "a"}}}}), readWrite, false},
		{"$lookup allowed", bson.A{lookup("b")}, readOnly, true},
		{"$lookup.from disallowed", bson.A{lookup("secret")}, readOnly, false},
		{"$lookup nil policy denies", bson.A{lookup("a")}, PipelinePolicy{}, false},
		{"$lookup cross-db rejected", stage("$lookup", bson.D{{Key: "from", Value: bson.D{{Key: "db", Value: "o"}, {Key: "coll", Value: "a"}}}}), readOnly, false},
		{"$lookup db key rejected", stage("$lookup", bson.D{{Key: "db", Value: "o"}, {Key: "from", Value: "a"}}), readOnly, false},
		{"$lookup nested pipeline checked", stage("$lookup", bson.D{{Key: "from", Value: "a"}, {Key: "pipeline", Value: bson.A{lookup("secret")}}}), readOnly, false},
		{"$facet nested $lookup denied", stage("$facet", bson.D{{Key: "f", Value: bson.A{lookup("secret")}}}), readOnly, false},
		{"$facet nested $lookup allowed", stage("$facet", bson.D{{Key: "f", Value: bson.A{lookup("a")}}}), readOnly, true},
		{"$unionWith string allowed", stage("$unionWith", "b"), readOnly, true},
		{"$unionWith string denied", stage("$unionWith", "secret"), readOnly, false},
		{"$unionWith doc nested pipeline checked", stage("$unionWith", bson.D{{Key: "coll", Value: "a"}, {Key: "pipeline", Value: bson.A{lookup("secret")}}}), readOnly, false},
		{"$graphLookup denied", stage("$graphLookup", bson.D{{Key: "from", Value: "secret"}}), readOnly, false},
		{"non-document stage", bson.A{"$match"}, readWrite, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckPipeline(tc.p, tc.pol)
			if tc.ok && err != nil {
				t.Fatalf("expected allowed, got %v", err)
			}
			if !tc.ok {
				var ie *InputError
				if !errors.As(err, &ie) {
					t.Fatalf("expected *InputError, got %v", err)
				}
			}
		})
	}
}
