package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/schema"
)

// Every way to store a relation: one to one, one to many, many to many, its own inverse, and without an inverse.
const relations = `type Node { key: String! @id
  next: Node @hasInverse(field: previous) previous: Node
  parent: Node @hasInverse(field: children) children: [Node]
  sources: [Node] @hasInverse(field: targets) targets: [Node]
  friends: [Node] @hasInverse(field: friends)
  one: Node many: [Node] }`

// memory is the same data as the database, kept in the simplest way: the targets of each field of each node.
type memory map[string]map[string]map[string]bool

var inverses = map[string]string{"next": "previous", "previous": "next", "parent": "children", "children": "parent",
	"sources": "targets", "targets": "sources", "friends": "friends"}

func single(field string) bool {
	return field == "next" || field == "previous" || field == "parent" || field == "one"
}

func (m memory) unlink(field, a, b string) {
	delete(m[a][field], b)
	if inv := inverses[field]; inv != "" {
		delete(m[b][inv], a)
	}
}

func (m memory) link(field, a, b string) {
	if single(field) {
		for old := range maps.Clone(m[a][field]) {
			m.unlink(field, a, old)
		}
	}
	m[a][field][b] = true
	if inv := inverses[field]; inv != "" {
		if single(inv) {
			for old := range maps.Clone(m[b][inv]) {
				if old != a {
					m.unlink(inv, b, old)
				}
			}
		}
		m[b][inv][a] = true
	}
}

// TestRandomRelations writes at random, through every side of the relations, and reads everything after each write.
func TestRandomRelations(t *testing.T) {
	const seeds, writes = 6, 120
	fields := []string{"next", "previous", "parent", "children", "sources", "targets", "friends", "one", "many"}
	keys := strings.Split("abcdefgh", "")
	for seed := range uint64(seeds) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s, err := New(relations)
			if err != nil {
				t.Fatal(err)
			}
			s.Store.Pool = testdb.Open(t)
			if err := s.Store.Create(ctx); err != nil {
				t.Fatal(err)
			}
			do := func(q string, vars map[string]any) map[string]any {
				t.Helper()
				var out bytes.Buffer
				_, _ = s.Do(ctx, &schema.Request{Query: q, Variables: vars}).WriteTo(&out)
				var answer map[string]any
				if err := json.Unmarshal(out.Bytes(), &answer); err != nil || answer["errors"] != nil {
					t.Fatalf("%s\n%s", q, out.String())
				}
				return answer["data"].(map[string]any)
			}
			m := memory{}
			add := func(k string) {
				m[k] = map[string]map[string]bool{}
				for _, f := range fields {
					m[k][f] = map[string]bool{}
				}
			}
			for _, k := range keys {
				add(k)
			}
			do(`mutation { addNode(input: [{key: "`+strings.Join(keys, `"}, {key: "`)+`"}]) { numUids } }`, nil)

			r := rand.New(rand.NewPCG(seed, 1))
			pick := func(l []string) string { return l[r.IntN(len(l))] }
			ref := func(field, k string) string {
				if single(field) {
					return `{key: "` + k + `"}`
				}
				return `[{key: "` + k + `"}]`
			}
			read := `{ queryNode { key ` + strings.Join(fields, " { key } ") + ` { key } } }`
			var log []string
			for range writes {
				field, a, b := pick(fields), pick(keys), pick(keys)
				if a == b {
					continue // Dgraph refuses the same id twice in a mutation
				}
				var q string
				var vars map[string]any
				switch op := r.IntN(10); {
				case op < 6:
					q = fmt.Sprintf(`mutation { updateNode(input: {filter: {key: {eq: "%s"}}, set: {%s: %s}}) { numUids } }`, a, field, ref(field, b))
					m.link(field, a, b)
				case op < 8:
					if have := slices.Sorted(maps.Keys(m[a][field])); len(have) > 0 && r.IntN(4) > 0 {
						b = pick(have)
					}
					q = fmt.Sprintf(`mutation { updateNode(input: {filter: {key: {eq: "%s"}}, remove: {%s: %s}}) { numUids } }`, a, field, ref(field, b))
					if m[a][field][b] {
						m.unlink(field, a, b)
					}
				case op < 9:
					// a null in the text of the request is refused for a list, like in Dgraph
					q = `mutation($remove: NodePatch) { updateNode(input: {filter: {key: {eq: "` + a + `"}}, remove: $remove}) { numUids } }`
					vars = map[string]any{"remove": map[string]any{field: nil}}
					for old := range maps.Clone(m[a][field]) {
						m.unlink(field, a, old)
					}
				default: // deleted, and made again with a link: nothing of the old node may come back
					q = fmt.Sprintf(`mutation { deleteNode(filter: {key: {eq: "%s"}}) { numUids } addNode(input: [{key: "%s", %s: %s}]) { numUids } }`, a, a, field, ref(field, b))
					for _, other := range keys {
						for _, f := range fields {
							delete(m[other][f], a)
						}
					}
					add(a)
					m.link(field, a, b)
				}
				log = append(log, fmt.Sprint(q, vars))
				do(q, vars)
				got := memory{}
				for _, n := range do(read, nil)["queryNode"].([]any) {
					n := n.(map[string]any)
					k := n["key"].(string)
					got[k] = map[string]map[string]bool{}
					for _, f := range fields {
						got[k][f] = map[string]bool{}
						l, isList := n[f].([]any)
						if !isList && n[f] != nil {
							l = []any{n[f]}
						}
						for _, e := range l {
							got[k][f][e.(map[string]any)["key"].(string)] = true
						}
					}
				}
				if !reflect.DeepEqual(got, m) {
					t.Fatalf("after\n%s\n got %v\nwant %v", strings.Join(log, "\n"), got, m)
				}
			}
		})
	}
}
