package assess

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// dgraph answers like a real one, v25.5.1. It refuses everything that is not a read.
type dgraph struct {
	schema, health, state, dql string
	counts                     map[string]int // by type(<X>) or has(<X>)
	asked                      int
}

func (d *dgraph) start(t *testing.T) *Dgraph {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d.asked++
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Dgraph-AuthToken") != "token" {
			t.Errorf("%s without the token", r.URL)
		}
		switch r.Method + " " + r.URL.String() {
		case "GET /base/health":
			fmt.Fprint(w, d.health)
		case "GET /base/state":
			if d.state == "" {
				http.Error(w, "no state", http.StatusForbidden)
				return
			}
			fmt.Fprint(w, d.state)
		case "POST /base/admin":
			if string(b) != `{"query":"{ getGQLSchema { schema } }"}` {
				t.Errorf("%s", b)
			}
			if d.schema == "" {
				fmt.Fprint(w, `{"data":{"getGQLSchema":null}}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"getGQLSchema": map[string]any{"schema": d.schema}}})
		case "POST /base/query?ro=true&be=true":
			if string(b) == "schema {}" {
				fmt.Fprint(w, d.dql)
				return
			}
			data := map[string]any{}
			for _, m := range regexp.MustCompile(`(c\d+)\(func: ((?:type|has)\(<[^>]+>\))\) \{ count\(uid\) \}`).FindAllStringSubmatch(string(b), -1) {
				data[m[1]] = []any{map[string]any{"count": d.counts[m[2]]}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
		default:
			t.Errorf("%s %s: %s", r.Method, r.URL, b)
		}
	}))
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL + "/base/")
	return &Dgraph{URL: u, Token: "token"}
}

const healthy = `[{"version":"v25.5.1","ee_features":["backup_restore","cdc"]}]`

func (r *Report) find(title string) *Finding {
	for _, f := range r.Findings {
		if strings.HasPrefix(f.Title, title) {
			return f
		}
	}
	return &Finding{Level: -1}
}

func TestAssess(t *testing.T) {
	remote := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("the address of @custom was asked") }))
	defer remote.Close()
	d := &dgraph{health: healthy, state: `{"maxNsID":"0","groups":{"1":{"tablets":{"0-Author.name":{"onDiskBytes":"2097152"}}}}}`,
		dql: `{"data":{"schema":[{"predicate":"Author.name"},{"predicate":"Item.note"},{"predicate":"Author.old"},{"predicate":"Author.empty"},{"predicate":"dgraph.type"}],
			"types":[{"name":"Author"},{"name":"Item"},{"name":"Gone"},{"name":"dgraph.graphql"}]}}`,
		counts: map[string]int{"type(<Author>)": 1200, "type(<Book>)": 3, "type(<Item>)": 3, "type(<Gone>)": 7, "has(<Author.old>)": 9},
		schema: `
"""An author, with a "quote" """
type Author @key(fields: "handle") {
  handle: String! @id
  name: String! @search(by: [term])
  born: Int @search(by: [int])
  level: Int! @default(add: {value: "1"})
  books: [Book] @hasInverse(field: authors)
  twin: Author @hasInverse(field: twin)
  score: Float @custom(http: {url: "` + remote.URL + `", method: GET})
}
interface Item { sku: String! @id area: Polygon @search words: String @search(by: [term]) @dgraph(pred: "words@ja") }
type Book implements Item @auth(query: { rule: "{$ROLE: { eq: \"ADMIN\" } }" }) {
  authors: [Author] at: DateTime vec: [Float!] @embedding @search(by: ["hnsw(metric: euclidean)"]) }
type Pen implements Item { color: String }
type Weather @remote { city: String }
type Log { text: String }
type Query { weather(city: String!): Weather @custom(http: {url: "` + remote.URL + `", method: GET}) }
# Dgraph.Authorization {"VerificationKey":"secret","Header":"X-Auth","Namespace":"ns","Algo":"HS256"}
`}
	samples := `{"query":"{ queryAuthor(filter: {born: {ge: 1}}) { name books { sku } } }"}
{"query":"{ queryAuthor { name score } }"}
{"query":"{ weather(city: \"x\") { city } }"}
{"query":"mutation { addAuthor(input: [{handle: \"a\", name: \"b\"}]) { author { name } } }"}
{"query":"query($f: AuthorFilter) { queryAuthor(filter: $f) { name } }","variables":{"f":{"born":{"ge":1950,"lt":1960}}}}
{"query":"mutation($f: AuthorFilter!) { deleteAuthor(filter: $f) { msg } }","variables":{"f":{"born":{"ge":1950,"lt":1960}}}}
{"query":"{ querySimilarBookByEmbedding(by: vec, topK: 2, vector: [1]) { sku } }"}
{"query":"{ queryAuthor { nothing(x: \"private\") } }"}

{"path":"/mutate"}`
	r, err := Run(t.Context(), d.start(t), "", strings.NewReader(samples))
	if err != nil {
		t.Fatal(err)
	}
	for title, want := range map[string]Finding{
		"`@key` is not supported":                    {Level: Blocks, Where: []string{"Author"}},
		"`@default` is not supported":                {Level: Blocks, Where: []string{"Author.level"}},
		"`@custom` is not supported":                 {Level: Blocks, Where: []string{"Author.score", "Query.weather"}},
		"`@remote` is not supported":                 {Level: Blocks, Where: []string{"Weather"}},
		"Refused in the schema: a single field":      {Level: Blocks, Where: []string{"Author.twin"}},
		"Refused in the schema: a search by words":   {Level: Blocks, Where: []string{"Book.words"}},
		"The application uses DQL":                   {Level: Blocks, Where: []string{"/mutate, line 10"}},
		"Vector search":                              {Level: Change, Where: []string{"Book.vec"}},
		"Filters on polygons":                        {Level: Change, Where: []string{"Book.area", "Item.area", "Pen.area"}},
		"Requests that use a part":                   {Level: Change, Where: []string{"line 2", "line 3"}},
		"Refused requests: querySimilarBook":         {Level: Change, Where: []string{"line 7"}},
		"Refused requests: IntFilter filter expects": {Level: Change, Where: []string{"line 5", "line 6"}},
		"Not valid, for Dgraph either":               {Level: Know, Where: []string{"line 8"}},
		"Types without `@id`":                        {Level: Know, Where: []string{"Log"}},
		"Dates keep":                                 {Level: Know, Where: []string{"Book.at"}},
		"The rules of `@auth`":                       {Level: Know},
		"Data of types that the GraphQL schema":      {Level: Know, Where: []string{"Gone (7 nodes)"}},
		"Data of predicates that the GraphQL schema": {Level: Know, Where: []string{"Author.old (9 nodes)"}},
	} {
		got := r.find(title)
		slices.Sort(got.Where)
		if got.Level != want.Level || !slices.Equal(got.Where, want.Where) || got.Advice == "" {
			t.Errorf("%s: %+v in %v", title, got, r.titles())
		}
	}
	if len(r.Findings) != 18 {
		t.Errorf("%d findings", len(r.Findings))
	}
	if r.Schema.All-r.Schema.Good != 7 || *r.Requests != (Rate{2, 8}) || r.Invalid != 1 {
		t.Errorf("%+v %+v %d", r.Schema, r.Requests, r.Invalid)
	}
	if r.Data.Nodes != 1203 || r.Data.Bytes != 2<<20 || len(r.Data.Types) != 2 {
		t.Errorf("%+v", r.Data)
	}
	var b strings.Builder
	if err := r.Markdown(&b, "1.2.3", time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"**Not as it is.** 7 obstacles", "**Compatibility: 25.0 %**", "| Samples of requests | 2 | 8 | 25.0 % |",
		"Dgraph v25.5.1 at http://", "Kumigraph 1.2.3, 2026-01-02", "2 places: Author.score, Query.weather", "1,203 nodes of 2 types, 2 MB", "| Author | 1,200 |"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "private") {
		t.Error("the report has a value of a request")
	}
}

func TestAssessFits(t *testing.T) {
	d := &dgraph{health: healthy, dql: `{"errors":[{"message":"too busy"}]}`, schema: `type A { n: String! @id }`}
	r, err := Run(t.Context(), d.start(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Findings) != 0 || r.Overall() != 100 || !strings.Contains(r.verdict(), "The schema fits") {
		t.Errorf("%+v %s", r.Findings, r.verdict())
	}
	// what could not be read is said, and not taken for a good answer
	if all := strings.Join(r.Skipped, "\n"); !strings.Contains(all, "no state") || !strings.Contains(all, "too busy") || !strings.Contains(all, "**The requests**") {
		t.Error(all)
	}
	r, err = Run(t.Context(), d.start(t), "", strings.NewReader(`{"query":"{ queryA { n } }"}`))
	if err != nil || r.verdict() != "**Yes.** Kumigraph accepts the schema and all the requests that were given." {
		t.Error(r, err)
	}
}

func TestAssessEngine(t *testing.T) {
	d := &dgraph{health: `[{"version":"v25.5.1","ee_features":["acl","multi_tenancy","audit"]}]`, state: `{"maxNsID":"2","groups":{"1":{},"2":{}}}`}
	r, err := Run(t.Context(), d.start(t), "", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"The ACL", "There are several tenants", "This Dgraph has no GraphQL schema"} {
		if f := r.find(title); f.Level != Blocks {
			t.Errorf("%s: %+v", title, r.Findings)
		}
	}
	if r.find("The audit log").Level != Know || r.find("The data is on several").Level != Know {
		t.Errorf("%+v", r.Findings)
	}
}

// A schema that cannot be corrected by taking one part out is a finding too, and not the end of the program.
func TestAssessBrokenSchema(t *testing.T) {
	for name, input := range map[string]string{"syntax": `type A {`, "no field": `type A { n: String! @id b: Missing }`} {
		d := &dgraph{health: healthy}
		r, err := Run(t.Context(), d.start(t), input, strings.NewReader(`{"query":"{ queryA { n } }"}`))
		if err != nil || len(r.level(Blocks)) != 1 || r.Requests != nil || !strings.Contains(strings.Join(r.Skipped, ""), "need a schema that loads") {
			t.Errorf("%s: %+v %v", name, r, err)
		}
	}
}

// What goes with a part that is taken out must not hide the rest of the schema.
func TestAssessTakesOut(t *testing.T) {
	for name, c := range map[string]struct {
		input  string
		blocks []string
		loads  bool
	}{
		"a union without types left": {`type W @remote { c: String }
union U = W
type A { n: String! @id u: U us: [U] twin: A @hasInverse(field: twin) }`, []string{"`@remote` is not", "Refused in the schema: a single field"}, true},
		"a union with a type left": {`type W @remote { c: String }
type B { n: String! @id }
union U = W | B
type A { n: String! @id u: U }`, []string{"`@remote` is not"}, true},
		"a type of another subgraph": {`extend type P @key(fields: "id") { id: ID! @external n: String! @id twin: P @hasInverse(field: twin) }
type A { n: String! @id p: P }`, []string{"`@key` is not", "`@extends` is not", "`@external` is not", "Refused in the schema: a single field"}, true},
		"@hasInverse without its field": {`type W { n: String! @id c: String @lambda }
type A { n: String! @id w: W @hasInverse }`, []string{"`@lambda` is not", "The schema does not load"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := Run(t.Context(), (&dgraph{health: healthy}).start(t), c.input, strings.NewReader(`{"query":"{ queryA { n } }"}`))
			if err != nil {
				t.Fatal(err)
			}
			for _, title := range c.blocks {
				if r.find(title).Level != Blocks {
					t.Errorf("no %q", title)
				}
			}
			if len(r.level(Blocks)) != len(c.blocks) || (r.Requests != nil) != c.loads {
				for _, f := range r.Findings {
					t.Errorf("%+v", *f)
				}
			}
		})
	}
}

func TestAssessRefuses(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	u, _ := url.Parse(gone.URL)
	if _, err := Run(t.Context(), &Dgraph{URL: u}, "", nil); err == nil || !strings.Contains(err.Error(), "/health answers 404") {
		t.Error(err)
	}
	d := &dgraph{health: healthy, schema: `type A { n: String! @id }`}
	if _, err := Run(t.Context(), d.start(t), "", strings.NewReader("{\"query\":\"{ queryA { n } }\"}\nhello")); err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Error(err)
	}
}

func TestPercent(t *testing.T) {
	for r, want := range map[Rate]float64{{0, 0}: 100, {9999, 10000}: 99.9, {1, 3}: 33.3, {5, 5}: 100} {
		if got := r.Percent(); got != want {
			t.Errorf("%+v: %v", r, got)
		}
	}
	if thousands(1234567) != "1,234,567" || thousands(123) != "123" {
		t.Error(thousands(1234567))
	}
}

func (r *Report) titles() (out []string) {
	for _, f := range r.Findings {
		out = append(out, f.Title)
	}
	return out
}
