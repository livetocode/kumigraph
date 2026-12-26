package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

func TestTooDeep(t *testing.T) {
	for query, want := range map[string]bool{
		strings.Repeat("{a", 500) + strings.Repeat("}", 500):               false,
		strings.Repeat("{a", 501):                                          true,
		strings.Repeat("{a}", 5000):                                        false,
		strings.Repeat("[", 3_000_000):                                     true,
		"# " + strings.Repeat("}", 600) + "\n" + strings.Repeat("{a", 501): true,
		strings.Repeat("}", 600) + strings.Repeat("{a", 501):               true,
		strings.Repeat(`{a(x:"}")`, 501):                                   true,
		strings.Repeat(`{a(x:"""}\"""}""")`, 501):                          true,
		strings.Repeat("{a#}\n", 501):                                      true,
		`{a(x:"` + strings.Repeat("{", 5000) + `")}`:                       false,
	} {
		if got := TooDeep(query); got != want {
			t.Errorf("%.20s... (%d bytes): %v, want %v", query, len(query), got, want)
		}
	}
}

func TestLargeRequest(t *testing.T) {
	body := `{"query":"` + strings.Repeat(" ", 3<<20) + `{ __typename }"}`
	var small bytes.Buffer // a few KB that hold 3 MB
	z := gzip.NewWriter(&small)
	_, _ = z.Write([]byte(body))
	_ = z.Close()
	for _, tc := range []struct {
		body, encoding string
		max            int64
		fails          bool
	}{{body, "", 4 << 20, false}, {body, "", 2 << 20, true}, {small.String(), "gzip", 4 << 20, false}, {small.String(), "gzip", 2 << 20, true}, {body, "", 0, false}} {
		r := httptest.NewRequest("POST", "/graphql", strings.NewReader(tc.body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Content-Encoding", tc.encoding)
		_, err := ReadRequest(r, tc.max)
		if (err != nil) != tc.fails || err != nil && !strings.Contains(err.Error(), "larger than 2 MB") {
			t.Errorf("%q max %d: %v", tc.encoding, tc.max, err)
		}
	}
}

func TestLimits(t *testing.T) {
	ctx, db := context.Background(), testdb.New(t)
	s, err := New(zoo)
	if err != nil {
		t.Fatal(err)
	}
	if s.Store.Pool, err = postgres.Open(ctx, db); err != nil {
		t.Fatal(err)
	}
	defer s.Store.Pool.Close()
	if err := s.Store.Create(ctx); err != nil {
		t.Fatal(err)
	}
	ask := func(q string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/graphql", strings.NewReader(q))
		r.Header.Set("Content-Type", "application/graphql")
		s.ServeHTTP(w, r)
		return w.Body.String()
	}
	want := func(q, text string) {
		t.Helper()
		if got := ask(q); !strings.Contains(got, text) {
			t.Errorf("%.80s\n got %.300s\nwant %s", q, got, text)
		}
	}
	dogs := strings.Repeat(`{name: "`+strings.Repeat("x", 1000)+`"},`, 200)
	want(`mutation { addOwner(input: [{login: "ann", dogs: [`+dogs+`]}]) { numUids } }`, `"numUids":201`)
	if _, err := s.Store.Pool.Exec(ctx, "ANALYZE"); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.ReadSizes(ctx); err != nil {
		t.Fatal(err)
	}

	loop := `{ queryOwner { dogs { owner { dogs { owner { dogs { id } } } } } } }` // 200 * 200 * 200
	want(loop, "ask for fewer levels")
	want(strings.ReplaceAll(loop, "dogs {", "dogs(first: 2) {"), `"dogs":[{"owner"`)

	all := `{ queryDog { name } }`
	want(all, `{"data":{"queryDog":[{"name":"xxx`)
	s.Store.Limits.Answer = 100 << 10
	want(all, "the answer is larger")
	want(`{ a: queryDog(first: 60) { name } b: queryDog(first: 60) { name } }`, "the answer is larger") // together
	want(`{ queryDog(first: 60) { name } }`, `{"data":`)                                                // the room is given back
	s.Store.Limits.Answer, s.Store.Limits.Answers = 0, 100<<10
	want(all, "the server is busy")
	want(`{ queryDog(first: 60) { name } }`, `{"data":`)
	s.Store.Limits.Answers = 0

	s.Timeout = time.Nanosecond
	want(all, "deadline")
	s.Timeout = time.Minute

	// a lost connection is not seen by the client, for a read or for a write
	for range 5 {
		admin, err := pgxpool.New(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		_, err = admin.Exec(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid()")
		admin.Close()
		if err != nil {
			t.Fatal(err)
		}
		want(`{ queryOwner { login } }`, `{"data":{"queryOwner":[{"login":"ann"}]}}`)
		want(`mutation { updateOwner(input: {filter: {login: {eq: "ann"}}, set: {name: "Ann"}}) { numUids } }`, `"numUids":1`)
	}
}

// The texts of a schema hold queries.
func TestSchemaTooDeep(t *testing.T) {
	deep := strings.Repeat("{a", 600)
	for _, input := range []string{`type A { n: ` + strings.Repeat("[", 600), `type A @auth(query: {rule: """query ` + deep + `"""}) { n: String }`} {
		if _, err := New(input); err == nil || !strings.Contains(err.Error(), "500 levels") {
			t.Errorf("%.40s: %v", input, err)
		}
	}
}

// A request that starts again does not pay for what it threw away.
func TestAnswerStartsAgain(t *testing.T) {
	s := open(t, `type A { n: String! @id }`)
	must(t, s, `mutation { addA(input: [{n: "`+strings.Repeat("x", 1000)+`"}]) { numUids } }`)
	s.Store.Limits.Answer = 1500
	ctx, done := s.Store.Track(t.Context())
	defer done()
	ask := func() int { return len(s.Do(ctx, &schema.Request{Query: `{ queryA { n } }`}).Errors) }
	if ask() != 0 || ask() == 0 {
		t.Error("the two answers together are not refused")
	}
	postgres.Again(ctx)
	if ask() != 0 {
		t.Error("the room is not given back")
	}
}

func TestPersistedIsBounded(t *testing.T) {
	var p Persisted
	send := func(q string) error {
		sum := sha256.Sum256([]byte(q))
		req := &schema.Request{Query: q}
		req.Extensions.PersistedQuery.Sha256Hash = hex.EncodeToString(sum[:])
		if err := p.Find(req); err != nil {
			return err
		}
		req.Query = ""
		return p.Find(req)
	}
	if err := send("{ a }"); err != nil {
		t.Error(err)
	}
	if err := send(strings.Repeat(" ", maxPersistedOne+1)); err == nil || p.bytes > 100 {
		t.Errorf("a huge query is kept: %v", err)
	}
}
