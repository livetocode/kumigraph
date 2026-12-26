package server

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

// fails has PostgreSQL do something at each new A: at once, or during the commit.
func fails(t *testing.T, s *Server, when, do string) {
	t.Helper()
	sql := `CREATE OR REPLACE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN ` + do + `; RETURN NULL; END $$; DROP TRIGGER IF EXISTS fail ON "A"; `
	if when == "commit" {
		sql += `CREATE CONSTRAINT TRIGGER fail AFTER INSERT ON "A" DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail()`
	} else {
		sql += `CREATE TRIGGER fail AFTER INSERT ON "A" FOR EACH ROW EXECUTE FUNCTION fail()`
	}
	if _, err := s.Store.Pool.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

// A client learns whether a mutation is done, and whether trying again makes sense.
func TestFailuresOfPostgreSQL(t *testing.T) {
	s := open(t, `type A { code: String! @id }`)
	add := `mutation { addA(input: [{code: "x"}]) { numUids } }`
	for _, c := range []struct{ when, do, want string }{
		{"insert", `RAISE EXCEPTION 'secret' USING ERRCODE = '53100'`, "nothing was done, try again (SQLSTATE 53100)"},
		{"commit", `RAISE EXCEPTION 'secret' USING ERRCODE = '53100'`, "nothing was done, try again (SQLSTATE 53100)"},
		{"insert", `RAISE EXCEPTION 'the reason' USING ERRCODE = '23514'`, "the reason"},
		{"commit", `RAISE EXCEPTION 'the reason' USING ERRCODE = '23514'`, "the reason"},
		{"commit", `PERFORM pg_terminate_backend(pg_backend_pid())`, "may be done or not"},
		{"insert", `PERFORM pg_terminate_backend(pg_backend_pid())`, "nothing was done, try again"},
	} {
		fails(t, s, c.when, c.do)
		out := ask(s, add)
		if !strings.Contains(out, c.want) || !strings.Contains(out, `"data":{"addA":null}`) || strings.Contains(out, "secret") {
			t.Errorf("%s, %s: %s", c.when, c.do, out)
		}
		if out := ask(s, `{ queryA { code } }`); out != `{"data":{"queryA":[]}}` {
			t.Errorf("%s, %s: %s", c.when, c.do, out)
		}
	}
}

// The errors of a connection name the server and its user: a client must not see them.
func TestUnreachable(t *testing.T) {
	s, err := New(`type A { code: String! @id }`)
	if err != nil {
		t.Fatal(err)
	}
	if s.Store.Pool, err = postgres.Open(t.Context(), "postgres://somebody@127.0.0.1:1/x"); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, q := range []string{`{ queryA { code } }`, `{ x: aggregateA { count } y: aggregateA { count } }`, `mutation { addA(input: [{code: "x"}]) { numUids } }`} {
		ctx, stop := context.WithTimeout(t.Context(), 100*time.Millisecond) // it does not wait for PostgreSQL to come back
		var out bytes.Buffer
		_, _ = s.Do(ctx, &schema.Request{Query: q}).WriteTo(&out)
		stop()
		if !strings.Contains(out.String(), "PostgreSQL is not available, so nothing was done, try again") || strings.Contains(out.String(), "somebody") {
			t.Error(out.String())
		}
	}
}
