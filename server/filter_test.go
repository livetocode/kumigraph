package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/livetocode/kumigraph/schema"
)

const (
	days = `enum Kind { A B }
type Note { code: String! @id day: String @search(by: [exact, regexp]) at: DateTime @search(by: [day]) rank: Int @search
  kind: Kind @search(by: [hash, regexp]) next: Note }`
	twoFunctions = "filter expects only one filter function, got: 2"
)

// asked gives the answer to a query with variables, as JSON.
func asked(t *testing.T, s *Server, header http.Header, q, vars string) string {
	t.Helper()
	req := &schema.Request{Query: q, Header: header}
	d := json.NewDecoder(strings.NewReader(vars))
	d.UseNumber()
	if err := d.Decode(&req.Variables); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, err := s.Do(context.Background(), req).WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(out.String())
}

// Two functions on one field: Dgraph refuses some of these filters, and applies one of the two at random in the others.
func TestTwoFunctions(t *testing.T) {
	s := open(t, days)
	must(t, s, `mutation { addNote(input: [
		{code: "a", day: "2026-11-01", at: "2026-11-01", rank: 1, kind: A, next: {code: "b", day: "2026-11-15", at: "2026-11-15", rank: 2, kind: B}},
		{code: "c", day: "2026-11-30", at: "2026-11-30", rank: 3}]) { numUids } }`)
	const all = `{ queryNote(order: {asc: code}) { code day rank } }`
	before := must(t, s, all)
	const byFilter = `query($f: NoteFilter) { queryNote(filter: $f, order: {asc: code}) { code } }`
	for _, c := range []struct{ name, q, vars string }{
		{"written in the query", `{ queryNote(filter: {at: {ge: "2026-11-10", lt: "2026-11-20"}}) { code } }`, `{}`},
		{"several indexes", `{ queryNote(filter: {day: {ge: "2026-11-10", lt: "2026-11-20"}}) { code } }`, `{}`},
		{"an enum", `{ queryNote(filter: {kind: {eq: A, in: [B]}}) { code } }`, `{}`},
		{"a variable", byFilter, `{"f": {"at": {"ge": "2026-11-10", "lt": "2026-11-20"}}}`},
		{"a variable, several indexes", byFilter, `{"f": {"day": {"ge": "2026-11-10", "lt": "2026-11-20"}}}`},
		{"a variable, an enum", byFilter, `{"f": {"kind": {"eq": "A", "in": ["B"]}}}`},
		{"deep in a variable", byFilter, `{"f": {"or": [{"rank": {"eq": 1}}, {"not": {"rank": {"ge": 1, "lt": 3}}}]}}`},
		{"a null", byFilter, `{"f": {"rank": {"ge": 1, "lt": null}}}`},
		{"eq null", byFilter, `{"f": {"rank": {"eq": null, "ge": 1}}}`},
		{"a variable for one field", `query($f: IntFilter) { queryNote(filter: {rank: $f}) { code } }`, `{"f": {"ge": 1, "lt": 3}}`},
		{"a variable for a relation", `query($f: NoteFilter) { queryNote { next(filter: $f) { code } } }`, `{"f": {"rank": {"ge": 1, "lt": 3}}}`},
		{"a default value", `query($f: IntFilter = {ge: 1, lt: 3}) { queryNote(filter: {rank: $f}) { code } }`, `{}`},
		{"an aggregate", `query($f: NoteFilter) { aggregateNote(filter: $f) { count } }`, `{"f": {"rank": {"ge": 1, "lt": 3}}}`},
		{"a delete", `mutation($f: NoteFilter!) { deleteNote(filter: $f) { numUids } }`, `{"f": {"rank": {"ge": 1, "lt": 3}}}`},
		{"a delete, several indexes", `mutation { deleteNote(filter: {day: {ge: "2026-11-10", lt: "2026-11-20"}}) { numUids } }`, `{}`},
		{"an update", `mutation($i: UpdateNoteInput!) { updateNote(input: $i) { numUids } }`, `{"i": {"filter": {"rank": {"ge": 1, "lt": 3}}, "set": {"rank": 9}}}`},
		{"after another mutation", `mutation($f: NoteFilter!) { addNote(input: [{code: "z"}]) { numUids } deleteNote(filter: $f) { numUids } }`, `{"f": {"rank": {"ge": 1, "lt": 3}}}`},
	} {
		if got := asked(t, s, nil, c.q, c.vars); !strings.Contains(got, twoFunctions) || strings.Contains(got, `"data"`) {
			t.Errorf("%s: %s", c.name, got)
		}
	}
	if got := must(t, s, all); got != before {
		t.Errorf("a refused mutation changed the data: %s", got)
	}
	// what replaces them, and what goes on
	for vars, want := range map[string]string{
		`{"f": {"day": {"ge": "2026-11-10"}, "and": [{"day": {"lt": "2026-11-20"}}]}}`: `[{"code":"b"}]`,
		`{"f": {"and": [{"rank": {"ge": 1}}, {"rank": {"lt": 3}}]}}`:                   `[{"code":"a"},{"code":"b"}]`,
		`{"f": {"rank": {"between": {"min": 2, "max": 3}}}}`:                           `[{"code":"b"},{"code":"c"}]`,
		`{"f": {"rank": {"ge": null}}}`:                                                `[{"code":"a"},{"code":"b"},{"code":"c"}]`,
		`{"f": {"rank": {}}}`:                                                          `[{"code":"a"},{"code":"b"},{"code":"c"}]`,
		`{"f": {"kind": {"eq": null}}}`:                                                `[{"code":"c"}]`,
		`{"f": null}`:                                                                  `[{"code":"a"},{"code":"b"},{"code":"c"}]`,
	} {
		if got := asked(t, s, nil, byFilter, vars); got != `{"data":{"queryNote":`+want+`}}` {
			t.Errorf("%s: %s", vars, got)
		}
	}
}

// A rule of @auth with such a filter is refused with the schema, or lets nobody in when the filter comes from the token.
func TestTwoFunctionsInRules(t *testing.T) {
	rule := func(r string) string {
		return strings.Replace(days, "type Note {", `type Note @auth(query: { rule: "`+r+`" }, delete: { rule: "`+r+`" }) {`, 1) + "\n" + authLine
	}
	for _, f := range []string{`{day: {ge: \"a\", lt: \"b\"}}`, `{kind: {eq: A, in: [B]}}`, `{rank: {ge: 1, lt: 3}}`} {
		if _, err := New(rule(`query { queryNote(filter: ` + f + `) { code } }`)); err == nil || !strings.Contains(err.Error(), twoFunctions) {
			t.Errorf("%s: %v", f, err)
		}
	}
	s := open(t, rule(`query($RANK: IntFilter) { queryNote(filter: {rank: $RANK}) { code } }`))
	must(t, s, `mutation { addNote(input: [{code: "a", rank: 1}, {code: "b", rank: 2}, {code: "c", rank: 3}]) { numUids } }`)
	as := func(rank map[string]any, q string) string {
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"ns": map[string]any{"RANK": rank}}).SignedString([]byte("secretkey-long-enough"))
		if err != nil {
			t.Fatal(err)
		}
		return asked(t, s, http.Header{"X-Auth": {token}}, q, `{}`)
	}
	const all = `{ queryNote(order: {asc: code}) { code } }`
	if got := as(map[string]any{"ge": 2}, all); got != `{"data":{"queryNote":[{"code":"b"},{"code":"c"}]}}` {
		t.Error(got)
	}
	for _, q := range []string{all, `mutation { deleteNote(filter: {}) { numUids } }`} {
		if got := as(map[string]any{"ge": 2, "lt": 3}, q); !strings.Contains(got, "the filter on Note.rank expects only one filter function, got: 2") || strings.Contains(got, `"code"`) {
			t.Errorf("%s: %s", q, got)
		}
	}
	if got := as(map[string]any{"ge": 0}, all); !strings.Contains(got, `[{"code":"a"},{"code":"b"},{"code":"c"}]`) {
		t.Errorf("a refused delete changed the data: %s", got)
	}
}

// The nodes without a field are the others than the ones that have it, for each way to store the field. PostgreSQL finds
// the ones without a link with a join: one look at each row reads the whole table.
func TestWithoutField(t *testing.T) {
	s := open(t, `interface Named { code: String! @id }
type Town implements Named { streets: [Street] @hasInverse(field: town) twins: [Town] }
type Street implements Named { town: Town near: Place owner: Named name: String @search(by: [exact]) tags: [String] }
union Place = Town | Street`)
	must(t, s, `mutation { addTown(input: [{code: "t1"}, {code: "t2", twins: [{code: "t1"}]}]) { numUids }
		addStreet(input: [{code: "s1", town: {code: "t1"}, near: {townRef: {code: "t2"}}, name: "x", tags: ["a"]},
			{code: "s2", near: {streetRef: {code: "s1"}}, name: ""}, {code: "s3", tags: []}]) { numUids } }`)
	for _, c := range []struct{ kind, filter, want string }{
		{"Street", `{not: {has: town}}`, `[{"code":"s2"},{"code":"s3"}]`},
		{"Town", `{not: {has: streets}}`, `[{"code":"t2"}]`},
		{"Town", `{not: {has: twins}}`, `[{"code":"t1"}]`},
		{"Street", `{not: {has: near}}`, `[{"code":"s3"}]`},
		{"Street", `{not: {has: owner}}`, `[{"code":"s1"},{"code":"s2"},{"code":"s3"}]`},
		{"Street", `{not: {has: name}}`, `[{"code":"s3"}]`},
		{"Street", `{not: {has: tags}}`, `[{"code":"s2"},{"code":"s3"}]`},
		{"Street", `{not: {not: {has: town}}}`, `[{"code":"s1"}]`},
		{"Street", `{name: {eq: "x"}, or: {not: {has: near}}}`, `[{"code":"s1"},{"code":"s3"}]`},
		{"Street", `{not: {has: [town, near]}}`, `[{"code":"s2"},{"code":"s3"}]`},
	} {
		if got := must(t, s, `{ query`+c.kind+`(filter: `+c.filter+`, order: {asc: code}) { code } }`); got != `{"data":{"query`+c.kind+`":`+c.want+`}}` {
			t.Errorf("%s %s: %s", c.kind, c.filter, got)
		}
	}
	for _, q := range []string{`queryStreet(filter: {not: {has: town}})`, `queryTown(filter: {not: {has: streets}})`, `queryStreet(filter: {not: {has: near}}, first: 5)`} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/graphql", strings.NewReader(`{ `+q+` { code } }`))
		r.Header.Set("Content-Type", "application/graphql")
		s.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), explainKey{}, "plan")))
		if !strings.Contains(w.Body.String(), " Anti Join") {
			t.Errorf("%s: no join in %s", q, w.Body)
		}
	}
}
