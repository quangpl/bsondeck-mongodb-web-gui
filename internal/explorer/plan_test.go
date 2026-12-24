package explorer

import (
	"fmt"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func explainRaw(t *testing.T, js string) bson.Raw {
	t.Helper()
	d, err := ParseDoc(js)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := bson.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// planString renders a tree as "STAGE[index nReturned/keys/docs](children)".
func planString(p *PlanStage) string {
	if p == nil {
		return "<nil>"
	}
	s := p.Stage
	if p.Stage == "SHARD" {
		s += " " + p.Detail
	}
	if p.IndexName != "" {
		s += " " + p.IndexName
	}
	if p.HasStats {
		s += fmt.Sprintf(" %d/%d/%d", p.NReturned, p.KeysExamined, p.DocsExamined)
	}
	if len(p.Children) > 0 {
		kids := make([]string, len(p.Children))
		for i, c := range p.Children {
			kids[i] = planString(c)
		}
		s += "(" + strings.Join(kids, ", ") + ")"
	}
	return s
}

func TestExplainPlan(t *testing.T) {
	cases := []struct{ name, explain, want string }{
		{"classic find", `{
			"queryPlanner": {"winningPlan": {"stage": "FETCH", "inputStage": {"stage": "IXSCAN", "indexName": "a_1"}}},
			"executionStats": {"executionStages": {"stage": "FETCH", "nReturned": 3, "docsExamined": 5,
				"inputStage": {"stage": "IXSCAN", "indexName": "a_1", "keyPattern": {"a": 1}, "nReturned": 5, "keysExamined": 5}}}
		}`, "FETCH 3/0/5(IXSCAN a_1 5/5/0)"},
		{"planner only", `{"queryPlanner": {"winningPlan": {"stage": "SORT", "inputStage": {"stage": "COLLSCAN"}}}}`,
			"SORT(COLLSCAN)"},
		{"slot based engine", `{
			"queryPlanner": {"winningPlan": {"queryPlan": {"stage": "GROUP", "planNodeId": 2,
				"inputStage": {"stage": "COLLSCAN", "planNodeId": 1}}, "slotBasedPlan": {}}},
			"executionStats": {"executionStages": {"stage": "mkbson", "planNodeId": 2, "nReturned": 2,
				"inputStage": {"stage": "group", "planNodeId": 2, "nReturned": 9,
					"inputStage": {"stage": "scan", "planNodeId": 1, "nReturned": 10, "numReads": 10}}}}
		}`, "GROUP 2/0/0(COLLSCAN 10/0/10)"},
		{"aggregate with $cursor", `{"stages": [
			{"$cursor": {"queryPlanner": {"winningPlan": {"stage": "COLLSCAN"}},
				"executionStats": {"executionStages": {"stage": "COLLSCAN", "nReturned": 4, "docsExamined": 4}}}, "nReturned": 4},
			{"$group": {"_id": "$a"}, "nReturned": 2},
			{"$sort": {"sortKey": {"_id": 1}}, "nReturned": 2}
		]}`, "$sort 2/0/0($group 2/0/0(COLLSCAN 4/0/4))"},
		{"sharded find", `{
			"queryPlanner": {"winningPlan": {"stage": "SHARD_MERGE", "shards": [
				{"shardName": "s0", "winningPlan": {"stage": "COLLSCAN"}},
				{"shardName": "s1", "winningPlan": {"stage": "COLLSCAN"}}]}},
			"executionStats": {"executionStages": {"stage": "SHARD_MERGE", "nReturned": 7, "shards": [
				{"shardName": "s1", "executionStages": {"stage": "COLLSCAN", "nReturned": 4}},
				{"shardName": "s0", "executionStages": {"stage": "COLLSCAN", "nReturned": 3}}]}}
		}`, "SHARD_MERGE 7/0/0(SHARD s0(COLLSCAN 3/0/0), SHARD s1(COLLSCAN 4/0/0))"},
		{"sharded aggregate", `{
			"shards": {
				"s0": {"stages": [{"$cursor": {"queryPlanner": {"winningPlan": {"stage": "COLLSCAN"}}}}]},
				"s1": {"queryPlanner": {"winningPlan": {"stage": "IXSCAN", "indexName": "a_1"}}}},
			"splitPipeline": {"mergerPart": [{"$group": {"_id": "$a"}}]}
		}`, "$group(SHARD_MERGE(SHARD s0(COLLSCAN), SHARD s1(IXSCAN a_1)))"},
		{"no plan", `{"ok": 1}`, "<nil>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := planString(explainPlan(explainRaw(t, tc.explain))); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}
