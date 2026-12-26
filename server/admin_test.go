package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

type call struct{ method, path, body, from, token string }

func (c call) do(t *testing.T, a *Admin) (int, string) {
	t.Helper()
	r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
	r.Header.Set("Content-Type", "application/graphql")
	if r.RemoteAddr = "127.0.0.1:1234"; c.from != "" {
		r.RemoteAddr = c.from + ":1234"
	}
	if c.token != "" {
		r.Header.Set("X-Dgraph-AuthToken", c.token)
	}
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	return w.Code, strings.TrimSpace(w.Body.String())
}

func admin(t *testing.T, input string) *Admin {
	t.Helper()
	a, err := NewAdmin(open(t, input))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// The way a new Dgraph is filled: it starts empty, and gets its schema from the clients.
func TestAdmin(t *testing.T) {
	a := admin(t, "")
	const done = `{"data":{"code":"Success","message":"Done"}}`
	for _, step := range []struct {
		call
		want string // contained in the answer
	}{
		{call{"POST", "/graphql", `{ __schema { __typename } }`, "", ""}, "Not resolving __schema. There's no GraphQL schema in Dgraph. Use the /admin API to add a GraphQL schema"},
		{call{"POST", "/admin", `{ getGQLSchema { schema } }`, "", ""}, `{"data":{"getGQLSchema":null}}`},
		{call{"GET", "/probe/graphql", "", "", ""}, `{"schemaUpdateCounter":0,"status":"up"}`},
		{call{"POST", "/admin/schema", `type A { name: String! @id n: Int @wrong }`, "", ""}, `resolving updateGQLSchema failed because`},
		{call{"POST", "/admin/schema", `type A { name: String! @id n: Int }`, "", ""}, done},
		{call{"POST", "/graphql", `mutation { addA(input: [{name: "a", n: 1}]) { a { name n } } }`, "", ""}, `{"data":{"addA":{"a":[{"name":"a","n":1}]}}}`},
		{call{"POST", "/admin", `mutation { updateGQLSchema(input: {set: {schema: "type A { name: String! @id n: Int m: Int }"}}) { gqlSchema { id schema } } }`, "", ""},
			`{"data":{"updateGQLSchema":{"gqlSchema":{"id":"0x2","schema":"type A { name: String! @id n: Int m: Int }"}}}}`},
		{call{"POST", "/admin", `mutation { x: updateGQLSchema(input: {set: {schema: "type A {"}}) { gqlSchema { id } } }`, "", ""}, `"path":["x"]`},
		{call{"POST", "/graphql", `{ queryA { name n m } }`, "", ""}, `{"data":{"queryA":[{"name":"a","n":1,"m":null}]}}`},
		{call{"POST", "/admin", `{ getGQLSchema { generatedSchema } }`, "", ""}, `addA(input: [AddAInput!]!`},
		{call{"POST", "/admin", `{ __type(name: "GQLSchema") { fields { name } } health { instance status group } }`, "", ""}, `"health":[{"instance":"alpha","status":"healthy","group":"1"}]`},
		{call{"POST", "/admin", `{ state { counter groups { id tablets { predicate } } } }`, "", ""}, `{"data":{"state":{"counter":2,"groups":[{"id":1,"tablets":[{"predicate":"0-A.m"},{"predicate":"0-A.n"},{"predicate":"0-A.name"}]}]}}}`},
		{call{"POST", "/admin", `mutation { backup(input: {destination: "/x"}) { taskId } }`, "", ""}, `Cannot query field`},
		{call{"POST", "/admin/schema/validate", `type A { x: B }`, "", ""}, `errors`},
		{call{"POST", "/admin/schema/validate", `type A { x: Int }`, "", ""}, `Schema is valid`},
		{call{"POST", "/alter", `{"drop_attr": "A.n"}`, "", ""}, done},
		{call{"POST", "/graphql", `{ queryA { name n } }`, "", ""}, `{"data":{"queryA":[{"name":"a","n":null}]}}`},
		{call{"POST", "/alter", `{"drop_attr": "A.zzz"}`, "", ""}, `there is no predicate A.zzz`},
		{call{"POST", "/alter", `{"drop_all": true}`, "", ""}, `Kumigraph only accepts`},
		{call{"POST", "/graphql", `{ queryA { name } }`, "", ""}, `{"data":{"queryA":[{"name":"a"}]}}`},
		{call{"POST", "/query", `{ q(func: has(A.n)) { uid } }`, "", ""}, `DQL is not supported`},
		{call{"GET", "/health", "", "", ""}, `"status":"healthy"`},
	} {
		if _, got := step.do(t, a); !strings.Contains(got, step.want) {
			t.Errorf("%s %s\n got %s\nwant %s", step.path, step.body, got, step.want)
		}
	}
	a.Store.Pool.Close()
	if code, _ := (call{method: "GET", path: "/health"}).do(t, a); code != http.StatusServiceUnavailable {
		t.Errorf("without PostgreSQL: %d", code)
	}
	if code, _ := (call{method: "GET", path: "/health?live"}).do(t, a); code != http.StatusOK {
		t.Errorf("live without PostgreSQL: %d", code)
	}
}

func TestAdminRefuses(t *testing.T) {
	const input = `type A { name: String! @id }`
	a := admin(t, input)
	var err error
	if a.Allowed, err = ParseAllowed("10.1.0.0/16, 192.168.1.5"); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseAllowed("10.1.0.0-10.2.0.0"); err == nil {
		t.Error("a range is accepted")
	}
	a.Token = "secret"
	for _, tc := range []struct{ from, token, want string }{
		{"", "", "Invalid X-Dgraph-AuthToken"},
		{"", "secre", "Invalid X-Dgraph-AuthToken"},
		{"10.2.0.1", "secret", "unauthorized ip address: 10.2.0.1"},
		{"192.168.1.6", "secret", "unauthorized ip address: 192.168.1.6"},
		{"10.1.2.3", "", "Invalid X-Dgraph-AuthToken"},
	} {
		for path, body := range map[string]string{"/admin/schema": `type B { name: String }`, "/alter": `{"drop_attr": "A.name"}`,
			"/admin": `mutation { updateGQLSchema(input: {set: {schema: "type B { name: String }"}}) { gqlSchema { id } } }`} {
			if _, got := (call{"POST", path, body, tc.from, tc.token}).do(t, a); !strings.Contains(got, tc.want) {
				t.Errorf("%s from %q with %q: %s", path, tc.from, tc.token, got)
			}
		}
	}
	if a.input != input || a.Store.Version != 1 {
		t.Error("a refused request changed the schema")
	}
	for _, from := range []string{"10.1.2.3", "192.168.1.5", ""} {
		if _, got := (call{"POST", "/admin", `{ getGQLSchema { id } }`, from, "secret"}).do(t, a); got != `{"data":{"getGQLSchema":{"id":"0x1"}}}` {
			t.Errorf("from %q: %s", from, got)
		}
	}
}

// What the statistics of a client read in /state: the size of each predicate, whose sum is the one of the database.
func TestState(t *testing.T) {
	a := admin(t, `type A { name: String! @id big: String small: Int @search next: [A] @hasInverse(field: previous) previous: [A] none: String }`)
	a.Wait()
	must(t, a.Server, `mutation { addA(input: [{name: "a", big: "`+strings.Repeat("0123456789abcdef", 20)+`", small: 1, previous: [{name: "b", small: 2}]}]) { numUids } }`)
	_, out := call{method: "GET", path: "/state", from: "10.0.0.1"}.do(t, a)
	var state struct {
		MaxUID string
		Groups map[string]struct {
			Tablets map[string]struct{ Predicate, OnDiskBytes string }
		}
	}
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		t.Fatal(err, out)
	}
	sizes, total := map[string]int{}, 0
	for name, tablet := range state.Groups["1"].Tablets {
		if name != tablet.Predicate {
			t.Errorf("%s is called %s", name, tablet.Predicate)
		}
		n, err := strconv.Atoi(tablet.OnDiskBytes)
		if err != nil {
			t.Error(err)
		}
		sizes[strings.TrimPrefix(name, "0-A.")] = n
		total += n
	}
	if len(sizes) != 6 || sizes["none"] != 0 || sizes["name"] <= 16000 || sizes["next"]+sizes["previous"] <= 16000 || sizes["big"] <= 10*(sizes["small"]-16384)/2 {
		t.Errorf("%v", sizes)
	}
	var real int
	if err := a.Store.Pool.QueryRow(t.Context(), `SELECT sum(pg_total_relation_size(oid)) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'`).Scan(&real); err != nil {
		t.Fatal(err)
	}
	if total > real || total < real/2 {
		t.Errorf("the predicates have %d bytes in all, and the tables %d", total, real)
	}
	if state.MaxUID != "2" {
		t.Errorf("maxUID %s", state.MaxUID)
	}
}
