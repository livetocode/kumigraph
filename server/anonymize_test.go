package server

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/anonymize"
)

const staff = `
interface Entry { id: ID! note: String }
type Person @secret(field: "pin") { mail: String! @id name: String! age: Int nick: [String] boss: Person @hasInverse(field: team) team: [Person]
  asks: [Ask] @hasInverse(field: by) things: [Entry] kind: Kind home: Point }
type Ask implements Entry { by: Person text: String! }
type Page implements Entry { key: String! @id author: String log: String size: Int hits: Int! }
enum Kind { admin guest }
# Dgraph.Authorization {"Header":"X-Auth","Namespace":"ns","Algo":"HS256","VerificationKey":"the-key"}
# a remark that stays
# Dgraph.Secret token "the-token"
`

const staffRules = `
keep: {Page: [key]}
mask: {Page: [log]}
replace:
  Person: [mail, name, nick]
  "*": [author]
drop:
  Ask: ["*"]
  "*": [note]
  Person: [home, age]
`

func answer(t *testing.T, s *Server, q string, out any) {
	t.Helper()
	var r struct {
		Data   json.RawMessage
		Errors []any
	}
	if err := json.Unmarshal([]byte(ask(s, q)), &r); err != nil || len(r.Errors) > 0 {
		t.Fatal(r.Errors, err)
	}
	if err := json.Unmarshal(r.Data, out); err != nil {
		t.Fatal(err)
	}
}

func rules(t *testing.T, text string) *anonymize.Rules {
	t.Helper()
	r, err := anonymize.Read([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Nothing that the rules leave out is in any of the files, and a new database takes the rest, with its relations.
func TestAnonymizedExport(t *testing.T) {
	s := open(t, staff)
	must(t, s, `mutation { addPerson(input: [
		{mail: "ann@x.org", pin: "secret", name: "Ann Lee", age: 44, nick: ["Annie", "Ann Lee"], kind: admin, home: {longitude: 1, latitude: 2}, asks: [{text: "Why Bob?", note: "n1"}],
		 team: [{mail: "bob@x.org", pin: "secret", name: "Bob", nick: []}]}]) { numUids }
		addPage(input: [{key: "p1", author: "Ann Lee", hits: 3, note: "n2", log: "ann@x.org pushed to git@x.org:repo, seen by zoe@x.org"}, {key: "about eve@x.org", author: "", hits: 0}]) { numUids } }`)
	var ids struct{ QueryEntry []struct{ ID string } }
	answer(t, s, `{ queryEntry { id } }`, &ids)
	if len(ids.QueryEntry) != 3 {
		t.Fatalf("%+v", ids)
	}
	for _, e := range ids.QueryEntry { // the pages stay in this list, and the dropped Ask does not
		must(t, s, `mutation { updatePerson(input: {filter: {mail: {eq: "ann@x.org"}}, set: {things: [{id: "`+e.ID+`"}]}}) { numUids } }`)
	}
	name, r, err := s.Export(t.Context(), t.TempDir(), "rdf", rules(t, staffRules))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(filepath.Base(name), "anonymized.r") {
		t.Error(name)
	}
	if len(r.Mails) != 1 || r.Mails["Page.key"] != 1 {
		t.Errorf("kept mail addresses: %v", r.Mails)
	}
	rdf, gql := unzip(t, filepath.Join(name, "g01.rdf.gz")), unzip(t, filepath.Join(name, "g01.gql_schema.gz"))
	for _, gone := range []string{"ann@", "bob@", "zoe@", "Ann", "Bob", "Why", "n1", "n2", "Person.age", "pin", "geojson", "Ask", "Person.asks"} {
		if strings.Contains(rdf, gone) {
			t.Errorf("%s is in the export:\n%s", gone, rdf)
		}
	}
	if strings.Contains(gql, "the-key") || strings.Contains(gql, "the-token") || !strings.Contains(gql, "a remark that stays") {
		t.Error(gql)
	}

	var schemas []struct{ Schema string }
	if err := json.Unmarshal([]byte(gql), &schemas); err != nil {
		t.Fatal(err)
	}
	copied, notes, err := importWith(t, schemas[0].Schema, rdf)
	if err != nil || len(notes) > 0 {
		t.Fatal(notes, err)
	}
	var out struct {
		QueryPerson []struct {
			Mail, Name, Kind string
			Nick             []string
			Team             []struct{ Mail, Name string }
			Things           []struct{ ID string }
		}
		QueryPage []struct{ Key, Author, Log string }
	}
	answer(t, copied, `{ queryPerson(filter: {has: kind}) { mail name kind nick team { mail name } things { id } } queryPage(order: {desc: key}) { key author log } }`, &out)
	if len(out.QueryPerson) != 1 || len(out.QueryPerson[0].Team) != 1 || len(out.QueryPerson[0].Things) != 2 || len(out.QueryPage) != 2 {
		t.Fatalf("%+v", out)
	}
	ann, page := out.QueryPerson[0], out.QueryPage[0]
	if !regexp.MustCompile(`^anon-[0-9a-f]{16}@example\.invalid$`).MatchString(ann.Mail) || ann.Kind != "admin" || ann.Team[0].Mail == ann.Mail {
		t.Errorf("%+v", ann)
	}
	if page.Author != ann.Name || len(ann.Nick) != 2 || ann.Nick[1] != ann.Name && ann.Nick[0] != ann.Name {
		t.Errorf("one value has two pseudonyms: %+v %+v", ann, page)
	}
	if !strings.HasPrefix(page.Log, ann.Mail+" pushed to git@x.org:repo, seen by anon-") {
		t.Error(page.Log)
	}
	if out.QueryPage[1].Author != "" {
		t.Errorf("%+v", out.QueryPage[1])
	}

	again, _, err := s.Export(t.Context(), t.TempDir(), "rdf", rules(t, staffRules))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(unzip(t, filepath.Join(again, "g01.rdf.gz")), ann.Mail) {
		t.Error("two exports give the same pseudonym")
	}
}

// A required text that is dropped is empty: without it, a query that asks for it loses the whole object.
func TestAnonymizedRequired(t *testing.T) {
	s := open(t, `type A { n: String! @id text: String! more: String }`)
	must(t, s, `mutation { addA(input: [{n: "x", text: "private", more: "private"}]) { numUids } }`)
	name, _, err := s.Export(t.Context(), t.TempDir(), "rdf", rules(t, `{keep: {A: [n]}, drop: {A: [text, more]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if rdf := unzip(t, filepath.Join(name, "g01.rdf.gz")); strings.Contains(rdf, "private") || !strings.Contains(rdf, `<A.text> ""`) || strings.Contains(rdf, "A.more") {
		t.Error(rdf)
	}
}

// The rules that forget a field, or that the export cannot follow, are refused before anything is written.
func TestAnonymizeRules(t *testing.T) {
	s := open(t, staff)
	for text, want := range map[string]string{
		strings.Replace(staffRules, "[home, age]", "[age]", 1):             "no rule for these fields, that may hold anything:\n  Person: [home]",
		strings.Replace(staffRules, "keep: {Page: [key]}", "", 1):          "Page: [key]",
		strings.Replace(staffRules, "[key]", "[key, old]", 1):              "Page.old: the schema has no such field",
		strings.Replace(staffRules, "Ask:", "Asks:", 1):                    "Asks.*: the schema has no such field",
		strings.Replace(staffRules, "[key]", "[key], \"*\": [note]", 1):    "only replace and drop may name all the types",
		strings.Replace(staffRules, "[key]", `["*"]`, 1):                   "only drops one type",
		strings.Replace(staffRules, "[key]", "[key], Person: [pin]", 1):    "Person.pin: a password is always dropped",
		strings.Replace(staffRules, "[author]", "[author, size]", 1):       "Page.size: only a text can be replaced",
		strings.Replace(staffRules, "[author]", "[author, kind]", 1):       "Person.kind: only a text can be replaced",
		strings.Replace(staffRules, "[home, age]", "[home, mail]", 1):      "Person.mail: an @id cannot be dropped",
		strings.Replace(staffRules, `"*": [note]`, `"*": [note, hits]`, 1): "Page.hits: it cannot be dropped",
	} {
		dir := t.TempDir()
		_, _, err := s.Export(t.Context(), dir, "rdf", rules(t, text))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
		if files, _ := filepath.Glob(filepath.Join(dir, "*")); len(files) > 0 {
			t.Errorf("%s: %v", want, files)
		}
	}
	if _, err := anonymize.Read([]byte("kep: {A: [n]}")); err == nil {
		t.Error("a rule with a wrong name is accepted")
	}

	linked := open(t, `type A { n: String! @id b: B! @hasInverse(field: list) } type B { n: String! @id list: [A] }`)
	for text, want := range map[string]string{
		`{keep: {A: [n]}, drop: {B: ["*"]}}`:          "A.b: the schema requires it, and B is dropped",
		`{keep: {A: [n], B: [n]}, drop: {B: [list]}}`: "A.b: it cannot be dropped",
		`{keep: {A: [n], B: [n]}, replace: {A: [b]}}`: "A.b: only a text can be replaced",
	} {
		if _, err := rules(t, text).Plan(linked.Store.Model); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

// The rules of the mutation are used, and a mistake in them never gives the real values.
func TestAnonymizedByAdmin(t *testing.T) {
	a := admin(t, `type A { n: String! @id note: String }`)
	must(t, a.Server, `mutation { addA(input: [{n: "Ann Real", note: "secret note"}]) { numUids } }`)
	a.ExportDir = t.TempDir()
	export := func(options, variables string) string {
		t.Helper()
		body, err := json.Marshal(map[string]any{"query": `mutation($rules: String) { export(input: {` + options + `}) { taskId } }`, "variables": json.RawMessage(variables)})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/admin", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = "127.0.0.1:1"
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w.Body.String()
	}
	const given = `anonymizeRules: $rules`
	for _, c := range []struct{ options, variables, want string }{
		{given, `{}`, "anonymizeRules is empty"}, // the variable was forgotten
		{given, `{"rules": null}`, "anonymizeRules is empty"},
		{given, `{"rules": " "}`, "anonymizeRules is empty"},
		{given, `{"rules": "drops: {}"}`, "field drops not found"},
		{given, `{"rules": "replace: {A: [n]}"}`, "A: [note]"}, // no rule for a text
		{given, `{"rules": "replace: {A: [n, other]}"}`, "other"},
		{`anonymous: true, ` + given, `{"rules": "keep: {}"}`, "anonymizeRules changes the values"},
	} {
		if out := export(c.options, c.variables); !strings.Contains(out, c.want) || !strings.Contains(out, "errors") {
			t.Errorf("%s %s: %s", c.options, c.variables, out)
		}
	}
	if left, _ := os.ReadDir(a.ExportDir); len(left) > 0 {
		t.Fatalf("a refused export left %v", left)
	}
	if out := export(given, `{"rules": "replace: {A: [n]}\ndrop: {A: [note]}"}`); strings.Contains(out, "errors") {
		t.Fatal(out)
	}
	files, _ := filepath.Glob(filepath.Join(a.ExportDir, "anonymized.r*", "g01.rdf.gz"))
	if len(files) != 1 {
		t.Fatal(files)
	}
	if out := unzip(t, files[0]); strings.Contains(out, "Real") || strings.Contains(out, "secret") || !strings.Contains(out, "anon-") {
		t.Error(out)
	}
}

// A relation goes away as a whole, whichever side the rule names.
func TestAnonymizedRelation(t *testing.T) {
	s := open(t, `type A { n: String! @id b: B @hasInverse(field: list) } type B { n: String! @id list: [A] }`)
	must(t, s, `mutation { addA(input: [{n: "x", b: {n: "y"}}]) { numUids } }`)
	for _, side := range []string{"A: [b]", "B: [list]"} {
		name, r, err := s.Export(t.Context(), t.TempDir(), "rdf", rules(t, `{keep: {A: [n], B: [n]}, drop: {`+side+`}}`))
		if err != nil {
			t.Fatal(err)
		}
		if r.Nodes != 2 || r.Triples != 4 {
			t.Errorf("%s: %+v\n%s", side, r, unzip(t, filepath.Join(name, "g01.rdf.gz")))
		}
	}
}
