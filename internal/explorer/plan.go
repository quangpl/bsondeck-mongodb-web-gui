package explorer

import (
	"slices"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// PlanStage is one node of an explain plan; Children feed their output into it.
type PlanStage struct {
	Stage, IndexName, Detail                      string
	NReturned, KeysExamined, DocsExamined, Millis int64
	HasStats                                      bool
	Children                                      []*PlanStage
}

const planDetailRunes = 200

// planInputs are the keys under which classic and slot-based plans nest their inputs.
var planInputs = []string{"inputStage", "outerStage", "innerStage", "thenStage", "elseStage"}

// explainPlan builds the stage tree from find or aggregate explain output, sharded or
// not. It returns nil when there is no recognizable plan.
func explainPlan(out bson.Raw) *PlanStage {
	if stages, ok := out.Lookup("stages").ArrayOK(); ok {
		return chainStages(nil, stages)
	}
	if shards, ok := out.Lookup("shards").DocumentOK(); ok {
		return shardedPipelinePlan(out, shards)
	}
	wp, ok := out.Lookup("queryPlanner", "winningPlan").DocumentOK()
	if !ok {
		return nil
	}
	exec, _ := out.Lookup("executionStats", "executionStages").DocumentOK()
	return winningPlan(wp, exec)
}

// winningPlan combines queryPlanner.winningPlan with its executionStages (empty when
// the plan was not executed).
func winningPlan(wp, exec bson.Raw) *PlanStage {
	if shards, ok := wp.Lookup("shards").ArrayOK(); ok {
		return shardedFindPlan(wp, exec, shards)
	}
	// The slot-based engine reports a logical queryPlan and a separate physical tree
	// that carries the statistics, linked by planNodeId.
	if qp, ok := wp.Lookup("queryPlan").DocumentOK(); ok {
		stats := map[int64]*PlanStage{}
		slotStats(exec, stats)
		return planTree(qp, stats)
	}
	// The classic executionStages tree is the winning plan annotated with statistics.
	if n := planTree(exec, nil); n != nil {
		return n
	}
	return planTree(wp, nil)
}

func planTree(d bson.Raw, slot map[int64]*PlanStage) *PlanStage {
	name, ok := d.Lookup("stage").StringValueOK()
	if !ok {
		return nil
	}
	n := &PlanStage{Stage: name, IndexName: rawString(d, "indexName"), Detail: planDetail(d)}
	if st := slot[toInt64(d.Lookup("planNodeId"))]; st != nil {
		n.HasStats, n.NReturned, n.Millis = true, st.NReturned, st.Millis
		n.KeysExamined, n.DocsExamined = st.KeysExamined, st.DocsExamined
	} else {
		setStats(n, d)
	}
	for _, c := range planChildren(d) {
		if child := planTree(c, slot); child != nil {
			n.Children = append(n.Children, child)
		}
	}
	return n
}

func planChildren(d bson.Raw) []bson.Raw {
	var out []bson.Raw
	for _, key := range planInputs {
		if c, ok := d.Lookup(key).DocumentOK(); ok {
			out = append(out, c)
		}
	}
	if arr, ok := d.Lookup("inputStages").ArrayOK(); ok {
		vals, _ := arr.Values()
		for _, v := range vals {
			if c, ok := v.DocumentOK(); ok {
				out = append(out, c)
			}
		}
	}
	return out
}

// slotStats sums slot-based engine statistics per logical plan node.
func slotStats(d bson.Raw, acc map[int64]*PlanStage) {
	if id := d.Lookup("planNodeId"); !id.IsZero() {
		st := acc[toInt64(id)]
		if st == nil {
			// Pre-order walk: the first physical stage seen produces the node's output.
			st = &PlanStage{}
			setStats(st, d)
			st.KeysExamined, st.DocsExamined = 0, 0
			acc[toInt64(id)] = st
		}
		st.KeysExamined += toInt64(d.Lookup("keysExamined"))
		if s := rawString(d, "stage"); s == "scan" || s == "seek" {
			st.DocsExamined += toInt64(d.Lookup("numReads"))
		}
	}
	for _, c := range planChildren(d) {
		slotStats(c, acc)
	}
}

// setStats copies the execution statistics of d, if it has any.
func setStats(n *PlanStage, d bson.Raw) {
	returned := d.Lookup("nReturned")
	if returned.IsZero() {
		return
	}
	n.HasStats = true
	n.NReturned = toInt64(returned)
	n.Millis = toInt64(d.Lookup("executionTimeMillisEstimate"))
	// Plan nodes use the short names, pipeline stages such as $lookup the "total" ones.
	n.KeysExamined = toInt64(d.Lookup("keysExamined")) + toInt64(d.Lookup("totalKeysExamined"))
	n.DocsExamined = toInt64(d.Lookup("docsExamined")) + toInt64(d.Lookup("totalDocsExamined"))
}

func planDetail(d bson.Raw) string {
	var parts []string
	for _, f := range [...]struct{ key, label string }{
		{"keyPattern", "keys"}, {"sortPattern", "sort"}, {"filter", "filter"}, {"transformBy", "projection"},
		{"limitAmount", "limit"}, {"skipAmount", "skip"}, {"foreignCollection", "from"},
	} {
		if v := d.Lookup(f.key); !v.IsZero() {
			parts = append(parts, f.label+" "+ToJSON(v, false))
		}
	}
	if rawString(d, "direction") == "backward" {
		parts = append(parts, "backward")
	}
	return truncateRunes(strings.Join(parts, ", "), planDetailRunes)
}

// chainStages stacks aggregation stages on top of input, so the last stage is the root.
func chainStages(input *PlanStage, stages bson.RawArray) *PlanStage {
	vals, _ := stages.Values()
	for _, v := range vals {
		d, ok := v.DocumentOK()
		if !ok {
			continue
		}
		// The operator is the "$…" key; its siblings are execution statistics.
		elems, _ := d.Elements()
		i := slices.IndexFunc(elems, func(el bson.RawElement) bool { return strings.HasPrefix(el.Key(), "$") })
		if i < 0 {
			continue
		}
		name, spec := elems[i].Key(), elems[i].Value()
		if name == "$cursor" || name == "$geoNearCursor" {
			c, _ := spec.DocumentOK()
			if input = explainPlan(c); input == nil {
				input = &PlanStage{Stage: name}
			}
			continue
		}
		n := &PlanStage{Stage: name, Detail: truncateRunes(ToJSON(spec, false), planDetailRunes)}
		setStats(n, d)
		if used, ok := d.Lookup("indexesUsed").ArrayOK(); ok {
			names, _ := used.Values()
			for _, ix := range names {
				if s, ok := ix.StringValueOK(); ok {
					if n.IndexName != "" {
						n.IndexName += ", "
					}
					n.IndexName += s
				}
			}
		}
		if input != nil {
			n.Children = []*PlanStage{input}
		}
		input = n
	}
	return input
}

func shardNode(name string, plan *PlanStage) *PlanStage {
	n := &PlanStage{Stage: "SHARD", Detail: name}
	if plan != nil {
		n.Children = []*PlanStage{plan}
	}
	return n
}

// shardedFindPlan handles winningPlan.shards, with statistics under executionStages.shards.
func shardedFindPlan(wp, exec bson.Raw, shards bson.RawArray) *PlanStage {
	root := &PlanStage{Stage: rawString(wp, "stage")}
	setStats(root, exec)
	stats := map[string]bson.Raw{}
	if arr, ok := exec.Lookup("shards").ArrayOK(); ok {
		vals, _ := arr.Values()
		for _, v := range vals {
			if d, ok := v.DocumentOK(); ok {
				stats[rawString(d, "shardName")], _ = d.Lookup("executionStages").DocumentOK()
			}
		}
	}
	vals, _ := shards.Values()
	for _, v := range vals {
		d, ok := v.DocumentOK()
		if !ok {
			continue
		}
		name := rawString(d, "shardName")
		inner, _ := d.Lookup("winningPlan").DocumentOK()
		root.Children = append(root.Children, shardNode(name, winningPlan(inner, stats[name])))
	}
	return root
}

// shardedPipelinePlan handles aggregate explains keyed by shard name, with the merging
// half of the pipeline on top.
func shardedPipelinePlan(out, shards bson.Raw) *PlanStage {
	elems, _ := shards.Elements()
	if len(elems) == 0 {
		return nil
	}
	root := &PlanStage{Stage: "SHARD_MERGE"}
	for _, el := range elems {
		d, _ := el.Value().DocumentOK()
		root.Children = append(root.Children, shardNode(el.Key(), explainPlan(d)))
	}
	if merger, ok := out.Lookup("splitPipeline", "mergerPart").ArrayOK(); ok {
		return chainStages(root, merger)
	}
	return root
}
