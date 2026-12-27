package server

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/postgres"
)

// The tables of Kumigraph are in the schema kumigraph, and the ones of the types in public: they may have the same names,
// also when PostgreSQL looks in kumigraph first, as it does for a user of that name.
func TestInternalNames(t *testing.T) {
	const input = `type task { status: String! @id result: String @search(by: [regexp]) }
type schema { version: String! @id }
type import { last_uid: String! @id }`
	for _, path := range []string{`"$user", public`, "kumigraph, public", "''"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			url := testdb.New(t)
			start := func() *Server {
				pool, err := postgres.Open(ctx, url)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(pool.Close)
				s, err := New(input)
				if err != nil {
					t.Fatal(err)
				}
				s.Store.Pool = pool
				if err := s.Start(ctx); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(s.Close)
				return s
			}
			admin, err := pgx.Connect(ctx, url)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = admin.Close(ctx) }()
			for _, sql := range []string{"CREATE SCHEMA kumigraph", "ALTER DATABASE " + admin.Config().Database + " SET search_path = " + path} {
				if _, err := admin.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			s := start()
			must(t, s, `mutation { addtask(input: [{status: "mine", result: "r"}]) { numUids } addschema(input: [{version: "v"}]) { numUids } addimport(input: [{last_uid: "u"}]) { numUids } }`)
			if id, err := s.Store.AddTask(ctx); err != nil || id != 1 {
				t.Errorf("task %d: %v", id, err)
			}
			// the catalog and the queries must speak of the same tables, also in a server that starts later
			if err := s.Update(ctx, strings.Replace(input, "result:", "more: Int result:", 1)); err != nil {
				t.Fatal(err)
			}
			s = start()
			if out := must(t, s, `{ querytask { status result more } queryschema { version } queryimport { last_uid } }`); !strings.Contains(out,
				`{"querytask":[{"status":"mine","result":"r","more":null}],"queryschema":[{"version":"v"}],"queryimport":[{"last_uid":"u"}]}`) {
				t.Error(out)
			}
			var n int
			if err := s.Store.Pool.QueryRow(ctx, "SELECT count(*) FROM pg_class WHERE relnamespace = 'kumigraph'::regnamespace AND relkind = 'r'").Scan(&n); err != nil || n != 2 {
				t.Errorf("%d tables in the schema kumigraph: %v", n, err)
			}
		})
	}
	for _, name := range []string{"uid_seq", "pg_class"} {
		if _, err := New("type " + name + " { n: String! @id }"); err == nil || !strings.Contains(err.Error(), "this name is taken") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
