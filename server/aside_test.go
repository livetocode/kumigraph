package server

import (
	"strings"
	"testing"
)

// A field that takes the name of another one, set aside, has its own indexes: without them two nodes could have one @id.
func TestIndexesAreNotSetAside(t *testing.T) {
	const (
		apart = `type Note implements Doc { code: String! @id one: Note many: [Note] } interface Doc { x: Int }`
		into  = `type Note implements Doc { y: Int } interface Doc { code: String! @id one: Note many: [Note] x: Int }`
	)
	// after each step, changeSchema compares the indexes with the ones of a new database
	changeSchema(t, apart, `mutation { addNote(input: [{code: "a", one: {code: "b"}, many: [{code: "b"}]}]) { numUids } }`, []string{into, apart, into,
		`type Other @dgraph(type: "Note") { z: Int } type Note @dgraph(type: "New") { code: String! @id one: Note many: [Note] }`})

	// a database of an older version, where the index went aside, is repaired by the next change of schema
	s := open(t, into)
	s.Wait() // or its indexes would be made at the same time as the ones below
	for _, sql := range []string{`DROP INDEX "Note.code.btree"`, `ALTER TABLE "Note" ADD COLUMN "-Note.code" text`, `CREATE UNIQUE INDEX "Note.code.btree" ON "Note" ("-Note.code")`} {
		if _, err := s.Store.Pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	takeSteps(t, s, []string{strings.Replace(into, "y: Int", "y: Int z: Int", 1)})
}
