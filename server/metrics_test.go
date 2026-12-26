package server

import (
	"bytes"
	"encoding/json"
	"log"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestMetrics(t *testing.T) {
	a := admin(t, `type A { name: String! @id n: Int @search }`)
	a.Slow = time.Nanosecond
	var logged bytes.Buffer
	log.SetOutput(&logged) // where slog writes by default
	slog.SetLogLoggerLevel(slog.LevelDebug)
	defer slog.SetLogLoggerLevel(slog.LevelInfo)
	defer log.SetOutput(os.Stderr)
	post := func(q string) { call{method: "POST", path: "/graphql", body: q}.do(t, a) }
	post(`mutation { addA(input: [{name: "hidden-in-sql"}]) { numUids } }`)
	post(`{ queryA(filter: {n: {eq: 1}}) { name } x: aggregateA { count } y: aggregateA { count } }`)
	post(`{ nothing }`)
	post(`mutation { addA(input: [{name: "hidden-in-sql"}]) { numUids } }`)
	if err := a.Store.ReadSizes(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, out := call{method: "GET", path: "/metrics", from: "10.0.0.1"}.do(t, a)
	for _, want := range []string{
		`kumigraph_requests_total{kind="mutation",result="ok"} 1`, `kumigraph_requests_total{kind="mutation",result="error"} 1`,
		`kumigraph_requests_total{kind="query",result="ok"} 1`, `kumigraph_requests_total{kind="invalid",result="error"} 1`,
		`kumigraph_operations_total{operation="aggregateA",result="ok"} 2`, `kumigraph_operations_total{operation="addA",result="error"} 1`,
		`kumigraph_request_duration_seconds_count{kind="query"} 1`, `kumigraph_postgres_up 1`, `kumigraph_schema_version 1`,
		`kumigraph_slow_requests_total 4`, `kumigraph_nodes{type="A"}`, `kumigraph_requests_in_flight 0`, `kumigraph_pool_connections{state="max"}`,
	} {
		if !strings.Contains(out, want+"\n") && !strings.Contains(out, want+" ") {
			t.Errorf("no %s", want)
		}
	}
	var slow []string
	for _, line := range strings.Split(logged.String(), "\n") {
		if strings.Contains(line, "slow request") {
			slow = append(slow, line)
			if strings.Contains(line, "hidden-in-sql") {
				t.Errorf("the log has a value: %s", line)
			}
		}
	}
	for i, want := range []string{"kind=mutation operations=addA ", `operations="queryA aggregateA aggregateA"`, "kind=invalid", `graphql="mutation { addA(input: [{name: …}]) { numUids } }"`} {
		if len(slow) != 4 || !strings.Contains(slow[i], want) || i == 0 && !strings.Contains(slow[i], "longest_sql=") {
			t.Errorf("no %s in %q", want, slow)
		}
	}
	if l := logged.String(); strings.Count(l, "DEBUG request with an error") != 2 || !strings.Contains(l, `Cannot query field`) {
		t.Errorf("log: %s", l)
	}
	a.Store.Pool.Close()
	if _, out := (call{method: "GET", path: "/metrics"}).do(t, a); !strings.Contains(out, "kumigraph_postgres_up 0") {
		t.Error("PostgreSQL is still up")
	}
}

func TestExplain(t *testing.T) {
	a := admin(t, `type A { name: String! @id n: Int @search }`)
	a.Token = "secret"
	send := func(q, mode, token string) string {
		r := httptest.NewRequest("POST", "/graphql", strings.NewReader(q))
		r.Header.Set("Content-Type", "application/graphql")
		r.Header.Set(explainHeader, mode)
		r.Header.Set("X-Dgraph-AuthToken", token)
		r.RemoteAddr = "127.0.0.1:1"
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w.Body.String()
	}
	add := `mutation { addA(input: [{name: "a", n: 7}]) { numUids } }`
	if out := send(add, "analyze", ""); !strings.Contains(out, "Invalid X-Dgraph-AuthToken") {
		t.Error(out)
	}
	if out := send(add, "analyze", "secret"); !strings.Contains(out, `"addA":{"numUids":1}`) || !strings.Contains(out, "INSERT INTO") {
		t.Error(out)
	}
	for mode, want := range map[string]string{"plan": "cost=", "analyze": "actual time="} {
		var answer struct {
			Data       json.RawMessage
			Extensions struct{ Explain explained }
		}
		if err := json.Unmarshal([]byte(send(`{ queryA(filter: {n: {eq: 7}}) { name } }`, mode, "secret")), &answer); err != nil {
			t.Fatal(err)
		}
		e := answer.Extensions.Explain
		if string(answer.Data) != `{"queryA":[{"name":"a"}]}` || len(e.Statements) != 1 || !strings.Contains(e.Statements[0].Plan, want) || len(e.Statements[0].Args) == 0 {
			t.Errorf("%s: %+v", mode, answer)
		}
	}
	// the request was not run twice, and an ordinary one says nothing
	if out := must(t, a.Server, `{ aggregateA { count } }`); out != `{"data":{"aggregateA":{"count":1}}}` {
		t.Error(out)
	}
}
