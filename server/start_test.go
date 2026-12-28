package server

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/postgres"
)

// The pods of a deployment start together: one of them makes the tables, and none of them stops.
func TestServersStartTogether(t *testing.T) {
	const schema = `type Book { isbn: String! @id title: String @search(by: [term, regexp]) authors: [Author] @hasInverse(field: books) }
type Author { name: String! @id books: [Book] }`
	ctx := context.Background()
	for name, before := range map[string]string{
		"empty database": "",
		// as after a restore without the schema kumigraph
		"tables without a schema": schema,
	} {
		t.Run(name, func(t *testing.T) {
			for range 5 {
				url := testdb.New(t)
				open := func(input string) *Server {
					s, err := New(input)
					if err != nil {
						t.Fatal(err)
					}
					if s.Store.Pool, err = postgres.Open(ctx, url); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { s.Close(); s.Store.Pool.Close() })
					// connected, so that they all ask at the same time
					if err := s.Store.Pool.Ping(ctx); err != nil {
						t.Fatal(err)
					}
					return s
				}
				if before != "" {
					if err := open(before).Store.CreateTables(ctx); err != nil {
						t.Fatal(err)
					}
				}
				servers := make([]*Server, 6)
				for i := range servers {
					servers[i] = open(schema)
				}
				if before == "" {
					servers[5] = open("") // it waits for a schema
				}
				var all sync.WaitGroup
				for i, s := range servers {
					all.Go(func() {
						if err := s.Start(ctx); err != nil {
							t.Errorf("server %d stops: %v", i, err)
						}
					})
				}
				all.Wait()
				for i, s := range servers {
					if err := s.Refresh(ctx); err != nil || s.Store.Version != 1 {
						t.Errorf("server %d has version %d of the schema: %v", i, s.Store.Version, err)
					}
				}
				var rows int
				if err := servers[0].Store.Pool.QueryRow(ctx, "SELECT count(*) FROM kumigraph.schema").Scan(&rows); err != nil || rows != 1 {
					t.Errorf("%d versions in the database: %v", rows, err)
				}
				must(t, servers[0], `mutation { addBook(input: [{isbn: "1", title: "Kindred", authors: [{name: "Butler"}]}]) { numUids } }`)
				if read := must(t, servers[4], `{ queryBook(filter: {title: {anyofterms: "kindred"}}) { authors { name } } }`); !strings.Contains(read, `"Butler"`) {
					t.Errorf("read %s", read)
				}
			}
		})
	}
}

// Each server makes the indexes that are missing: the ones that wait for their turn do not stop the one that works.
func TestServersMakeIndexesTogether(t *testing.T) {
	ctx := context.Background()
	s := open(t, `type Book { isbn: String! @id title: String @search(by: [term, regexp]) }`)
	s.Wait()
	made := tables(t, s)
	for _, i := range s.Store.Indexes() {
		if !i.Unique {
			if _, err := s.Store.Pool.Exec(ctx, `DROP INDEX "`+i.Name+`"`); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(tables(t, s)) == len(made) {
		t.Fatal("no index was dropped")
	}
	// held for a moment, so that they all wait before the first one works
	turn, err := s.Store.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const tuneLock = 7236918441 // of postgres/tune.go
	if _, err := turn.Exec(ctx, "SELECT pg_advisory_lock($1)", tuneLock); err != nil {
		t.Fatal(err)
	}
	var all sync.WaitGroup
	for range 3 {
		all.Go(func() {
			if _, err := s.Store.Tune(ctx); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := turn.Exec(ctx, "SELECT pg_advisory_unlock($1)", tuneLock); err != nil {
		t.Fatal(err)
	}
	turn.Release()
	all.Wait()
	if now := tables(t, s); !slices.Equal(now, made) {
		t.Errorf("made %q, not %q", now, made)
	}
}
