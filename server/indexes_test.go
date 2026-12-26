package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/internal/testdb"
)

// The indexes follow the data, and never change an answer.
func TestTune(t *testing.T) {
	s, err := New(`type Page { id: ID! code: String! @id title: String @search(by: [exact, term]) unused: String @search(by: [exact]) }`)
	if err != nil {
		t.Fatal(err)
	}
	s.Store.Pool, s.Store.Tuned = testdb.Open(t), true
	ctx := context.Background()
	if err := s.Store.Create(ctx); err != nil {
		t.Fatal(err)
	}
	names := func() (l []string) {
		rows, err := s.Store.Pool.Query(ctx, "SELECT indexname FROM pg_indexes WHERE schemaname = 'public' ORDER BY 1")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			l = append(l, n)
		}
		return l
	}
	tune := func(want ...string) {
		t.Helper()
		if _, err := s.Store.Tune(ctx); err != nil {
			t.Fatal(err)
		}
		if got := names(); !slices.Equal(got, want) {
			t.Errorf("indexes %q, want %q", got, want)
		}
		if again, err := s.Store.Tune(ctx); err != nil || len(again.Create)+len(again.Drop) > 0 {
			t.Errorf("again: %v %v", again, err)
		}
	}
	search := `{ a: queryPage(filter: {title: {eq: "Page number 7"}}) { code } b: queryPage(filter: {title: {allofterms: "number 7"}}) { code } }`
	const found = `{"data":{"a":[{"code":"p7"}],"b":[{"code":"p7"}]}}`

	pages := make([]string, 30)
	for i := range pages {
		pages[i] = fmt.Sprintf(`{code: "p%d", title: "Page number %d"}`, i, i)
	}
	if out := ask(s, `mutation { addPage(input: [`+strings.Join(pages, ",")+`]) { numUids } }`); !strings.Contains(out, `"numUids":30`) {
		t.Fatal(out)
	}
	if got := names(); len(got) != 5 {
		t.Errorf("a new database has every index: %q", got)
	}
	tune("Page.code.btree", "Page_pkey") // a small table
	if got := ask(s, search); got != found {
		t.Error(got)
	}
	if _, err := s.Store.Pool.Exec(ctx, `INSERT INTO "Page" (code, title) SELECT 'q' || i, repeat('long text ', 40) || i FROM generate_series(1, 20000) i`); err != nil {
		t.Fatal(err)
	}
	tune("Page.code.btree", "Page.title.btree", "Page.title.term.gin", "Page_pkey") // unused has no value
	if got := ask(s, search); got != found {
		t.Error(got)
	}

	// the words of the searches are cut again after a change of the rules
	if _, err := s.Store.Pool.Exec(ctx, `UPDATE "Page" SET "title.term" = '{old}' WHERE code IN ('p7', 'p8')`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Store.Recut(ctx); err != nil || n != 20002 { // the 20 000 rows of the INSERT had no words
		t.Errorf("%d %v", n, err)
	}
	if got := ask(s, search); got != found {
		t.Error(got)
	}
}
