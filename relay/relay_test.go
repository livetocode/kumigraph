package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/server"
)

const input = `type A { code: String! @id n: Int @search tags: [String] next: A @hasInverse(field: previous) previous: A friends: [A] @hasInverse(field: friends) }
type B { name: String }`

// base is a database that can break down.
type base struct {
	*httptest.Server
	server *server.Server
	down   atomic.Bool
	cut    atomic.Bool // it does the work, and the answer is lost
	gets   atomic.Int64
}

func newBase(t *testing.T) *base {
	t.Helper()
	s, err := server.New(input)
	if err != nil {
		t.Fatal(err)
	}
	s.Store.Pool = testdb.Open(t)
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	a, err := server.NewAdmin(s)
	if err != nil {
		t.Fatal(err)
	}
	b, h := &base{server: s}, a.Handler()
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.gets.Add(1)
		if b.down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if b.cut.Load() {
			h.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(b.Close)
	return b
}

type fixture struct {
	a, b *base
	file string
	r    *Relay
	http *httptest.Server
}

func (f *fixture) open(t *testing.T) {
	t.Helper()
	ua, _ := url.Parse(f.a.URL)
	ub, _ := url.Parse(f.b.URL)
	r, err := Open(Config{Bases: map[string]*url.URL{"a": ua, "b": ub}, Active: "a", File: f.file, Timeout: 20 * time.Second, Compare: true, Workers: 4})
	if err != nil {
		t.Fatal(err)
	}
	f.r, f.http = r, httptest.NewServer(r)
	for r.status().Warnings != nil {
		time.Sleep(5 * time.Millisecond)
	}
}

func (f *fixture) close(t *testing.T) {
	t.Helper()
	f.http.Close()
	if err := f.r.Close(); err != nil {
		t.Error(err)
	}
}

func start(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{a: newBase(t), b: newBase(t), file: filepath.Join(t.TempDir(), "relay.db")}
	f.open(t)
	t.Cleanup(func() { f.close(t) })
	return f
}

func post(t *testing.T, url, body string) (int, string) {
	t.Helper()
	kind := "application/graphql"
	if strings.HasPrefix(body, `{"`) {
		kind = "application/json"
	}
	r, err := http.Post(url, kind, strings.NewReader(body))
	if err != nil {
		t.Error(err)
		return 0, ""
	}
	defer func() { _ = r.Body.Close() }()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
	}
	return r.StatusCode, strings.TrimSpace(string(b))
}

func (f *fixture) ask(t *testing.T, q string) string {
	t.Helper()
	_, out := post(t, f.http.URL+"/graphql", q)
	return out
}

func (f *fixture) settle(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); f.r.status().Queue > 0 || f.r.status().Suspects > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("the queue does not get empty: %+v", f.r.status())
		}
	}
}

// askUntil asks q until there are n problems. The comparison is on the side, and it is skipped when a database is slow.
func (f *fixture) askUntil(t *testing.T, q string, n int) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); len(f.problems(t)) < n && time.Now().Before(end); {
		f.ask(t, q)
		for again := time.Now().Add(time.Second); len(f.problems(t)) < n && time.Now().Before(again); {
			time.Sleep(5 * time.Millisecond)
		}
	}
}

// contents reads everything, in a base.
func (b *base) contents(t *testing.T) string {
	t.Helper()
	_, out := post(t, b.URL+"/graphql", `{ queryA(order: {asc: code}) { code n tags next { code } previous { code } friends(order: {asc: code}) { code } } queryB { name } }`)
	a, err := parse([]byte(out))
	if err != nil || a.failed() {
		t.Fatalf("%v %s", err, out)
	}
	raw, err := json.Marshal(sorted(a.Data))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (f *fixture) problems(t *testing.T) []Problem {
	t.Helper()
	l, err := f.r.queue.problems()
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// Clients write the same few nodes at once while the other database breaks down, the relay stops, and the active database
// changes. In the end both databases must have exactly the same data.
func TestBothGetTheSameWrites(t *testing.T) {
	t.Parallel()
	f := start(t)
	codes := strings.Split("abcdefgh", "")
	var clients sync.WaitGroup
	round := func(seed uint64, during func()) {
		for c := range uint64(6) {
			clients.Go(func() {
				r := rand.New(rand.NewPCG(seed, c))
				pick := func() string { return codes[r.IntN(len(codes))] }
				for i := range 40 {
					x, y := pick(), pick()
					var q string
					switch r.IntN(8) {
					case 0, 1:
						q = fmt.Sprintf(`mutation { addA(input: [{code: "%s", n: %d}], upsert: true) { numUids } }`, x, r.IntN(1000))
					case 2:
						q = fmt.Sprintf(`mutation { updateA(input: {filter: {code: {eq: "%s"}}, set: {tags: ["t%d"], n: %d}}) { numUids } }`, x, r.IntN(5), i)
					case 3:
						q = fmt.Sprintf(`mutation { deleteA(filter: {code: {in: ["%s"]}}) { numUids } }`, x)
					case 4:
						q = fmt.Sprintf(`mutation { updateA(input: {filter: {n: {gt: %d}}, set: {n: %d}}) { numUids } }`, r.IntN(1000), r.IntN(1000))
					case 5:
						q = fmt.Sprintf(`mutation { updateA(input: {filter: {code: {eq: "%s"}}, remove: {tags: ["t1", "t2"], friends: [{code: "%s"}]}}) { numUids } }`, x, y)
					case 6:
						q = fmt.Sprintf(`{"query": "mutation($in: [AddAInput!]!) { addA(input: $in, upsert: true) { a { code } } }", "variables": {"in": [{"code": "%s", "next": {"code": "%s"}}]}}`, x, y)
					default:
						q = fmt.Sprintf(`mutation { updateA(input: {filter: {code: {eq: "%s"}}, set: {friends: [{code: "%s"}]}}) { numUids } }`, x, y)
					}
					f.ask(t, q) // some are refused, by both
				}
			})
		}
		during()
		clients.Wait()
		f.settle(t)
		if a, b := f.a.contents(t), f.b.contents(t); a != b {
			t.Fatalf("round %d: different\na %s\nb %s", seed, a, b)
		}
		if l := f.problems(t); len(l) > 0 {
			t.Fatalf("round %d: %+v", seed, l)
		}
	}
	round(1, func() {})
	round(2, func() { // the other one breaks down
		f.b.down.Store(true)
		time.Sleep(300 * time.Millisecond)
		if s := f.r.status(); s.Queue == 0 || s.Reachable {
			t.Errorf("%+v", s)
		}
		f.b.down.Store(false)
	})
	round(3, func() { // the other one becomes the active one, during the writes
		time.Sleep(20 * time.Millisecond)
		if err := f.r.change(t.Context(), "b", false); err != nil {
			t.Error(err)
		}
	})
	// the relay stops with writes in the queue, and starts again
	f.a.down.Store(true)
	for i := range 20 {
		f.ask(t, fmt.Sprintf(`mutation { addA(input: [{code: "late%d"}]) { numUids } }`, i))
	}
	f.close(t)
	f.a.down.Store(false)
	f.open(t)
	if s := f.r.status(); s.Active != "b" {
		t.Errorf("%+v", s)
	}
	round(4, func() {})
	if got := f.a.contents(t); strings.Count(got, `"code":"late`) != 20 {
		t.Error(got)
	}
	if n := f.r.metrics.applied; n == nil {
		t.Error("no metrics")
	}
}

// The answer of the active database is lost: the relay does not know whether the write is done, so it has it done in the
// other one, and says when the nodes differ.
func TestUnknownOutcome(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.a.cut.Store(true)
	code, _ := post(t, f.http.URL+"/graphql", `mutation { addA(input: [{code: "x", n: 1}]) { numUids } }`)
	f.a.cut.Store(false)
	if code != http.StatusBadGateway {
		t.Errorf("status %d", code)
	}
	f.settle(t)
	if a, b := f.a.contents(t), f.b.contents(t); a != b || !strings.Contains(a, `"x"`) {
		t.Errorf("%s\n%s", a, b)
	}
	// it did nothing, and is still down when the other one has the write
	f.a.down.Store(true)
	f.ask(t, `mutation { addA(input: [{code: "z"}]) { numUids } }`)
	for f.r.status().Queue > 0 {
		time.Sleep(time.Millisecond)
	}
	f.close(t) // the relay remembers the node that it could not compare
	f.a.down.Store(false)
	f.open(t)
	f.settle(t)
	if l := f.problems(t); len(l) != 1 || l[0].Kind != "different" || !strings.Contains(l[0].Detail, "A z") {
		t.Errorf("%+v", l)
	}
	f.ask(t, `mutation { addA(input: [{code: "z"}], upsert: true) { numUids } }`)
	f.settle(t)
	if err := f.r.queue.empty(problemBucket); err != nil {
		t.Fatal(err)
	}
	// nothing reached the active one
	f.a.Close()
	if code, _ := post(t, f.http.URL+"/graphql", `mutation { addA(input: [{code: "y"}]) { numUids } }`); code != http.StatusBadGateway {
		t.Errorf("status %d", code)
	}
	f.settle(t)
	if b := f.b.contents(t); strings.Contains(b, `"y"`) {
		t.Error(b)
	}
	// the other one still has everything: it takes over
	if err := f.r.change(t.Context(), "b", false); err != nil {
		t.Fatal(err)
	}
	if out := f.ask(t, `{ queryA { code } }`); out != `{"data":{"queryA":[{"code":"x"},{"code":"z"}]}}` {
		t.Error(out)
	}
}

func (b *base) sql(t *testing.T, sql string) {
	t.Helper()
	if _, err := b.server.Store.Pool.Exec(t.Context(), sql); err != nil {
		t.Fatal(err)
	}
}

const failing = `CREATE FUNCTION fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %s; RETURN NULL; END $$;
	CREATE CONSTRAINT TRIGGER fail AFTER INSERT ON "%s" DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail()`

// PostgreSQL has no room left, and Kumigraph answers with an error: the write stays in the queue until it is done.
func TestOtherWithoutRoom(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.b.sql(t, fmt.Sprintf(failing, `RAISE EXCEPTION 'full' USING ERRCODE = '53100'`, "A"))
	if out := f.ask(t, `mutation { addA(input: [{code: "x"}]) { numUids } }`); out != `{"data":{"addA":{"numUids":1}}}` {
		t.Error(out)
	}
	time.Sleep(300 * time.Millisecond)
	if s := f.r.status(); s.Queue != 1 || s.Reachable {
		t.Errorf("%+v", s)
	}
	f.b.sql(t, `DROP TRIGGER fail ON "A"`)
	f.settle(t)
	if a, b := f.a.contents(t), f.b.contents(t); a != b {
		t.Errorf("%s\n%s", a, b)
	}
	if l := f.problems(t); len(l) > 0 {
		t.Errorf("%+v", l)
	}
}

// The disk of the relay was full just after the active database did a write: it is copied once there is room.
func TestQueueWithoutRoom(t *testing.T) {
	t.Parallel()
	f := start(t)
	body := `mutation { addA(input: [{code: "x", n: 1}]) { numUids } }`
	post(t, f.a.URL+"/graphql", body)
	e := &Entry{Path: "/graphql", Header: http.Header{"Content-Type": {"application/graphql"}}, Body: []byte(body), Keys: []string{"x"}}
	if err := f.r.queue.intend(e); err != nil {
		t.Fatal(err)
	}
	f.r.count(e, 1)
	f.r.commitLater(t.Context(), e, errors.New("no space left on device"))
	f.settle(t)
	if a, b := f.a.contents(t), f.b.contents(t); a != b || !strings.Contains(b, `"x"`) {
		t.Errorf("%s\n%s", a, b)
	}
}

// What nobody can compare is said: a node without an @id, when an answer was lost.
func TestDoubtWithoutID(t *testing.T) {
	t.Parallel()
	f := start(t)
	add := `mutation { addB(input: [{name: "x"}]) { numUids } }`
	kinds := func() (out []string) {
		f.settle(t)
		for _, p := range f.problems(t) {
			out = append(out, p.Kind)
		}
		return out
	}
	f.ask(t, add)
	if l := kinds(); len(l) > 0 {
		t.Error(l)
	}
	// the active one loses PostgreSQL during the commit
	f.a.sql(t, fmt.Sprintf(failing, `PERFORM pg_terminate_backend(pg_backend_pid())`, "B"))
	if out := f.ask(t, add); !strings.Contains(out, "may be done or not") {
		t.Error(out)
	}
	f.a.sql(t, `DROP TRIGGER fail ON "B"`)
	if l := kinds(); !slices.Equal(l, []string{"unknown"}) {
		t.Error(l)
	}
	// the other one does it, and its answer is lost
	f.b.cut.Store(true)
	f.ask(t, add)
	for f.r.status().Reachable {
		time.Sleep(time.Millisecond)
	}
	f.b.cut.Store(false)
	if l := kinds(); !slices.Equal(l, []string{"twice", "unknown"}) {
		t.Error(l)
	}
}

// Differences are found: in the nodes of a write, in the answers, and in what each database accepts.
func TestFindsDifferences(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.ask(t, `mutation { addA(input: [{code: "x", n: 1}, {code: "y", n: 2}]) { numUids } }`)
	f.settle(t)
	post(t, f.b.URL+"/graphql", `mutation { updateA(input: {filter: {code: {eq: "x"}}, set: {tags: ["wrong"]}}) { numUids } }`)
	f.ask(t, `mutation { updateA(input: {filter: {code: {eq: "x"}}, set: {n: 5}}) { numUids } }`)
	f.settle(t)
	if l := f.problems(t); len(l) != 1 || l[0].Kind != "different" || !strings.Contains(l[0].Detail, "A x, in a and in b: .node[0].tags has 0 and 1 elements") {
		t.Fatalf("%+v", l)
	}
	if err := f.r.change(t.Context(), "b", false); err == nil || !strings.Contains(err.Error(), "1 problems") {
		t.Error(err)
	}
	f.askUntil(t, `{ queryA(order: {asc: code}) { tags } }`, 2)
	if l := f.problems(t); len(l) < 2 || l[0].Kind != "answer" {
		t.Errorf("%+v", l)
	}
	post(t, f.b.URL+"/graphql", `mutation { addA(input: [{code: "only"}]) { numUids } }`)
	f.ask(t, `mutation { addA(input: [{code: "only", n: 3}]) { numUids } }`)
	f.settle(t)
	var kinds []string // the refusal, and the node that differs because of it
	for _, p := range f.problems(t)[:2] {
		if kinds = append(kinds, p.Kind); !strings.Contains(p.Query, "only") {
			t.Errorf("%+v", p)
		}
	}
	if slices.Sort(kinds); !slices.Equal(kinds, []string{"different", "refused"}) {
		t.Errorf("%v", kinds)
	}
	if err := f.r.change(t.Context(), "b", true); err != nil {
		t.Error(err)
	}
}

// A page may differ, but not when a database refuses the query.
func TestRefusedPage(t *testing.T) {
	t.Parallel()
	f := start(t)
	post(t, f.b.URL+"/admin/schema", `type A { code: String! @id }`)
	f.askUntil(t, `{ queryA(first: 1) { n } }`, 1)
	if l := f.problems(t); len(l) == 0 || l[0].Kind != "answer" || !strings.HasPrefix(l[0].Detail, oneError) {
		t.Errorf("%+v", l)
	}
}

func TestSchemaGoesToBoth(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.ask(t, `mutation { addA(input: [{code: "x", n: 1}]) { numUids } }`)
	more := input + ` type C { code: String! @id }`
	if _, out := post(t, f.http.URL+"/admin/schema", more); !strings.Contains(out, "Success") {
		t.Fatal(out)
	}
	if out := f.ask(t, `mutation { addC(input: [{code: "c"}]) { numUids } }`); out != `{"data":{"addC":{"numUids":1}}}` {
		t.Error(out)
	}
	b, err := json.Marshal(map[string]any{"query": `mutation($s: String!) { updateGQLSchema(input: {set: {schema: $s}}) { gqlSchema { id } } }`, "variables": map[string]any{"s": more + ` type D { code: String! @id }`}})
	if err != nil {
		t.Fatal(err)
	}
	if _, out := post(t, f.http.URL+"/admin", string(b)); !strings.Contains(out, `"id":"0x3"`) {
		t.Error(out)
	}
	post(t, f.http.URL+"/admin/schema", `type A {`) // refused by the active one, not sent to the other
	post(t, f.http.URL+"/alter", `{"drop_attr": "A.n"}`)
	f.settle(t)
	if out := f.a.contents(t); out != f.b.contents(t) || strings.Contains(out, `"n":1`) {
		t.Error(out)
	}
	if _, out := post(t, f.b.URL+"/graphql", `{ queryC { code } queryD { code } }`); out != `{"data":{"queryC":[{"code":"c"}],"queryD":[]}}` {
		t.Error(out)
	}
	if code, _ := post(t, f.http.URL+"/mutate?commitNow=true", `{ set { _:a <x> "y" . } }`); code != http.StatusNotImplemented {
		t.Errorf("a write in DQL: %d", code)
	}
	if l := f.problems(t); len(l) != 0 {
		t.Errorf("%+v", l)
	}
}

// The way to fill the other database: the writes wait during the export and the import.
func TestPauseForAnImport(t *testing.T) {
	t.Parallel()
	f := start(t)
	control := func(action string) string {
		_, out := post(t, f.http.URL+"/relay/"+action, "")
		return out
	}
	if out := control("clear-queue"); !strings.Contains(out, "pause the copy first") {
		t.Error(out)
	}
	control("pause")
	f.ask(t, `mutation { addA(input: [{code: "before"}]) { numUids } }`)
	control("clear-queue")
	f.ask(t, `mutation { addA(input: [{code: "during"}]) { numUids } }`)
	if out := control("switch?to=b"); !strings.Contains(out, "does not have the last 1 writes") {
		t.Error(out)
	}
	if n := f.b.gets.Load(); f.b.contents(t) != `{"queryA":[],"queryB":[]}` {
		t.Errorf("%d requests", n)
	}
	// the import has both: the second one is written again, and refused, but the node is the same
	post(t, f.b.URL+"/graphql", `mutation { addA(input: [{code: "before"}, {code: "during"}]) { numUids } }`)
	control("resume")
	f.settle(t)
	if a, b := f.a.contents(t), f.b.contents(t); a != b {
		t.Errorf("%s\n%s", a, b)
	}
	if l := f.problems(t); len(l) != 0 {
		t.Errorf("%+v", l)
	}
	if out := control("switch?to=b"); !strings.Contains(out, `"active": "b"`) {
		t.Error(out)
	}
	r, err := http.Get(f.http.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Body.Close() }()
	var m bytes.Buffer
	if _, err := m.ReadFrom(r.Body); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`kumigraph_relay_active{database="b"} 1`, `kumigraph_relay_queue_entries 0`, `kumigraph_relay_problems 0`, `kumigraph_build_info{`, `kumigraph_relay_writes_total{result="same"} 1`} {
		if !strings.Contains(m.String(), want) {
			t.Errorf("no %s", want)
		}
	}
}

// A pause while the other database is broken must not hold the writes, nor change their order.
func TestPauseWhileBroken(t *testing.T) {
	t.Parallel()
	f := start(t)
	f.b.down.Store(true)
	for i := range 10 {
		f.ask(t, fmt.Sprintf(`mutation { addA(input: [{code: "x", n: %d}], upsert: true) { numUids } }`, i))
	}
	if err := f.r.pause(true); err != nil {
		t.Fatal(err)
	}
	if err := f.r.pause(false); err != nil {
		t.Fatal(err)
	}
	f.b.down.Store(false)
	f.settle(t)
	if a, b := f.a.contents(t), f.b.contents(t); a != b || !strings.Contains(a, `"n":9`) {
		t.Errorf("%s\n%s", a, b)
	}
	f.b.down.Store(true)
	f.ask(t, `mutation { addA(input: [{code: "y"}]) { numUids } }`)
	if err := f.r.pause(true); err != nil {
		t.Fatal(err)
	}
	cleared := make(chan error, 1)
	go func() { cleared <- f.r.clear() }()
	select {
	case err := <-cleared:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the queue cannot be cleared")
	}
	if n := f.r.status().Queue; n != 0 {
		t.Errorf("%d writes left", n)
	}
	if out := f.ask(t, `mutation { addA(input: [{code: "z"}]) { numUids } }`); out != `{"data":{"addA":{"numUids":1}}}` {
		t.Error(out)
	}
}

func TestFreePage(t *testing.T) {
	t.Parallel()
	s, err := server.New(input)
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{compiled: s}
	for q, want := range map[string]bool{
		`{ queryA { code } }`:                                                                                                                 false,
		`{ queryA(first: 2) { code } }`:                                                                                                       true,
		`{ queryA(first: 2, order: {asc: n}) { code } }`:                                                                                      true,
		`{ queryA(first: 2, order: {asc: n, then: {desc: code}}) { code } }`:                                                                  false,
		`query($o: AOrder) { queryA(first: 2, order: $o) { code } }`:                                                                          false,
		`{ queryA { ...f } } fragment f on A { friends(offset: 1) { code } }`:                                                                 true,
		`{"query": "{ queryA { ... on A { friends(first: 1) { code } } } }"}`:                                                                 true,
		`{"query": "{ queryA(order: {asc: code}, first: 1) { code } }", "x": "{"}`:                                                            false,
		`{"query": "query($o: AOrder) { queryA(first: 2, order: $o) { code } }", "variables": {"o": {"desc": "n"}}}`:                          true,
		`{"query": "query($o: AOrder) { queryA(first: 2, order: $o) { code } }", "variables": {"o": {"desc": "n", "then": {"asc": "code"}}}}`: false,
		`{"query": "query($f: String) { queryA(first: 2, order: {asc: $f}) { code } }", "variables": {"f": "code"}}`:                          false,
		`{ queryA(`: false,
	} {
		if got := r.freePage([]byte(q)); got != want {
			t.Errorf("%s: %v", q, got)
		}
	}
}

func TestLocks(t *testing.T) {
	t.Parallel()
	l := newLocks()
	var mu sync.Mutex
	var order []string
	var running sync.WaitGroup
	do := func(name string, keys []string, all bool) {
		wait, release := l.take(keys, all)
		running.Go(func() {
			defer release()
			wait()
			time.Sleep(time.Millisecond)
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
		})
	}
	for i := range 20 {
		do(fmt.Sprint(i), []string{"x", fmt.Sprint(i)}, i%7 == 3)
	}
	running.Wait()
	if !slices.IsSortedFunc(order, func(a, b string) int { return len(a)*100 + strings.Compare(a, b) - len(b)*100 }) {
		t.Errorf("%v", order)
	}
	if len(l.last)+len(l.open) > 0 || l.all != nil {
		t.Error("the locks are not given back")
	}
}

// The relay parses the requests too: none of them may end it.
func TestRefusesTooDeep(t *testing.T) {
	t.Parallel()
	f := start(t)
	if out := f.ask(t, strings.Repeat(`{a(x:"}")`, 600)); !strings.Contains(out, "500 levels") {
		t.Error(out)
	}
}

func TestSuspectsAreBounded(t *testing.T) {
	t.Parallel()
	q, err := openQueue(filepath.Join(t.TempDir(), "relay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = q.db.Close() }()
	q.db.NoSync = true // thousands of them, one by one
	r := &Relay{suspects: map[Node]*suspect{}, queue: q}
	e := &Entry{Body: make([]byte, 1<<20)}
	for i := range maxSuspects {
		if !r.suspect(Node{Type: "A", Value: fmt.Sprint(i)}, e) {
			t.Fatal(i)
		}
	}
	if r.suspect(Node{Type: "A", Value: "more"}, e) || !r.suspect(Node{Type: "A", Value: "1"}, e) {
		t.Error("the limit is not kept")
	}
	if n := cap(r.suspects[Node{Type: "A", Value: "1"}].entry.Body); n > 2*maxShown {
		t.Errorf("%d bytes are kept", n)
	}
}

// What is too large to compare is skipped, and still answered.
func TestLargeAnswer(t *testing.T) {
	t.Parallel()
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, 2000)) }))
	defer big.Close()
	u, _ := url.Parse(big.URL)
	r := &Relay{Config: Config{Bases: map[string]*url.URL{"a": u}}, client: big.Client()}
	if a, err := r.send(t.Context(), "a", &Entry{Path: "/", Header: http.Header{}}, 0); err != nil || len(a.body) != 2000 {
		t.Error(err)
	}
	if _, err := r.send(t.Context(), "a", &Entry{Path: "/", Header: http.Header{}}, 1999); err == nil {
		t.Error("a large answer is compared")
	}
}

// The subscriptions go to the active database, and their clients come back to the other one after a switch.
func TestSubscriptions(t *testing.T) {
	f := start(t)
	const watched = input + "\ntype C @withSubscription { code: String! @id }"
	if code, answer := post(t, f.http.URL+"/admin/schema", watched); code != http.StatusOK || strings.Contains(answer, "errors") {
		t.Fatal(code, answer)
	}
	subscribe := func() (*websocket.Conn, func(want string)) {
		t.Helper()
		c, _, err := websocket.Dial(t.Context(), f.http.URL+"/graphql", &websocket.DialOptions{Subprotocols: []string{"graphql-transport-ws"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		hear := func(want string) {
			t.Helper()
			ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
			defer stop()
			if _, b, err := c.Read(ctx); err != nil || !strings.Contains(string(b), want) {
				t.Fatalf("%s %v, want %s", b, err, want)
			}
		}
		for _, text := range []string{`{"type":"connection_init"}`, `{"id":"1","type":"subscribe","payload":{"query":"subscription { queryC { code } }"}}`} {
			if err := c.Write(t.Context(), websocket.MessageText, []byte(text)); err != nil {
				t.Fatal(err)
			}
		}
		hear("connection_ack")
		return c, hear
	}
	c, hear := subscribe()
	hear(`{"data":{"queryC":[]}}`)
	post(t, f.http.URL+"/graphql", `mutation { addC(input: [{code: "x"}]) { numUids } }`)
	hear(`{"data":{"queryC":[{"code":"x"}]}}`)
	if code, answer := post(t, f.http.URL+"/relay/switch?to=b", ""); code != http.StatusOK {
		t.Fatal(code, answer)
	}
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	if _, b, err := c.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatalf("the connection with the old active database goes on: %s %v", b, err)
	}
	_, hear = subscribe()
	hear(`{"data":{"queryC":[{"code":"x"}]}}`)
	post(t, f.b.URL+"/graphql", `mutation { addC(input: [{code: "y"}]) { numUids } }`)
	hear(`{"code":"y"}`)
}

// The same name follows a request in the answer, in both databases and in the problem; the log has no value.
func TestRequestID(t *testing.T) {
	f := start(t)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	post(t, f.b.URL+"/graphql", `mutation { addA(input: [{code: "secret", n: 7}]) { numUids } }`) // only there
	h := logs.Named(f.r)
	r := httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader(`mutation { addA(input: [{code: "secret"}]) { numUids } }`))
	r.Header.Set("Content-Type", "application/graphql")
	r.Header.Set(logs.Header, "my-name")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if got := w.Header().Values(logs.Header); len(got) != 1 || got[0] != "my-name" {
		t.Error(got)
	}
	f.settle(t)
	l := f.problems(t)
	if len(l) == 0 || slices.ContainsFunc(l, func(p Problem) bool { return p.RequestID != "my-name" || !strings.Contains(p.Detail, "secret") }) {
		t.Errorf("%+v", l)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil)) // through the proxy
	if got := w.Header().Values(logs.Header); len(got) != 1 || got[0] == "" {
		t.Error(got)
	}
	log.SetOutput(os.Stderr) // the relay goes on
	if l := logged.String(); !strings.Contains(l, "a problem") || strings.Contains(l, "secret") {
		t.Errorf("log: %s", l)
	}
}

// A database, or a proxy before it, may give a name of its own to the request: the client gets the one of the log.
func TestRequestIDOfTheDatabase(t *testing.T) {
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(logs.Header, "of-the-database")
		w.Header().Set("X-Other", "stays")
	}))
	defer base.Close()
	u, err := url.Parse(base.URL)
	if err != nil {
		t.Fatal(err)
	}
	r := &Relay{Bases: map[string]*url.URL{"a": u}, client: http.DefaultClient}
	a, err := r.send(t.Context(), "a", &Entry{Path: "/", Header: http.Header{}}, 0)
	if err != nil || a.header.Get(logs.Header) != "" || a.header.Get("X-Other") != "stays" {
		t.Error(a, err)
	}
}
