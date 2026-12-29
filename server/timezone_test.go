package server

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/postgres"
)

// Dgraph writes its dates in UTC, whatever the time zone in the configuration of PostgreSQL.
func TestDatesAreInUTC(t *testing.T) {
	ctx, url := context.Background(), testdb.New(t)
	open := func() *Server {
		s, err := New(`type Event { id: String! @id at: DateTime @search all: [DateTime] }`)
		if err != nil {
			t.Fatal(err)
		}
		if s.Store.Pool, err = postgres.Open(ctx, url); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close(); s.Store.Pool.Close() })
		return s
	}
	if _, err := open().Store.Pool.Exec(ctx, `DO $$ BEGIN EXECUTE format('ALTER DATABASE %I SET TimeZone = ''US/Eastern''', current_database()); END $$`); err != nil {
		t.Fatal(err)
	}
	s := open()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{
		{`mutation { addEvent(input: [{id: "1", at: "2026-07-01T22:30:00-04:00", all: ["2026-01-01T00:00:00Z"]}]) { event { at all } } }`,
			`"at":"2026-07-02T02:30:00Z","all":["2026-01-01T00:00:00Z"]`},
		{`{ aggregateEvent { atMax } }`, `"atMax":"2026-07-02T02:30:00Z"`},
	} {
		query, want := c[0], c[1]
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/graphql", strings.NewReader(query))
		r.Header.Set("Content-Type", "application/graphql")
		s.ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s\n got %s\nwant %s", query, w.Body, want)
		}
	}
}
