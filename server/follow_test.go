package server

import (
	"strings"
	"testing"
)

// The values, the ids, the relations and their inverses follow a field that moves between a type and its interface.
func TestFollow(t *testing.T) {
	const (
		apart = `interface Doc { code: String! @id } type Note implements Doc { title: String @search(by: [term]) tags: [String] owner: Person @hasInverse(field: notes) refs: [Note] }
			type Memo implements Doc { title: String @search(by: [term]) size: Int } type Person { name: String! @id notes: [Note] docs: [Doc] }`
		data = `mutation { addNote(input: [{code: "n", title: "red house", tags: ["x"], owner: {name: "Ann"}, refs: [{code: "o", title: "blue"}]}]) { numUids }
			addMemo(input: [{code: "m", title: "red", size: 1}]) { numUids } updatePerson(input: {filter: {has: name}, set: {docs: [{code: "n"}, {code: "m"}]}}) { numUids } }`
		read = `{ queryNote(filter: {title: {anyofterms: "red"}}) { code title tags owner { name notes { code } docs(order: {asc: code}) { code } } refs { code } } getMemo(code: "m") { title size } } => ` +
			`{"data":{"queryNote":[{"code":"n","title":"red house","tags":["x"],"owner":{"name":"Ann","notes":[{"code":"n"}],"docs":[{"code":"m"},{"code":"n"}]},"refs":[{"code":"o"}]}],"getMemo":{"title":"red","size":1}}}`
	)
	inBoth := strings.Replace(apart, "code: String! @id }", "code: String! @id title: String @search(by: [term]) }", 1)
	inInterface := strings.Replace(strings.Replace(inBoth, "Note implements Doc { title: String @search(by: [term])", "Note implements Doc {", 1), "Memo implements Doc { title: String @search(by: [term])", "Memo implements Doc {", 1)
	// Note gives its relations to an interface of its own, and takes its id back from Doc
	moved := `interface Doc { title: String @search(by: [term]) } interface Owned { owner: Person refs: [Note] }
		type Note implements Doc & Owned { code: String! @id tags: [String] } type Memo implements Doc { code: String! @id size: Int } type Person { name: String! @id notes: [Note] docs: [Doc] }`
	withoutDocs := strings.NewReplacer(" docs(order: {asc: code}) { code }", "", `,"docs":[{"code":"m"},{"code":"n"}]`, "").Replace(read) // Doc has no code there
	for name, steps := range map[string][]string{
		"into the interface, and back":           {inBoth, read, inInterface, read, apart, read},
		"at once":                                {inInterface, read, inBoth, read},
		"another name for the interface":         {strings.ReplaceAll(apart, "Doc", "Paper"), read, apart, read},
		"another name, and into it":              {strings.ReplaceAll(inInterface, "Doc", "Paper"), read},
		"the relations, and out of an interface": {moved, withoutDocs, apart, read},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := open(t, apart)
			s.Follow = true
			must(t, s, data)
			takeSteps(t, s, steps)
			// what is written later has the same place
			must(t, s, `mutation { addNote(input: [{code: "z", title: "green", owner: {name: "Bob"}}]) { numUids } }`)
			if out := ask(s, `{ queryNote(filter: {title: {anyofterms: "green"}}) { code owner { name } } }`); out != `{"data":{"queryNote":[{"code":"z","owner":{"name":"Bob"}}]}}` {
				t.Error(out)
			}
		})
	}
}

// By default the data belongs to the predicate, as in Dgraph, and the same goes for a predicate that the schema chooses.
func TestDoesNotFollow(t *testing.T) {
	const (
		apart = `interface Doc { code: String! @id } type Note implements Doc { title: String }`
		data  = `mutation { addNote(input: [{code: "n", title: "T"}]) { numUids } }`
		empty = `{ queryNote { code title } } => {"data":{"queryNote":[{"code":"n","title":null}]}}`
		full  = `{ queryNote { code title } } => {"data":{"queryNote":[{"code":"n","title":"T"}]}}`
		into  = `interface Doc { code: String! @id title: String } type Note implements Doc { x: Int }`
	)
	changeSchema(t, apart, data, []string{into, empty, apart, full})
	s := open(t, apart)
	s.Follow = true
	must(t, s, data)
	takeSteps(t, s, []string{
		`interface Doc { code: String! @id } type Note implements Doc { title: String @dgraph(pred: "other") }`, empty,
		apart, full, // nothing was written in "other": the first value comes back
	})
}

// Two sets of values for one field: nothing is chosen in silence, and nothing is lost.
func TestFollowRefuses(t *testing.T) {
	const (
		apart = `interface Doc { code: String! @id } type Note implements Doc { title: String }`
		into  = `interface Doc { code: String! @id title: String } type Note implements Doc { x: Int }`
		read  = `{ queryNote { title } }`
	)
	s := open(t, apart)
	must(t, s, `mutation { addNote(input: [{code: "n", title: "first"}]) { numUids } }`)
	takeSteps(t, s, []string{into}) // like Dgraph: the first value is set aside
	must(t, s, `mutation { updateNote(input: {filter: {has: code}, set: {title: "second"}}) { numUids } }`)
	s.Follow = true
	if err := s.Update(t.Context(), apart); err == nil || !strings.Contains(err.Error(), `{"drop_attr": "Note.title"}`) {
		t.Fatal(err)
	}
	if out := ask(s, read); !strings.Contains(out, "second") {
		t.Error(out)
	}
	if err := s.Store.DropPredicate(t.Context(), "Note.title"); err != nil {
		t.Fatal(err)
	}
	takeSteps(t, s, []string{apart, read + ` => {"data":{"queryNote":[{"title":"second"}]}}`})
	// another type of value: refused like for any field, instead of being set aside
	if err := s.Update(t.Context(), strings.Replace(into, "title: String", "title: Int", 1)); err == nil || !strings.Contains(err.Error(), "Schema change not allowed") {
		t.Error(err)
	}
}

// The same for the relations, whose pairs are in a table or in a column.
func TestFollowRefusesRelations(t *testing.T) {
	const (
		apart = `interface Doc { code: String! @id } type Note implements Doc { one: Note many: [Note] }`
		into  = `interface Doc { code: String! @id one: Note many: [Note] } type Note implements Doc { x: Int }`
		set   = `mutation { updateNote(input: {filter: {code: {eq: "a"}}, set: {one: {code: "b"}, many: [{code: "b"}]}}) { numUids } }`
		read  = `{ getNote(code: "a") { one { code } many { code } } } => {"data":{"getNote":{"one":{"code":"b"},"many":[{"code":"b"}]}}}`
	)
	s := open(t, apart)
	must(t, s, `mutation { addNote(input: [{code: "a"}, {code: "b"}]) { numUids } }`)
	must(t, s, set)
	takeSteps(t, s, []string{into})
	s.Follow = true
	takeSteps(t, s, []string{apart, read}) // nothing was written meanwhile
	s.Follow = false
	takeSteps(t, s, []string{into})
	must(t, s, set)
	s.Follow = true
	for _, pred := range []string{"Note.one", "Note.many"} {
		if err := s.Update(t.Context(), apart); err == nil || !strings.Contains(err.Error(), pred) {
			t.Fatal(err)
		}
		if err := s.Store.DropPredicate(t.Context(), pred); err != nil {
			t.Fatal(err)
		}
	}
	takeSteps(t, s, []string{apart, read})
}
