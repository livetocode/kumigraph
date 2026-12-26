package postgres

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

func TestEncodeNulls(t *testing.T) {
	s, ast, defs, err := schema.Load(`
type A { id: ID! name: String! nick: String tags: [String] b: B bs: [B] must: [B!] }
type B { id: ID! title: String! at: DateTime }`)
	if err != nil {
		t.Fatal(err)
	}
	m, err := model.Build(ast, defs, schema.Predicates(ast))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ query, in, out, path string }{
		{`{ queryA { nick tags bs { title } } }`, `[[null, null, null]]`, `[{"nick":null,"tags":[],"bs":[]}]`, ""},
		{`{ queryA { nick } }`, ``, `[]`, ""},
		{`{ queryA { a: nick } }`, `[["] \" }, {"], ["\\"]]`, `[{"a":"] \" }, {"},{"a":"\\"}]`, ""},
		{`{ queryA { b { at } } }`, `[[["2020-05-01T00:00:00+00:00"]]]`, `[{"b":{"at":"2020-05-01T00:00:00Z"}}]`, ""},
		// a missing non-null value removes the closest object that may be null
		{`{ queryA { b { title at } nick } }`, `[[[null, null], "n"]]`, `[{"b":null,"nick":"n"}]`, "[queryA 0 b title]"},
		{`{ queryA { bs { title } } }`, `[[[["x"], [null]]]]`, `[{"bs":[{"title":"x"},null]}]`, "[queryA 0 bs 1 title]"},
		{`{ queryA { must { title } nick } }`, `[[[[null]], "n"]]`, `[{"must":null,"nick":"n"}]`, "[queryA 0 must 0 title]"},
		{`{ queryA { name } }`, `[[null], ["x"]]`, `[null,{"name":"x"}]`, "[queryA 0 name]"},
	} {
		op, err := s.Operation(&schema.Request{Query: tc.query})
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		q := op.Queries()[0]
		n, err := plan.Build(plan.NewAccess(m, nil, nil), q)
		if err != nil {
			t.Fatal(err)
		}
		out, errs, err := encodeRows(q, n, split(tc.in), func(int) error { return nil })
		if err != nil || string(out) != tc.out {
			t.Errorf("%s\n got %s %v\nwant %s", tc.query, out, err, tc.out)
		}
		path := ""
		for _, e := range errs {
			path += fmt.Sprint(e.Path)
		}
		if path != tc.path {
			t.Errorf("%s: errors %s, want %s", tc.query, path, tc.path)
		}
	}
}

// split gives the elements of a JSON array one at a time, like the rows of PostgreSQL.
func split(in string) func() ([]byte, error) {
	var l []json.RawMessage
	if in != "" {
		if err := json.Unmarshal([]byte(in), &l); err != nil {
			panic(err)
		}
	}
	return func() ([]byte, error) {
		if len(l) == 0 {
			return nil, nil
		}
		one := l[0]
		l = l[1:]
		return one, nil
	}
}
