package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fixture struct {
	url, file string
	rec       *recorder
	relay     *httptest.Server
	last      *http.Request // what Dgraph got
	lastBody  []byte
}

func start(t *testing.T, most int, limit int64) *fixture {
	f := &fixture{file: filepath.Join(t.TempDir(), "out.jsonl")}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.last = r
		f.lastBody, _ = io.ReadAll(r.Body)
		w.Header().Set("X-Answer", "kept")
		w.WriteHeader(http.StatusTeapot)
		fmt.Fprintf(w, "answer to %d bytes", len(f.lastBody))
	}))
	t.Cleanup(up.Close)
	u, _ := url.Parse(up.URL + "/api")
	var err error
	if f.rec, err = newRecorder(f.file, most, limit); err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(newRelay(u, f.rec))
	t.Cleanup(relay.Close)
	f.relay, f.url = relay, relay.URL
	return f
}

func (f *fixture) post(t *testing.T, path, body string, header ...string) string {
	r, _ := http.NewRequest(http.MethodPost, f.url+path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for i := 0; i < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusTeapot || resp.Header.Get("X-Answer") != "kept" || string(b) != fmt.Sprintf("answer to %d bytes", len(body)) {
		t.Errorf("answer changed: %d %v %s", resp.StatusCode, resp.Header, b)
	}
	return string(b)
}

func (f *fixture) samples(t *testing.T) (out []Sample, raw string) {
	f.relay.Close() // it waits for the requests
	if err := f.rec.close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(f.file)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l == "" {
			continue
		}
		var s Sample
		if err := json.Unmarshal([]byte(l), &s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out, string(b)
}

func TestRelayPassesEverything(t *testing.T) {
	f := start(t, 5, 1<<20)
	body := `{"query":"query($id: String!) { getTeam(id: $id) { id } }","variables":{"id":"é \"1\"","n":9007199254740993}}`
	f.post(t, "/graphql?x=1", body, "Authorization", "Bearer private-token", "X-Forwarded-For", "10.0.0.1")
	if f.last.URL.String() != "/api/graphql?x=1" || string(f.lastBody) != body || f.last.Header.Get("Authorization") != "Bearer private-token" ||
		f.last.Header.Get("X-Forwarded-For") != "10.0.0.1" {
		t.Errorf("Dgraph got %v %v %s", f.last.URL, f.last.Header, f.lastBody)
	}
	var z bytes.Buffer
	w := gzip.NewWriter(&z)
	_, _ = w.Write([]byte(`{"query":"{ queryTeam { name } }"}`))
	w.Close()
	f.post(t, "/graphql", z.String(), "Content-Encoding", "gzip")
	if !bytes.Equal(f.lastBody, z.Bytes()) {
		t.Error("the gzip body changed")
	}
	f.post(t, "/admin/schema", "type A { id: ID! }")
	f.post(t, "/graphql", "not json")
	l, raw := f.samples(t)
	if len(l) != 2 || l[0].Variables["id"] != `é "1"` || l[1].Query != "{ queryTeam { name } }" || l[0].Status != http.StatusTeapot {
		t.Errorf("samples: %s", raw)
	}
	if !strings.Contains(raw, "9007199254740993") {
		t.Errorf("large integer changed: %s", raw)
	}
	if strings.Contains(raw, "private-token") {
		t.Error("the token is recorded")
	}
	if i, _ := os.Stat(f.file); i.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", i.Mode())
	}
	if s := f.rec.summary(); !strings.Contains(s, "1 not readable") {
		t.Error(s)
	}
}

func TestSamplesPerShape(t *testing.T) {
	f := start(t, 2, 1<<20)
	for i := range 10 {
		f.post(t, "/graphql", fmt.Sprintf(`{"query":"{ q%d: getTeam(id: \"t%d\") { id } }"}`, i, i))
		f.post(t, "/graphql", fmt.Sprintf(`{"query":"mutation($s: P) { x(set: $s) { n } }","variables":{"s":{"a":%d}}}`, i))
	}
	f.post(t, "/graphql", `{"query":"mutation($s: P) { x(set: $s) { n } }","variables":{"s":{"a":1,"b":2}}}`)
	if l, raw := f.samples(t); len(l) != 5 {
		t.Errorf("%d samples: %s", len(l), raw)
	}
	// a new start goes on with the same file
	again, err := newRecorder(f.file, 2, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer again.close()
	if len(again.kept) != 3 {
		t.Errorf("%d shapes", len(again.kept))
	}
}

func TestLimits(t *testing.T) {
	f := start(t, 5, 10)
	f.post(t, "/graphql", `{"query":"{ a }","variables":{"x":"`+strings.Repeat("x", maxBody)+`"}}`)
	f.post(t, "/graphql", `{"query":"{ a }"}`)
	f.post(t, "/graphql", `{"query":"{ b }"}`)
	l, _ := f.samples(t)
	if s := f.rec.summary(); len(l) != 1 || !strings.Contains(s, "1 too large") || !strings.Contains(s, "FILE FULL") {
		t.Errorf("%d samples, %s", len(l), s)
	}
}

// An application that uses DQL cannot move to Kumigraph as it is: the file says so, without what it asks.
func TestDQL(t *testing.T) {
	f := start(t, 1, 1<<20)
	for range 3 {
		f.post(t, "/query?ro=true", `{ q(func: eq(name, "private")) { uid } }`)
	}
	f.post(t, "/mutate", `{"set":[{"name":"private"}]}`)
	l, raw := f.samples(t)
	if len(l) != 2 || l[0].Path != "/query" || l[1].Path != "/mutate" || l[0].Status != http.StatusTeapot || strings.Contains(raw, "private") {
		t.Errorf("samples: %s", raw)
	}
	again, err := newRecorder(f.file, 1, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.kept) != 2 {
		t.Errorf("%d shapes", len(again.kept))
	}
	if err := again.close(); err != nil {
		t.Error(err)
	}
}

func TestNotASampleFile(t *testing.T) {
	name := filepath.Join(t.TempDir(), "notes.txt")
	_ = os.WriteFile(name, []byte("hello\n"), 0o600)
	if _, err := newRecorder(name, 5, 100); err == nil {
		t.Error("it would write in a file of something else")
	}
}

func TestDgraphIsDown(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:1")
	rec, err := newRecorder(filepath.Join(t.TempDir(), "o"), 5, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.close()
	w := httptest.NewRecorder()
	newRelay(u, rec).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/graphql", strings.NewReader("{}")))
	if w.Code != http.StatusBadGateway {
		t.Errorf("status %d", w.Code)
	}
}
