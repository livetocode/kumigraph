package schema

import "github.com/dgraph-io/gqlparser/v2/ast"

// Load turns a user schema into the complete API. It also returns what the backends need: the parsed
// schema and the names of the types that the user defined.
func Load(input string) (_ Schema, api *ast.Schema, types []string, err error) {
	h, err := NewHandler(input, false)
	if err != nil {
		return nil, nil, nil, err
	}
	s, err := FromString(h.GQLSchema(), 0)
	if err != nil {
		return nil, nil, nil, err
	}
	s.SetMeta(h.MetaInfo())
	return s, s.(*schema).schema, h.(*handler).originalDefs, nil
}

// Predicates gives the Dgraph predicate of each field, by type then by field. A field that comes from an
// interface is stored under the name of the interface.
func Predicates(s *ast.Schema) map[string]map[string]string { return dgraphMapping(s) }

// Print writes a complete API as GraphQL. types are the ones of the user, that come first.
func Print(api *ast.Schema, types []string) string { return Stringify(api, types, false) }

// DQL is the schema that Dgraph makes from input: the predicates with their indexes, and the types.
func DQL(input string) (string, error) {
	h, err := NewHandler(input, false)
	if err != nil {
		return "", err
	}
	return h.DGSchema(), nil
}
