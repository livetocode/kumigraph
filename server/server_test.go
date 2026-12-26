package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

const library = `
type Author { id: ID! name: String! @search(by: [exact]) books: [Book] @hasInverse(field: author) best: Book! }
type Book { isbn: String! @id title: String! author: Author! }`

func query(t *testing.T, s *Server, q string) (string, []any) {
	t.Helper()
	op, err := s.Schema.Operation(&schema.Request{Query: q})
	if err != nil {
		t.Fatal(err)
	}
	n, err := plan.Build(plan.NewAccess(s.Store.Model, nil, nil), op.Queries()[0])
	if err != nil {
		t.Fatal(err)
	}
	sql, args, err := s.Store.Query(n)
	if err != nil {
		t.Fatal(err)
	}
	return sql, args
}

func TestValuesAreParameters(t *testing.T) {
	s, err := New(library)
	if err != nil {
		t.Fatal(err)
	}
	const attack = `x'; DROP TABLE t; --`
	sql, args := query(t, s, `{ queryAuthor(filter: { name: { eq: "`+attack+`" } }, first: 3) { name books { title } } }`)
	if strings.Contains(sql, "DROP") || len(args) != 2 || args[0] != attack {
		t.Errorf("%s\n%v", sql, args)
	}
}

// A schema that anybody can have checked must not make the server ask an address.
func TestRemoteSchemaIsNotAsked(t *testing.T) {
	asked := false
	remote := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	defer remote.Close()
	for _, input := range []string{
		`type A { n: String! @id } type Query { x(id: String!): A @custom(http: {url: "` + remote.URL + `", method: POST, graphql: "query($id: String!) { x(id: $id) }"}) }`,
		`type A { n: String! @id b: String @custom(http: {url: "` + remote.URL + `", method: GET}) }`,
		`type A { n: String! @id } type Query { x(id: String!): A @custom(http: {url: "` + remote.URL + `", method: GET}) }`,
		`type A { n: String! @id } type Mutation { x(id: String!): A @ custom(http: {url: "` + remote.URL + `", method: GET}) }`,
		`type A { n: String! @id } type Query { x(id: String!): A @lambda }`,
		`type A { n: String! @id } type Query { x: [A] @custom(dql: "{ x(func: type(A)) { n } }") }`,
	} {
		if _, err := New(input); err == nil || !strings.Contains(err.Error(), "is not supported") {
			t.Errorf("%s: %v", input, err)
		}
	}
	if asked {
		t.Error("the address was asked")
	}
}

func TestRefusedSchemas(t *testing.T) {
	for name, tc := range map[string]struct{ schema, want string }{
		"auth":          {`type A @auth(query: { rule: "{$X: {is: \"a\"}}" }) { id: ID! n: String }`, "@auth"},
		"auth page":     {`type A @auth(query: { rule: "query { queryA(first: 1) { n } }" }) { id: ID! n: String }`, "first level of a rule"},
		"auth on DQL":   {`type A @auth(query: { rule: "query { queryB { n } }" }) { id: ID! n: String } type B { n: String }`, "expected only queryA"},
		"authorization": {"type A { id: ID! n: String }\n# Dgraph.Authorization {}", "Dgraph.Authorization"},
		"custom":        {`type A { id: ID! n: String @custom(http: {url: "http://x", method: GET}) }`, "@custom"},
		"default":       {`type A { id: ID! n: String @default(add: {value: "x"}) }`, "@default"},
		"lambda":        {`type A { id: ID! n: String @lambda }`, "@lambda"},
		"subscription":  {`type A @withSubscription { id: ID! n: String }`, "@withSubscription"},
		"list of geo":   {`type A { id: ID! n: [Point] }`, "a list of Point"},
		"long name":     {`type A` + strings.Repeat("a", 70) + ` { id: ID! n: String }`, "longer than"},
		"interfaces":    {`interface I { id: ID! a: [J] @hasInverse(field: b) } interface J { id: ID! b: [I] } type A implements I & J { n: String }`, "between two interfaces"},
		"own inverse":   {`type A { id: ID! a: A @hasInverse(field: a) }`, "its own inverse"},
		"language":      {`type A { id: ID! n: String @search(by: [term]) @dgraph(pred: "A.n@ja") }`, "language"},
		"no predicate":  {`type A { id: ID! b: [B] @dgraph(pred: "~B.a") } type B { id: ID! n: String }`, "B.a"},
		"same type":     {`type A @dgraph(type: "T") { id: ID! n: String } type B @dgraph(type: "T") { id: ID! m: String }`, "share"},
	} {
		if _, err := New(tc.schema); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
