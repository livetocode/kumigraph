package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/postgres"
)

// open starts a server on a new database.
func open(t *testing.T, input string) *Server {
	t.Helper()
	s, err := New(input)
	if err != nil {
		t.Fatal(err)
	}
	s.Store.Pool = testdb.Open(t)
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// tables describes the tables and the indexes, without what was set aside.
func tables(t *testing.T, s *Server) []string {
	t.Helper()
	s.Wait()
	rows, err := s.Store.Pool.Query(context.Background(), `SELECT c.relname || '.' || a.attname || ' ' || format_type(a.atttypid, a.atttypmod) || ' ' || a.attcollation
FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' AND c.relname NOT LIKE '-%' AND a.attname NOT LIKE '-%'
UNION ALL SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND indexname NOT LIKE '%pkey%' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var l []string
	for rows.Next() {
		var one string
		if err := rows.Scan(&one); err != nil {
			t.Fatal(err)
		}
		l = append(l, one)
	}
	return l
}

func must(t *testing.T, s *Server, q string) string {
	t.Helper()
	out := ask(s, q)
	if strings.Contains(out, `"errors"`) {
		t.Fatalf("%.500s\n%s", q, out)
	}
	return out
}

const shelf = `type Book { code: String! @id title: String @search(by: [term]) pages: Int tags: [String] author: Author @hasInverse(field: books) similar: [Book] note: String }
type Author { name: String! @id books: [Book] }`

const books = `mutation { addBook(input: [
	{code: "a", title: "The red house", pages: 10, tags: ["x", "y"], author: {name: "Ann"}, similar: [{code: "b", title: "Blue houses", pages: 20, author: {name: "Bob"}}], note: "n"},
	{code: "c", title: "Red", author: {name: "Ann"}, similar: [{code: "a"}, {code: "b"}]}]) { numUids } }`

// Each step changes the schema of the same data, then reads it again. Dgraph keeps the data by predicate.
func TestUpdateSchema(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []string // a schema, or a request and its answer separated by =>
	}{
		{"add a field and a type", []string{
			`type Book { code: String! @id title: String @search(by: [term]) pages: Int tags: [String] author: Author @hasInverse(field: books) similar: [Book] note: String isbn: String @search(by: [hash]) shop: Shop @hasInverse(field: books) }
			type Author { name: String! @id books: [Book] } type Shop { name: String! @id books: [Book] }`,
			`mutation { updateBook(input: {filter: {code: {eq: "a"}}, set: {isbn: "1", shop: {name: "s"}}}) { book { code title isbn shop { books { code } } } } } => {"data":{"updateBook":{"book":[{"code":"a","title":"The red house","isbn":"1","shop":{"books":[{"code":"a"}]}}]}}}`,
			`{ queryBook(filter: {isbn: {eq: "1"}}) { code } } => {"data":{"queryBook":[{"code":"a"}]}}`}},
		{"remove a field, then bring it back", []string{
			`type Book { code: String! @id similar: [Book] } type Author { name: String! @id }`,
			`{ queryBook(filter: {code: {eq: "c"}}) { similar { code } } } => {"data":{"queryBook":[{"similar":[{"code":"a"},{"code":"b"}]}]}}`,
			`mutation { addBook(input: [{code: "d"}]) { numUids } } => {"data":{"addBook":{"numUids":1}}}`,
			shelf,
			`{ queryBook(order: {asc: code}) { title pages tags author { name } note } } => {"data":{"queryBook":[{"title":"The red house","pages":10,"tags":["x","y"],"author":{"name":"Ann"},"note":"n"},{"title":"Blue houses","pages":20,"tags":[],"author":{"name":"Bob"},"note":null},{"title":"Red","pages":null,"tags":[],"author":{"name":"Ann"},"note":null},{"title":null,"pages":null,"tags":[],"author":null,"note":null}]}}`,
			`{ queryBook(filter: {title: {allofterms: "red"}}, order: {asc: code}) { code } } => {"data":{"queryBook":[{"code":"a"},{"code":"c"}]}}`}},
		{"remove a type, then bring it back", []string{
			`type Author { name: String! @id }`,
			`{ queryAuthor(order: {asc: name}) { name } } => {"data":{"queryAuthor":[{"name":"Ann"},{"name":"Bob"}]}}`,
			shelf,
			`{ queryAuthor(order: {asc: name}) { name books(order: {asc: code}) { code similar { code } } } } => {"data":{"queryAuthor":[{"name":"Ann","books":[{"code":"a","similar":[{"code":"b"}]},{"code":"c","similar":[{"code":"a"},{"code":"b"}]}]},{"name":"Bob","books":[{"code":"b","similar":[]}]}]}}`}},
		{"other names, same predicates", []string{
			`type Work @dgraph(type: "Book") { code: String! @id @dgraph(pred: "Book.code") note: String @search(by: [term]) @dgraph(pred: "Book.title") title: String @dgraph(pred: "Book.note")
				by: Author @dgraph(pred: "Book.author") @hasInverse(field: works) near: [Work] @dgraph(pred: "Book.similar") }
			type Author { name: String! @id works: [Work] @dgraph(pred: "Author.books") }`,
			`{ queryWork(filter: {note: {anyofterms: "HOUSE"}}, order: {asc: code}) { code note title by { name works(order: {asc: code}) { code } } near { code } } } => {"data":{"queryWork":[{"code":"a","note":"The red house","title":"n","by":{"name":"Ann","works":[{"code":"a"},{"code":"c"}]},"near":[{"code":"b"}]}]}}`,
			shelf,
			`{ queryBook(filter: {code: {eq: "a"}}) { title note author { name } similar { code } } } => {"data":{"queryBook":[{"title":"The red house","note":"n","author":{"name":"Ann"},"similar":[{"code":"b"}]}]}}`}},
		{"searches", []string{
			`type Book { code: String! @id title: String @search(by: [fulltext, exact, regexp]) pages: Int @search tags: [String] @search(by: [exact]) author: Author @hasInverse(field: books) similar: [Book] note: String }
			type Author { name: String! @id @search(by: [regexp]) books: [Book] }`,
			`mutation { updateBook(input: {filter: {code: {eq: "c"}}, set: {title: "Green houses"}}) { numUids } } => {"data":{"updateBook":{"numUids":1}}}`,
			`{ a: queryBook(filter: {title: {alloftext: "house"}}, order: {asc: title}) { code } b: queryBook(filter: {tags: {eq: "y"}, pages: {le: 10}}) { code } } => {"data":{"a":[{"code":"b"},{"code":"c"},{"code":"a"}],"b":[{"code":"a"}]}}`,
			shelf, // the words of term must know the new title
			`{ queryBook(filter: {title: {allofterms: "green"}}) { code } } => {"data":{"queryBook":[{"code":"c"}]}}`}},
		{"types that convert", []string{
			`type Book { code: [String] title: [String] @search(by: [term]) pages: Float tags: [String] author: Author @hasInverse(field: books) similar: [Book] note: Kind } enum Kind { n }
			type Author { name: String! books: [Book] }`,
			`{ queryBook(filter: {title: {allofterms: "red house"}}) { code title pages note } } => {"data":{"queryBook":[{"code":["a"],"title":["The red house"],"pages":10,"note":"n"}]}}`}},
		{"a relation loses its inverse", []string{
			`type Book { code: String! @id title: String @search(by: [term]) pages: Int tags: [String] author: Author similar: [Book] note: String } type Author { name: String! @id books: [Book] }`,
			`{ queryAuthor(order: {asc: name}) { name books(order: {asc: code}) { code author { name } } } } => {"data":{"queryAuthor":[{"name":"Ann","books":[{"code":"a","author":{"name":"Ann"}},{"code":"c","author":{"name":"Ann"}}]},{"name":"Bob","books":[{"code":"b","author":{"name":"Bob"}}]}]}}`,
			`mutation { updateBook(input: {filter: {code: {eq: "c"}}, set: {author: {name: "Cat"}}}) { numUids } } => {"data":{"updateBook":{"numUids":1}}}`,
			`{ getAuthor(name: "Ann") { books(order: {asc: code}) { code } } } => {"data":{"getAuthor":{"books":[{"code":"a"},{"code":"c"}]}}}`}},
		{"only the list stays", []string{
			`type Book { code: String! @id } type Author { name: String! @id books: [Book] }`,
			`mutation { updateAuthor(input: {filter: {name: {eq: "Bob"}}, set: {books: [{code: "c"}]}}) { numUids } } => {"data":{"updateAuthor":{"numUids":1}}}`,
			`{ queryAuthor(order: {asc: name}) { books(order: {asc: code}) { code } } } => {"data":{"queryAuthor":[{"books":[{"code":"a"},{"code":"c"}]},{"books":[{"code":"b"},{"code":"c"}]}]}}`}},
		{"a relation becomes a list, and its own inverse", []string{
			`type Book { code: String! @id title: String @search(by: [term]) pages: Int tags: [String] author: [Author] @hasInverse(field: books) similar: [Book] @hasInverse(field: similar) note: String } type Author { name: String! @id books: [Book] }`,
			`mutation { updateBook(input: {filter: {code: {eq: "b"}}, set: {author: [{name: "Ann"}]}}) { numUids } } => {"data":{"updateBook":{"numUids":1}}}`,
			`{ queryBook(order: {asc: code}) { author(order: {asc: name}) { name } similar(order: {asc: code}) { code } } getAuthor(name: "Ann") { books(order: {asc: code}) { code } } } => {"data":{"queryBook":[{"author":[{"name":"Ann"}],"similar":[{"code":"b"},{"code":"c"}]},{"author":[{"name":"Ann"},{"name":"Bob"}],"similar":[{"code":"a"},{"code":"c"}]},{"author":[{"name":"Ann"}],"similar":[{"code":"a"},{"code":"b"}]}],"getAuthor":{"books":[{"code":"a"},{"code":"b"},{"code":"c"}]}}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			changeSchema(t, shelf, books, tc.steps)
		})
	}
}

// changeSchema makes a database, then runs steps: a new schema, or a request and its answer separated by =>.
func changeSchema(t *testing.T, input, data string, steps []string) {
	t.Helper()
	s := open(t, input)
	must(t, s, data)
	takeSteps(t, s, steps)
}

func takeSteps(t *testing.T, s *Server, steps []string) {
	t.Helper()
	for _, step := range steps {
		if q, want, isQuery := strings.Cut(step, " => "); isQuery {
			if got := ask(s, q); got != want {
				t.Errorf("%s\n got %s\nwant %s", q, got, want)
			}
			continue
		}
		if err := s.Update(context.Background(), step); err != nil {
			t.Fatal(err)
		}
		if got, want := tables(t, s), tables(t, open(t, step)); !slices.Equal(got, want) {
			t.Errorf("the tables differ from the ones of a new database\n got %s\nwant %s", strings.Join(got, "\n     "), strings.Join(want, "\n     "))
		}
	}
}

// The inverse of a list of an interface is in the tables of all its types.
func TestUpdateSchemaInterface(t *testing.T) {
	const (
		types = ` type Note implements Doc { text: String } type Memo implements Doc { size: Int }`
		both  = `type Person { name: String! @id docs: [Doc] } interface Doc { code: String! @id owner: Person @hasInverse(field: docs) }` + types
		read  = `{ queryPerson(order: {asc: name}) { name docs(order: {asc: code}) { code } } queryDoc(order: {asc: code}) { code owner { name } } } => `
		first = `{"data":{"queryPerson":[{"name":"Ann","docs":[{"code":"m"},{"code":"n"}]},{"name":"Bob","docs":[{"code":"o"}]}],"queryDoc":[{"code":"m","owner":{"name":"Ann"}},{"code":"n","owner":{"name":"Ann"}},{"code":"o","owner":{"name":"Bob"}}]}}`
	)
	data := `mutation { addPerson(input: [{name: "Ann", docs: [{code: "m"}, {code: "n"}]}, {name: "Bob", docs: [{code: "o"}]}]) { numUids } }`
	fill := `mutation { a: addNote(input: [{code: "n"}, {code: "o"}]) { numUids } b: addMemo(input: [{code: "m"}]) { numUids } `
	data = fill + strings.TrimPrefix(data, "mutation {")
	t.Run("loses its inverse, and gets it back", func(t *testing.T) {
		t.Parallel()
		changeSchema(t, both, data, []string{
			read + first,
			strings.Replace(both, " @hasInverse(field: docs)", "", 1),
			read + first,
			both,
			read + first,
			`mutation { updatePerson(input: {filter: {name: {eq: "Bob"}}, set: {docs: [{code: "m"}]}}) { numUids } } => {"data":{"updatePerson":{"numUids":1}}}`,
			read + `{"data":{"queryPerson":[{"name":"Ann","docs":[{"code":"n"}]},{"name":"Bob","docs":[{"code":"m"},{"code":"o"}]}],"queryDoc":[{"code":"m","owner":{"name":"Bob"}},{"code":"n","owner":{"name":"Ann"}},{"code":"o","owner":{"name":"Bob"}}]}}`,
			`mutation { updatePerson(input: {filter: {name: {eq: "Bob"}}, remove: {docs: [{code: "m"}]}}) { person { docs { code } } } } => {"data":{"updatePerson":{"person":[{"docs":[{"code":"o"}]}]}}}`,
			`mutation { updatePerson(input: {filter: {has: name}, remove: {docs: [{code: "n"}, {code: "o"}]}}) { numUids } } => {"data":{"updatePerson":{"numUids":2}}}`,
			read + `{"data":{"queryPerson":[{"name":"Ann","docs":[]},{"name":"Bob","docs":[]}],"queryDoc":[{"code":"m","owner":null},{"code":"n","owner":null},{"code":"o","owner":null}]}}`,
		})
	})
	t.Run("a new type of the interface", func(t *testing.T) {
		t.Parallel()
		changeSchema(t, both, data, []string{
			both + ` type Mail implements Doc { to: String }`,
			`mutation { addMail(input: [{code: "z", owner: {name: "Bob"}}]) { numUids } } => {"data":{"addMail":{"numUids":1}}}`,
			`{ getPerson(name: "Bob") { docs(order: {asc: code}) { __typename code } } } => {"data":{"getPerson":{"docs":[{"__typename":"Note","code":"o"},{"__typename":"Mail","code":"z"}]}}}`,
			both,
			read + first,
		})
	})
}

// A change that is refused leaves everything as it was.
func TestUpdateSchemaRefuses(t *testing.T) {
	s := open(t, shelf)
	must(t, s, books)
	must(t, s, `mutation { updateBook(input: {filter: {code: {eq: "b"}}, set: {note: "n"}}) { numUids } }`)
	before := tables(t, s)
	all := `{ queryBook(order: {asc: code}) { code title pages tags author { name } similar { code } note } }`
	data := must(t, s, all)
	for name, tc := range map[string]struct{ schema, want string }{
		"not a schema":        {`type Book {`, "Expected Name"},
		"lambda":              {`type Book { code: String! @id x: String @lambda }`, "@lambda"},
		"text to number":      {strings.Replace(shelf, "title: String @search(by: [term])", "title: Int", 1), "Schema change not allowed from text to integer without deleting pred: Book.title"},
		"list to one value":   {strings.Replace(shelf, "tags: [String]", "tags: String", 1), "Book.tags"},
		"list to one node":    {strings.Replace(shelf, "similar: [Book]", "similar: Book", 1), "Book.similar can only keep one node"},
		"scalar to node":      {strings.Replace(shelf, "note: String", "note: Author", 1), "from scalar to uid"},
		"node to scalar":      {strings.Replace(shelf, "similar: [Book]", "similar: String", 1), "from scalar to uid"},
		"id with duplicates":  {strings.Replace(shelf, "note: String", "note: String @id", 1), "several nodes have the same value"},
		"one to one, several": {`type Book { code: String! @id author: Author @hasInverse(field: books) } type Author { name: String! @id books: Book }`, "can only keep one node"},
	} {
		err := s.Update(context.Background(), tc.schema)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
		if got := tables(t, s); !slices.Equal(got, before) {
			t.Errorf("%s: the tables changed", name)
		}
		if got := ask(s, all); got != data {
			t.Errorf("%s: %s", name, got)
		}
	}
	// once the values are gone, the change is accepted
	if err := s.Store.DropPredicate(context.Background(), "Book.title"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(context.Background(), strings.Replace(shelf, "title: String @search(by: [term])", "title: Int", 1)); err != nil {
		t.Error(err)
	}
}

// Two servers share the database, and the writes go on while the schema changes. Nothing may be lost: each node must be
// found by the words of its title, whichever server wrote it and whenever.
func TestUpdateSchemaWhileWriting(t *testing.T) {
	ctx := context.Background()
	const without, with = `type Page { code: String! @id title: String @search(by: [exact]) }`, `type Page { code: String! @id title: String @search(by: [exact, term]) more: String }`
	a := open(t, without)
	b, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	b.Store.Pool = a.Store.Pool
	if err := b.Start(ctx); err != nil { // it finds the schema in the database
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	var written atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 4 {
		s := []*Server{a, b}[i%2]
		wg.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				out := ask(s, fmt.Sprintf(`mutation { addPage(input: [{code: "%d-%d", title: "same title"}]) { numUids } }`, i, n))
				if out != `{"data":{"addPage":{"numUids":1}}}` {
					t.Error(out)
					return
				}
				written.Add(1)
			}
		})
	}
	for i := range 10 {
		s, input := []*Server{a, b}[i/2%2], []string{with, without}[i%2]
		if err := s.Update(ctx, input); err != nil {
			t.Error(err)
		}
	}
	if err := a.Update(ctx, with); err != nil {
		t.Error(err)
	}
	close(stop)
	wg.Wait()
	want := fmt.Sprintf(`{"data":{"aggregatePage":{"count":%d}}}`, written.Load())
	for _, s := range []*Server{a, b} {
		if got := ask(s, `{ aggregatePage(filter: {title: {allofterms: "same title"}}) { count } }`); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	if written.Load() < 20 {
		t.Errorf("only %d writes", written.Load())
	}
}

func TestStart(t *testing.T) {
	ctx := context.Background()
	s := open(t, shelf)
	again, err := New(`type Other { name: String }`) // the file is older than the database, or newer: the database wins
	if err != nil {
		t.Fatal(err)
	}
	again.Store.Pool = s.Store.Pool
	if err := again.Start(ctx); err != nil || again.input != shelf {
		t.Errorf("%v %s", err, again.input)
	}
	again.Close()

	// tables without a schema, from an import or an older version
	if _, err := s.Store.Pool.Exec(ctx, "DROP SCHEMA kumigraph CASCADE"); err != nil {
		t.Fatal(err)
	}
	for input, want := range map[string]string{"": "no schema", `type Other { name: String }`: "no table Other", strings.Replace(shelf, "pages: Int", "pages: Float", 1): "Book.pages is not a double"} {
		x, err := New(input)
		if err != nil {
			t.Fatal(err)
		}
		x.Store = &postgres.Store{Layout: x.Store.Layout, Pool: s.Store.Pool}
		if err := x.Start(ctx); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", input, err)
		}
	}
	x, err := New(shelf)
	if err != nil {
		t.Fatal(err)
	}
	x.Store.Pool = s.Store.Pool
	if err := x.Start(ctx); err != nil {
		t.Error(err)
	}
	x.Close()
	if version, input, err := x.Store.Saved(ctx); version != 1 || input != shelf || err != nil {
		t.Errorf("%d %v", version, err)
	}
}

// A text that is too long for an index of @search is kept: the index goes away.
func TestLongText(t *testing.T) {
	s := open(t, `type Page { code: String! @id title: String @search(by: [exact]) }`)
	s.Wait()
	long := make([]byte, 20000) // PostgreSQL would compress a text that repeats itself
	for i, r := 0, uint32(1); i < len(long); i++ {
		r = r*1664525 + 1013904223
		long[i] = 'a' + byte(r>>24)%26
	}
	must(t, s, `mutation { addPage(input: [{code: "a", title: "`+string(long)+`"}]) { numUids } }`)
	if got := must(t, s, `{ queryPage(filter: {title: {eq: "`+string(long)+`"}}) { code } }`); got != `{"data":{"queryPage":[{"code":"a"}]}}` {
		t.Error(got)
	}
	must(t, s, `mutation { deletePage(filter: {}) { numUids } }`)
	var running sync.WaitGroup // others do the same at the same time, with a new index
	// TRUNCATE, because an index also takes the deleted nodes that another transaction may still see
	if _, err := s.Store.Pool.Exec(t.Context(), `TRUNCATE "Page" CASCADE; CREATE INDEX "`+titleIndex(t, s)+`" ON "Page" (title)`); err != nil {
		t.Fatal(err)
	}
	for i := range 8 {
		running.Go(func() {
			if out := ask(s, fmt.Sprintf(`mutation { addPage(input: [{code: "b%d", title: "%s"}]) { numUids } }`, i, long)); out != `{"data":{"addPage":{"numUids":1}}}` {
				t.Errorf("%.300s", out)
			}
		})
	}
	running.Wait()
	if out := ask(s, `mutation { addPage(input: [{code: "`+string(long)+`"}]) { numUids } }`); !strings.Contains(out, "too long for an index") {
		t.Errorf("%.200s", out)
	}
}

func titleIndex(t *testing.T, s *Server) string {
	t.Helper()
	for _, i := range s.Store.Indexes() {
		if i.Optional && i.Column == "title" && !strings.Contains(i.SQL, "hash") {
			return i.Name
		}
	}
	t.Fatal("no index on title")
	return ""
}

// While another change of schema lasts, a request does not wait for longer than its own time.
func TestRefreshGivesUp(t *testing.T) {
	s := open(t, `type A { n: String! @id }`)
	if err := s.updating.take(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.updating.leave()
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer stop()
	if err := s.Refresh(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
}
