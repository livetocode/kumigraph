package relay

import (
	"fmt"
	"slices"
	"strings"

	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/schema"
	"github.com/livetocode/kumigraph/server"
)

// Node is a node that a mutation names by its @id.
type Node struct {
	Type, Field, Value string
}

const maxNodes = 5 // that are read again after a mutation

// touched finds what the mutations of a request may write: the keys of the nodes that they name, or all when they choose
// the nodes in another way. blind tells whether they may add nodes without an @id.
func touched(s *server.Server, op schema.Operation) (keys []string, nodes []Node, all, blind bool) {
	seen := map[string]bool{}
	add := func(t *model.Type, f *model.Field, v any) {
		if v == nil {
			return
		}
		value := fmt.Sprint(v)
		k := f.Predicate + "=" + value // the types of an interface share its ids
		if seen[k] {
			return
		}
		seen[k] = true
		keys = append(keys, k)
		if len(nodes) < maxNodes && f.Scalar == "String" {
			nodes = append(nodes, Node{t.Name, f.Name, value})
		}
	}
	var walk func(t *model.Type, v any)
	var fields func(t *model.Type, v map[string]any) (named bool)
	walk = func(t *model.Type, v any) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(t, e)
			}
		case map[string]any:
			if t.Union { // {dogRef: {...}}
				for name, e := range v {
					for _, m := range t.Members {
						if strings.EqualFold(name, m.Name+"Ref") {
							walk(m, e)
						}
					}
				}
				return
			}
			blind = !fields(t, v) || blind
		}
	}
	fields = func(t *model.Type, v map[string]any) (named bool) {
		for name, e := range v {
			f := t.Field(name)
			switch {
			case f == nil || e == nil:
			case f.Kind == model.Link:
				walk(f.Target, e)
			case f.XID:
				add(t, f, e)
				named = true
			case f.Kind == model.UID:
				keys = append(keys, "uid="+fmt.Sprint(e))
				named = true
			}
		}
		return named
	}
	// named reads a filter that only gives ids: any other one may choose any node
	named := func(t *model.Type, filter map[string]any) bool {
		if len(filter) == 0 {
			return false
		}
		for name, e := range filter {
			f := t.Field(name)
			if f == nil || !f.XID {
				return false
			}
			ops, _ := e.(map[string]any)
			for op, v := range ops {
				switch l, isList := v.([]any); {
				case op == "eq" && v != nil:
					add(t, f, v)
				case op == "in" && isList:
					for _, one := range l {
						add(t, f, one)
					}
				default:
					return false
				}
			}
			if len(ops) == 0 {
				return false
			}
		}
		return true
	}
	for _, m := range op.Mutations() {
		if m.Name() == schema.Typename {
			continue
		}
		t := s.Store.Model.Types[m.MutatedType().Name()]
		if t == nil {
			return nil, nil, true, true
		}
		switch m.MutationType() {
		case schema.AddMutation:
			walk(t, m.ArgValue(schema.InputArgName))
		case schema.UpdateMutation:
			in, _ := m.ArgValue(schema.InputArgName).(map[string]any)
			filter, _ := in["filter"].(map[string]any)
			all = !named(t, filter) || all
			set, _ := in["set"].(map[string]any)
			remove, _ := in["remove"].(map[string]any)
			fields(t, set) // of nodes that exist: only the ones below may be new
			fields(t, remove)
		case schema.DeleteMutation:
			filter, _ := m.ArgValue(schema.FilterArgName).(map[string]any)
			all = !named(t, filter) || all
		default:
			all = true
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys), nodes, all, blind
}

// stateQuery reads the values of a node, the id of the ones that it is linked to, and how many are in its lists.
func stateQuery(m *model.Model, n Node) (string, bool) {
	t := m.Types[n.Type]
	if t == nil || t.Field(n.Field) == nil {
		return "", false
	}
	fields := []string{}
	for _, f := range t.Fields {
		switch {
		case f.Kind == model.UID, f.Scalar == model.Password, f.Embedding, f.Geo != "", f.Name == "vector_distance":
		case f.Kind == model.Scalar:
			fields = append(fields, f.Name)
		case f.List:
			if !f.Target.Union {
				fields = append(fields, f.Name+"Aggregate { count }")
			}
		default:
			ids := []string{"__typename"}
			for _, g := range f.Target.Fields {
				if g.XID {
					ids = append(ids, g.Name)
				}
			}
			fields = append(fields, f.Name+" { "+strings.Join(ids, " ")+" }")
		}
	}
	return fmt.Sprintf("query($id: String) { node: query%s(filter: {%s: {eq: $id}}) { __typename %s } }", t.Name, n.Field, strings.Join(fields, " ")), true
}

// uids lists the fields of type ID: each database gives its own, so a client that keeps them cannot change of database.
func uids(m *model.Model) (out []string) {
	for _, name := range m.Names {
		for _, f := range m.Types[name].Fields {
			if f.Kind == model.UID {
				out = append(out, f.String())
			}
		}
	}
	return out
}
