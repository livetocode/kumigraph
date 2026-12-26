package server

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

const zoo = `
interface Animal { id: ID! name: String! @search(by: [exact, term]) }
type Dog implements Animal { breed: String owner: Owner }
type Cat implements Animal { lives: Int owner: Owner }
type Owner { login: String! @id name: String dogs: [Dog] @hasInverse(field: owner) cats: [Cat] @hasInverse(field: owner) }`

// statements describes what the server would do for a request, without a database.
func statements(s *Server, req *schema.Request) string {
	op, err := s.Schema.Operation(req)
	if err != nil {
		return "error: " + err.Error()
	}
	out := ""
	for _, q := range op.Queries() {
		if q.Skip() || !q.Include() {
			out += "skipped\n"
			continue
		}
		if q.QueryType() == schema.SchemaQuery {
			b, err := schema.Introspect(q)
			slices.Sort(b) // the types come in any order, with or without the cache
			out += fmt.Sprintf("%s %v\n", b, err)
			continue
		}
		n, err := plan.Build(plan.NewAccess(s.Store.Model, nil, nil), q)
		if err != nil {
			out += err.Error() + "\n"
			continue
		}
		sql, args, err := s.Store.Query(n)
		out += fmt.Sprintf("%s %v %v\n", sql, args, err)
	}
	for _, m := range op.Mutations() {
		args, _ := json.Marshal(m.Arguments())
		out += fmt.Sprintf("%s %s\n", m.Name(), args)
		for _, f := range m.SelectionSet() {
			out += fmt.Sprintf("%s %v\n", f.Name(), f.Cascade())
		}
	}
	return out
}

func checkCache(t *testing.T, input string, reqs []*schema.Request) {
	s, err := New(input)
	if err != nil {
		t.Fatal(err)
	}
	clone := func(r *schema.Request) *schema.Request { // the variables are written to while they are validated
		b, _ := json.Marshal(r.Variables)
		c := *r
		c.Variables = nil
		_ = json.Unmarshal(b, &c.Variables)
		return &c
	}
	want := make([]string, len(reqs))
	for i, r := range reqs {
		c := clone(r)
		c.Query += "\n#" + fmt.Sprint(i) // another text, so never from the cache
		want[i] = statements(s, c)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 2 {
				for i, r := range reqs {
					if got := statements(s, clone(r)); got != want[i] {
						t.Errorf("request %d %s\ngot  %s\nwant %s", i, r.Query, got, want[i])
						return
					}
				}
			}
		})
	}
	wg.Wait()
}

func TestCachedRequests(t *testing.T) {
	var reqs []*schema.Request
	add := func(q, op string, vars ...map[string]any) {
		for _, v := range vars {
			reqs = append(reqs, &schema.Request{Query: q, OperationName: op, Variables: v})
		}
	}
	type m = map[string]any
	add(`query($n: String!, $f: Int) { queryAnimal(filter: {name: {eq: $n}}, first: $f) { __typename name ...d ... on Cat { lives } } } fragment d on Dog { breed owner { ...o } } fragment o on Owner { login }`, "",
		m{"n": "a"}, m{"n": "b", "f": 3}, m{}, m{"n": nil}, m{"n": "a", "f": "x"})
	add(`query($x: Boolean!) { queryDog { name breed @include(if: $x) owner @skip(if: $x) { login } } }`, "", m{"x": true}, m{"x": false})
	add(`query($x: Boolean!) { queryOwner { login dogs @include(if: $x) { name } } }`, "", m{"x": false}, m{"x": true})
	add(`query($c: [String]) { queryDog @cascade(fields: $c) { name breed } }`, "", m{"c": []any{"breed"}}, m{"c": []any{"name"}}, m{"c": []any{"nope"}})
	add(`query A { queryDog { name } } query B { queryCat { lives } }`, "A", m{})
	add(`query A { queryDog { name } } query B { queryCat { lives } }`, "B", m{})
	add(`query A { queryDog { name } } query B { queryCat { lives } }`, "", m{})
	add(`mutation($i: [AddDogInput!]!) { addDog(input: $i) @cascade { dog { name owner { login } } numUids } }`, "",
		m{"i": []any{m{"name": "a", "owner": m{"login": "x"}}}}, m{"i": []any{m{"name": "b"}}}, m{"i": []any{m{}}})
	add(`{ __schema { queryType { name } } __type(name: "Dog") { fields { name } } }`, "", m{})
	add(`{ queryDog { nope } }`, "", m{})
	checkCache(t, zoo, reqs)
}

// TestCachedReal does it with requests of a real application, when they are there: KUMIGRAPH_REAL=schema,requests
func TestCachedReal(t *testing.T) {
	var schemaFile, requests string
	if n, _ := fmt.Sscanf(os.Getenv("KUMIGRAPH_REAL"), "%s %s", &schemaFile, &requests); n != 2 {
		t.Skip("KUMIGRAPH_REAL is not set")
	}
	input, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(requests)
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Bodies []*schema.Request }
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	var reqs []*schema.Request
	for _, c := range cases {
		reqs = append(reqs, c.Bodies[:min(len(c.Bodies), 300)]...)
	}
	checkCache(t, string(input), reqs)
	t.Log(len(reqs), "requests")
}

func TestCacheForgets(t *testing.T) {
	s, err := New(zoo)
	if err != nil {
		t.Fatal(err)
	}
	req := func(i int) *schema.Request {
		return &schema.Request{Query: fmt.Sprintf(`{ queryDog(filter: {name: {eq: "%0500d"}}) { name } }`, i)}
	}
	for i := range 5000 {
		if _, err := s.Schema.Operation(req(i)); err != nil {
			t.Fatal(err)
		}
	}
	c := reflect.ValueOf(s.Schema).Elem().FieldByName("cache")
	if n := c.FieldByName("young").Len() + c.FieldByName("old").Len(); n == 0 || n > 4000 {
		t.Errorf("%d requests are kept", n)
	}
}
