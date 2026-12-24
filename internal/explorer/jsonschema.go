package explorer

import (
	"bytes"
	"encoding/json"
	"strings"
)

type jsonSchemaNode struct {
	BSONType   any                        `json:"bsonType"` // string, or []string for mixed types
	Required   []string                   `json:"required,omitempty"`
	Properties map[string]*jsonSchemaNode `json:"properties,omitempty"`

	objects int64 // sampled values that were objects
	depth   int
}

// JSONSchema renders a sampled schema as a {"$jsonSchema": …} validator. A field is
// required when every sampled parent object had it. Array items are not described
// because sampling does not descend into arrays.
func JSONSchema(s *Schema) (string, error) {
	root := &jsonSchemaNode{BSONType: "object", objects: s.Sampled, depth: -1}
	nodes := make(map[string]*jsonSchemaNode, len(s.Fields))
	for _, f := range s.Fields { // parents sort before their children
		n := &jsonSchemaNode{depth: f.Depth}
		types := make([]string, len(f.Types))
		for i, t := range f.Types {
			types[i] = t.Type
			if t.Type == "object" {
				n.objects = t.Count
			}
		}
		if len(types) == 1 {
			n.BSONType = types[0]
		} else {
			n.BSONType = types
		}

		// Field names may themselves contain dots, so the parent is not derived from them.
		parent, name := root, f.Path
		if f.parent > 0 {
			if p := nodes[f.Path[:f.parent-1]]; p != nil && p.objects > 0 && p.depth == f.Depth-1 {
				parent, name = p, f.Path[f.parent:]
			}
		}
		if parent.Properties == nil {
			parent.Properties = map[string]*jsonSchemaNode{}
		}
		parent.Properties[name] = n
		if parent.objects > 0 && f.Count >= parent.objects {
			parent.Required = append(parent.Required, name)
		}
		nodes[f.Path] = n
	}

	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(map[string]*jsonSchemaNode{"$jsonSchema": root}); err != nil {
		return "", err
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}
