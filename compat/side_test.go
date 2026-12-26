package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/schema"
	"github.com/livetocode/kumigraph/server"
)

const sideSchema = `
interface Animal { id: ID! name: String! @search(by: [exact, term]) }
type Dog implements Animal { breed: String @search }
type Cat implements Animal { lives: Int @search }
type Rock { id: ID! weight: Int }
union Thing = Dog | Cat | Rock
type Home { id: ID! code: String! @id address: String @search(by: [fulltext]) things: [Thing] favourite: Thing }
type Place { id: ID! code: String! @id at: Point @search
  title: String @dgraph(pred: "Place.title@.") titleFr: String @dgraph(pred: "Place.title@fr") titleEn: String @search(by: [exact]) @dgraph(pred: "Place.title@en") }
type Note { id: ID! code: String! @id rank: Int @search kind: Kind @search tags: [String] @search(by: [exact])
  text: String @search(by: [term, fulltext]) words: String @search(by: [ngram]) at: DateTime @search(by: [day]) big: Int64 @search ok: Boolean @search ratio: Float @search
  next: Note @hasInverse(field: previous) previous: Note }
enum Kind { A B C }
type Person { id: ID! login: String! @id friends: [Person] @hasInverse(field: friends) teams: [Team] @hasInverse(field: people) leads: Team @hasInverse(field: leader)
  mentor: Person @hasInverse(field: students) students: [Person] notes: [Note] level: Int @search area: Polygon areas: MultiPolygon vector: [Float!] @embedding }
type Team { id: ID! code: String! @id people: [Person] leader: Person }
`

const people = `{ queryPerson(order: {asc: login}) { login level friends { login } teams { code } leads { code } mentor { login } students { login } notes { code } } queryTeam(order: {asc: code}) { code people { login } leader { login } } }`

// sideSteps are the requests, in order. LONG is a text of 6000 characters without a space.
var sideSteps = []struct{ name, q string }{
	{"add homes", `mutation { addHome(input: [
		{code: "h1", address: "12 long running street", things: [{dogRef: {name: "Rex", breed: "Labrador"}}, {catRef: {name: "Tom", lives: 9}}, {rockRef: {weight: 5}}], favourite: {catRef: {name: "Kit", lives: 7}}},
		{code: "h2", things: [{rockRef: {weight: 1}}]}, {code: "h3"}]) { numUids home { code things { __typename ... on Dog { name breed } ... on Cat { name lives } ... on Rock { weight } } } } }`},
	{"union", `{ queryHome(order: {asc: code}) { code favourite { ... on Animal { name } ... on Cat { lives } } things { __typename ... on Animal { name } ... on Rock { weight } } } }`},
	{"union by type", `{ queryHome(order: {asc: code}) { code things(filter: {memberTypes: [Dog, Rock]}) { __typename ... on Dog { name } ... on Rock { weight } } } }`},
	{"union by field", `{ queryHome(order: {asc: code}) { code things(filter: {memberTypes: [Dog, Cat], dogFilter: {name: {eq: "Rex"}}, catFilter: {lives: {gt: 20}}}) { __typename ... on Dog { name } } } }`},
	{"default search", `{ a: queryDog(filter: {breed: {anyofterms: "labrador x"}}) { name } b: queryDog(filter: {breed: {allofterms: "labrador x"}}) { name } }`},
	{"has union", `{ queryHome(filter: {has: things}, order: {asc: code}) { code } none: queryHome(filter: {not: {has: favourite}}, order: {asc: code}) { code } }`},
	{"add places", `mutation { addPlace(input: [
		{code: "mtl", at: {latitude: 45.5, longitude: -73.6}, titleFr: "Montréal", titleEn: "Montreal"},
		{code: "qc", at: {latitude: 46.8, longitude: -71.2}, titleFr: "Québec"},
		{code: "tor", at: {latitude: 43.7, longitude: -79.4}, titleEn: "Toronto"}, {code: "none"}]) { numUids place { code title titleFr titleEn at { latitude longitude } } } }`},
	{"near", `{ queryPlace(filter: {at: {near: {distance: 300000, coordinate: {latitude: 45.5, longitude: -73.6}}}}, order: {asc: code}) { code } }`},
	{"within", `{ queryPlace(filter: {at: {within: {polygon: {coordinates: [{points: [{latitude: 43, longitude: -80}, {latitude: 46, longitude: -80}, {latitude: 46, longitude: -73}, {latitude: 43, longitude: -73}, {latitude: 43, longitude: -80}]}]}}}}, order: {asc: code}) { code } }`},
	{"language", `{ queryPlace(filter: {titleEn: {eq: "Montreal"}}) { code titleFr titleEn } sorted: queryPlace(order: {desc: titleEn}, first: 2) { code } }`},
	{"add notes", `mutation { addNote(input: [
		{code: "n1", rank: 1, kind: A, tags: ["x", "y"], text: "The quick brown fox jumps", words: "the quick brown fox jumps over the lazy dog", at: "2026-01-02T03:04:05Z", big: 9007199254740993, ok: true, ratio: 0.1, next: {code: "n2"}},
		{code: "n3", rank: 3, kind: B, tags: ["y"], text: "LONG", words: "LONG", at: "2025-12-31T23:59:59.123456Z", big: -5, ok: false, ratio: -2.5e10},
		{code: "n4", rank: null, tags: [], text: "", words: ""}, {code: "n5", rank: 3, kind: B, text: "Brown foxes, ran!"}]) { numUids } }`},
	{"notes", `{ queryNote(order: {asc: code}) { code rank kind tags text at big ok ratio next { code } previous { code } } }`},
	{"long word term", `{ queryNote(filter: {text: {allofterms: "LONG"}}) { code } }`},
	{"long word fulltext", `{ queryNote(filter: {text: {alloftext: "LONG"}}) { code } other: queryNote(filter: {text: {anyoftext: "zzz fox"}}, order: {asc: code}) { code } }`},
	{"ngram", `{ queryNote(filter: {words: {ngram: "quick brown fox"}}) { code } two: queryNote(filter: {words: {ngram: "lazy dogs"}}) { code } none: queryNote(filter: {words: {ngram: "brown quick"}}) { code } }`},
	{"error, other words: negative first", `{ queryNote(first: -2, order: {asc: code}) { code } }`},
	{"negative first by uid", `{ queryNote(first: -2) { __typename } }`},
	{"last ones", `{ queryNote(first: -2, offset: 1) { __typename } far: queryNote(first: -20) { code } }`},
	{"zero first", `{ queryNote(first: 0) { code } }`},
	{"negative offset", `{ queryNote(offset: -1, first: 2, order: {asc: code}) { code } }`},
	{"first past the end", `{ queryNote(first: 100, offset: 3, order: {asc: code}) { code } far: queryNote(offset: 100) { code } }`},
	{"two orders", `{ queryNote(filter: {has: rank}, order: {desc: rank, then: {asc: code}}) { code rank } }`},
	{"in and empty in", `{ a: queryNote(filter: {rank: {in: [1, 3]}}, order: {asc: code}) { code } b: queryNote(filter: {kind: {in: [A]}}) { code } }`},
	{"lenient: empty in", `{ queryNote(filter: {code: {in: []}}) { code } }`},
	{"empty filters", `{ a: queryNote(filter: {}, order: {asc: code}) { code } b: queryNote(filter: {and: []}, order: {asc: code}) { code } }`},
	{"lenient: not nothing", `{ queryNote(filter: {not: {}}) { code } }`},
	{"lenient: or nothing", `{ queryNote(filter: {or: [{rank: {eq: 1}}, {}]}) { code } }`},
	{"null filters", `{ a: queryNote(filter: null, order: {asc: code}) { code } b: queryNote(filter: {rank: null}, order: {asc: code}) { code } c: queryNote(filter: {rank: {eq: null}}, order: {asc: code}) { code } d: queryNote(filter: {not: {rank: {eq: null}}}, order: {asc: code}) { code } }`},
	{"and or side by side", `{ a: queryNote(filter: {rank: {eq: 3}, or: {rank: {eq: 1}}}, order: {asc: code}) { code } b: queryNote(filter: {rank: {eq: 3}, kind: {eq: B}, not: {code: {eq: "n3"}}}) { code } }`},
	{"between", `{ a: queryNote(filter: {rank: {between: {min: 1, max: 2}}}) { code } b: queryNote(filter: {at: {between: {min: "2025-01-01", max: "2025-12-31T23:59:59.999Z"}}}) { code } c: queryNote(filter: {big: {ge: 9007199254740993}}) { code } }`},
	{"list value", `{ a: queryNote(filter: {tags: {eq: "y"}}, order: {asc: code}) { code } b: queryNote(filter: {tags: {in: ["x", "z"]}}) { code } c: queryNote(filter: {has: tags}, order: {asc: code}) { code } }`},
	{"boolean", `{ a: queryNote(filter: {ok: true}) { code } b: queryNote(filter: {ok: false}) { code } c: queryNote(filter: {not: {ok: true}}, order: {asc: code}) { code } }`},
	{"aggregate", `{ aggregateNote { count rankMin rankMax rankSum rankAvg codeMin codeMax atMin atMax ratioSum bigMax } none: aggregateNote(filter: {code: {eq: "zz"}}) { count rankSum codeMin } }`},
	{"cascade", `{ a: queryNote(order: {asc: code}) @cascade { code next { code } } b: queryNote(order: {asc: code}, first: 1) @cascade(fields: ["previous"]) { code previous { code } } }`},
	{"aliases and typename", `{ q: queryNote(filter: {code: {eq: "n1"}}) { __typename c: code c2: code n: next { __typename c: code } } }`},
	{"include and skip", `query($no: Boolean! = false) { queryNote(filter: {code: {eq: "n1"}}) { code rank @include(if: $no) kind @skip(if: $no) next @skip(if: true) { code } } }`},
	{"get both", `{ getNote(code: "n1") { code } missing: getNote(code: "zz") { code } }`},
	{"update inverse", `mutation { updateNote(input: {filter: {code: {eq: "n4"}}, set: {next: {code: "n2"}}}) { numUids note { code next { code previous { code } } } } }`},
	{"after the inverse", `{ queryNote(order: {asc: code}) { code next { code } previous { code } } }`},
	{"set empty values", `mutation { updateNote(input: {filter: {code: {eq: "n1"}}, set: {text: "", tags: ["z"], rank: 0, ok: false}}) { note { code text tags rank ok } } }`},
	{"tags are added", `{ queryNote(filter: {code: {eq: "n1"}}) { tags } }`},
	{"remove values", `mutation { updateNote(input: {filter: {code: {eq: "n1"}}, remove: {tags: ["x", "none"], rank: 5, kind: null}}) { note { code tags rank kind } } }`},
	{"remove by value", `mutation { updateNote(input: {filter: {code: {eq: "n1"}}, remove: {rank: 0}}) { note { code rank } } }`},
	{"set and remove", `mutation { updateNote(input: {filter: {code: {eq: "n1"}}, set: {rank: 8}, remove: {text: null}}) { note { code rank text } } }`},
	{"update home things", `mutation { updateHome(input: {filter: {code: {eq: "h3"}}, set: {things: [{dogRef: {name: "Bo"}}], favourite: {rockRef: {weight: 3}}}}) { home { code things { ... on Dog { name } } favourite { ... on Rock { weight } } } } }`},
	{"replace favourite", `mutation { updateHome(input: {filter: {code: {eq: "h3"}}, set: {favourite: {dogRef: {name: "Zed"}}}}) { home { code favourite { __typename ... on Dog { name } } } } }`},
	{"delete through interface", `mutation { deleteAnimal(filter: {name: {eq: "Rex"}}) { numUids msg } }`},
	{"after the delete", `{ queryAnimal(order: {asc: name}) { __typename name } queryHome(filter: {code: {eq: "h2"}}) { things { ... on Rock { weight } } } }`},
	{"error: remove from nobody", `mutation { updateTeam(input: {filter: {code: {eq: "blue"}}, remove: {people: [{login: "ann"}]}}) { numUids } }`},
	{"add bob", `mutation { addPerson(input: [{login: "bob", level: 2}]) { numUids } }`},
	{"add people", `mutation { addPerson(input: [
		{login: "ann", level: 1, friends: [{login: "bob"}, {login: "cat", level: 3}], teams: [{code: "red"}, {code: "blue"}], leads: {code: "red"}, notes: [{code: "n3"}, {code: "n4"}], students: [{login: "dan", level: 4}]},
		{login: "eve", vector: [0.5, -1, 2.25], area: {coordinates: [{points: [{latitude: 1, longitude: 2}, {latitude: 3, longitude: 4}, {latitude: 5, longitude: 1}, {latitude: 1, longitude: 2}]}]},
			areas: {polygons: [{coordinates: [{points: [{latitude: 1, longitude: 2}, {latitude: 3, longitude: 4}, {latitude: 5, longitude: 1}, {latitude: 1, longitude: 2}]}]}]}}]) { numUids } }`},
	{"error: same person twice", `mutation { updatePerson(input: {filter: {login: {eq: "ann"}}, set: {friends: [{login: "bob"}], students: [{login: "bob"}]}}) { numUids } }`},
	{"set the mentor", `mutation { updatePerson(input: {filter: {login: {eq: "bob"}}, set: {mentor: {login: "ann"}}}) { numUids } }`},
	{"people", people},
	{"shapes", `{ getPerson(login: "eve") { vector area { coordinates { points { latitude longitude } } } areas { polygons { coordinates { points { latitude longitude } } } } } }`},
	{"another leader", `mutation { updateTeam(input: {filter: {code: {eq: "red"}}, set: {leader: {login: "bob"}}}) { numUids } }`},
	{"leaders", `{ queryTeam(order: {asc: code}) { code leader { login leads { code } } } ann: getPerson(login: "ann") { leads { code } } }`},
	{"another mentor", `mutation { updatePerson(input: {filter: {login: {eq: "dan"}}, set: {mentor: {login: "eve"}}}) { person { login mentor { login students { login } } } } }`},
	{"after the mentor", people},
	{"remove one friend", `mutation { updatePerson(input: {filter: {login: {eq: "cat"}}, remove: {friends: [{login: "ann"}]}}) { person { login friends { login } } } }`},
	{"remove one team", `mutation { updateTeam(input: {filter: {code: {eq: "blue"}}, remove: {people: [{login: "ann"}]}}) { team { code people { login } } } }`},
	{"remove another link", `mutation { updatePerson(input: {filter: {login: {eq: "ann"}}, remove: {notes: [{code: "n5"}], mentor: {login: "bob"}}}) { person { login notes { code } mentor { login } } } }`},
	{"remove a note", `mutation { updatePerson(input: {filter: {login: {eq: "ann"}}, remove: {notes: [{code: "n4"}]}}) { person { login notes { code } } } }`},
	{"set and remove links", `mutation { updatePerson(input: {filter: {login: {eq: "ann"}}, set: {friends: [{login: "eve"}]}, remove: {friends: [{login: "bob"}]}}) { person { login friends { login friends { login } } } } }`},
	{"several at once", `mutation { updatePerson(input: {filter: {level: {ge: 2}}, set: {level: 9, teams: [{code: "green"}]}}) { numUids } }`},
	{"after several", people},
	{"upsert", `mutation { addPerson(input: [{login: "ann", level: 7, friends: [{login: "dan"}]}, {login: "fay", level: 7}], upsert: true) { numUids person { login level friends { login } } } }`},
	{"upsert twice", `mutation { addPerson(input: [{login: "ann", level: 7, friends: [{login: "dan"}]}, {login: "fay", level: 7}], upsert: true) { person { login level friends { login } } } }`},
	{"rename", `mutation { updatePerson(input: {filter: {login: {eq: "fay"}}, set: {login: "gus"}}) { person { login level } } }`},
	{"after the upserts", people},
	{"last people", `{ queryPerson(first: -2) { __typename } }`},
	{"beyond the end", `{ queryPerson(first: 3, offset: 50) { login } none: queryPerson(filter: {login: {in: ["zoe"]}}) { login } }`},
	{"delete nothing: null", `mutation { deletePerson(filter: {login: {eq: null}}) { numUids msg } }`},
	{"delete nothing: no match", `mutation { deletePerson(filter: {login: {eq: "zoe"}}) { numUids msg } }`},
	{"update nothing", `mutation { updatePerson(input: {filter: {login: {eq: "zoe"}}, set: {level: 1}}) { numUids } }`},
	{"still there", people},
	{"delete with a list", `mutation { deletePerson(filter: {login: {in: ["gus", "zoe"]}}) { numUids msg person { login } } }`},
	{"error: rename to another", `mutation { updatePerson(input: {filter: {login: {eq: "ann"}}, set: {login: "bob"}}) { numUids } }`},
	{"error: rename several", `mutation { updatePerson(input: {filter: {has: level}, set: {login: "all"}}) { numUids } }`},
	{"error: empty id", `mutation { addPerson(input: [{login: ""}]) { numUids } }`},
	{"error: half of a mutation", `mutation { addPerson(input: [{login: "hal"}, {login: "ann"}]) { numUids } }`},
	{"half was not kept or was", `{ getPerson(login: "hal") { login } }`},
	{"delete everything: in null", `mutation { deletePerson(filter: {login: {in: null}}) { numUids } }`},
	{"what is left", `{ queryPerson { login } }`},
	{"delete everything: no filter", `mutation { deletePerson(filter: {}) { numUids } }`},
	{"nothing is left", `{ queryPerson { login } queryTeam(order: {asc: code}) { code } }`},
	{"error: duplicate", `mutation { addNote(input: [{code: "n1"}]) { numUids } }`},
	{"error: same twice", `mutation { addNote(input: [{code: "m1", rank: 1}, {code: "m1", rank: 2}]) { numUids } }`},
	{"error: enum", `{ queryNote(filter: {kind: {eq: Z}}) { code } }`},
	{"error: unknown field", `{ queryNote { nothing } }`},
	{"error: int out of range", `mutation { addNote(input: [{code: "m2", rank: 3000000000}]) { numUids } }`},
	{"error, other words: date", `mutation { addNote(input: [{code: "m3", at: "yesterday"}]) { numUids } }`},
}

const sideAnswers = "testdata/side.json"

// TestSideBySide sends requests to Kumigraph and compares the answers with the ones of a real Dgraph, that are kept in
// testdata/side.json. It covers what the suite of Dgraph does not. With SIDE_DGRAPH_URL it asks a Dgraph, whose data it
// erases, and writes the file again. The order of the lists without an order is ignored.
func TestSideBySide(t *testing.T) {
	dgraph := os.Getenv("SIDE_DGRAPH_URL")
	answers := map[string]json.RawMessage{}
	if dgraph == "" {
		b, err := os.ReadFile(sideAnswers)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &answers); err != nil {
			t.Fatal(err)
		}
	} else {
		t.Cleanup(func() {
			b, _ := json.MarshalIndent(answers, "", " ")
			if err := os.WriteFile(sideAnswers, append(b, '\n'), 0o644); err != nil {
				t.Error(err)
			}
		})
	}
	ctx := context.Background()
	s, err := server.New(sideSchema)
	if err != nil {
		t.Fatal(err)
	}
	s.Store.Pool = testdb.Open(t)
	if err := s.Store.Create(ctx); err != nil {
		t.Fatal(err)
	}
	post := func(path, typ, body string) []byte {
		r, err := http.Post(dgraph+path, typ, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return b
	}
	if dgraph != "" {
		post("/alter", "application/json", `{"drop_all": true}`)
		if b := post("/admin/schema", "text/plain", sideSchema); bytes.Contains(b, []byte("errors")) {
			t.Fatalf("dgraph: %s", b)
		}
		for i := 0; bytes.Contains(post("/graphql", "application/json", `{"query":"{ queryNote { code } queryHome { code } }"}`), []byte("errors")); i++ {
			if i == 100 {
				t.Fatal("Dgraph does not serve the schema")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	long := strings.Repeat("abcdefghijklmnopqrst", 300)
	names := map[string]bool{}
	for _, step := range sideSteps {
		if names[step.name] {
			t.Fatalf("two steps are called %s", step.name)
		}
		names[step.name] = true
		t.Run(step.name, func(t *testing.T) {
			q := strings.ReplaceAll(step.q, "LONG", long)
			var buf bytes.Buffer
			_, _ = s.Do(ctx, &schema.Request{Query: q}).WriteTo(&buf)
			if dgraph != "" {
				body, _ := json.Marshal(map[string]string{"query": q})
				var answer map[string]json.RawMessage
				if err := json.Unmarshal(post("/graphql", "application/json", string(body)), &answer); err != nil {
					t.Fatal(err)
				}
				delete(answer, "extensions")
				answers[step.name], _ = json.Marshal(answer)
			}
			theirs := []byte(answers[step.name])
			theirs = exponent.ReplaceAllFunc(theirs, func(n []byte) []byte { // -2.5e+10 is the same number as -25000000000
				f, _ := strconv.ParseFloat(string(n), 64)
				return strconv.AppendFloat(nil, f, 'f', -1, 64)
			})
			decode := func(raw []byte) (v map[string]any) {
				d := json.NewDecoder(bytes.NewReader(raw))
				d.UseNumber()
				if err := d.Decode(&v); err != nil {
					t.Fatalf("%v: %.300s", err, raw)
				}
				delete(v, "extensions")
				return v
			}
			a, b := decode(buf.Bytes()), decode(theirs)
			lenient := strings.HasPrefix(step.name, "lenient") // Kumigraph answers where Dgraph gives an error
			if (b["errors"] != nil) != (lenient || strings.HasPrefix(step.name, "error")) {
				t.Errorf("dgraph: errors %.500v", b["errors"])
			}
			if lenient || strings.Contains(step.name, "other words") {
				if (a["errors"] == nil) != lenient {
					t.Errorf("kumigraph: %.500v", a)
				}
				return
			}
			sortLists(a, strings.Contains(q, "order:"))
			sortLists(b, strings.Contains(q, "order:"))
			if !reflect.DeepEqual(a, b) {
				x, _ := json.Marshal(a)
				y, _ := json.Marshal(b)
				t.Errorf("different\nkumigraph: %.900s\ndgraph:    %.900s", x, y)
			}
		})
	}
}

var exponent = regexp.MustCompile(`-?\d+(\.\d+)?[eE][+-]\d+`)

// sortLists sorts all the lists, but the ones of the root fields when the request gives an order.
func sortLists(v any, ordered bool) {
	answer, _ := v.(map[string]any)
	data, _ := answer["data"].(map[string]any)
	for _, field := range data {
		if l, ok := field.([]any); ok && ordered {
			for _, e := range l {
				sortAll(e)
			}
		} else {
			sortAll(field)
		}
	}
}

func sortAll(v any) {
	switch v := v.(type) {
	case map[string]any:
		for _, e := range v {
			sortAll(e)
		}
	case []any:
		for _, e := range v {
			sortAll(e)
		}
		sortByText(v)
	}
}
