package logs

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestQuery(t *testing.T) {
	for q, want := range map[string]string{
		`{ queryA(filter: {mail: {eq: "ann@x.org"}, n: {gt: -12.5e3}}, first: 10, offset: 20) { n1 } }`:             `{ queryA(filter: {mail: {eq: …}, n: {gt: …}}, first: 10, offset: 20) { n1 } }`,
		"query($a: Int = 5, $on: Boolean = true) {\n\n  # Ann, 555-1234\n  getA(id: $a) { x @include(if: $on) } }":  `query($a: Int = …, $on: Boolean = true) { getA(id: $a) { x @include(if: $on) } }`,
		`mutation { addA(input: [{first: 42, s: """a "b" \""" secret""", t: "\"secret\\", k: OPEN}]) { numUids } }`: `mutation { addA(input: [{first: …, s: …, t: …, k: OPEN}]) { numUids } }`,
		`{ a(ids: ["0x1", "é"]) { r(first: 3) { x } } b(first: -2) { x } }`:                                         `{ a(ids: […, …]) { r(first: 3) { x } } b(first: -2) { x } }`,
		`{ queryA(filter: {ok: true, s: {eq: OPEN}, has: [mail]}, order: {asc: n}) { n } }`:                         `{ queryA(filter: {ok: true, s: {eq: OPEN}, has: [mail]}, order: {asc: n}) { n } }`,
		`{ a(s: "secret }`:   `{ a(s: …`,
		`{ a(s: """secret "`: `{ a(s: …`,
		`{ a(s: "secret\`:    `{ a(s: …`,
		``:                   ``,
	} {
		if got := Query(q); strings.Join(strings.Fields(got), " ") != want {
			t.Errorf("%s\ngives %s\nwant  %s", q, got, want)
		}
	}
	for _, q := range []string{"{" + strings.Repeat(" a", 1<<20), "{ " + strings.Repeat("a", 1<<20) + ": b }", "{" + strings.Repeat(" a", longest/2-5) + strings.Repeat("b", 1<<20)} { // many names, and a long one
		if got := Query(q); len(got) > longest+10 {
			t.Errorf("%d bytes", len(got))
		}
	}
}

func TestNamed(t *testing.T) {
	var out bytes.Buffer
	h, err := Handler(&out, "json", "info")
	if err != nil {
		t.Fatal(err)
	}
	l := slog.New(h).With("a", 1)
	server := Named(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		l.DebugContext(r.Context(), "too low")
		l.InfoContext(r.Context(), "two\nlines", "forwarded", r.Header.Get(Header))
	}))
	for name, kept := range map[string]bool{"abc-1": true, "": false, "a b": false, "a\nlevel=ERROR": false, "é": false, strings.Repeat("a", 129): false} {
		out.Reset()
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set(Header, name)
		w := httptest.NewRecorder()
		server.ServeHTTP(w, r)
		var line struct {
			Level, Msg, Forwarded string
			ID                    string `json:"request_id"`
		}
		if err := json.Unmarshal(out.Bytes(), &line); err != nil {
			t.Fatal(err, out.String()) // also when there are two lines
		}
		got := w.Header().Get(Header)
		if (got == name) != kept || got == "" || line.ID != got || line.Forwarded != got || line.Level != "INFO" || line.Msg != "two\nlines" {
			t.Errorf("%q: %q %+v", name, got, line)
		}
	}
}

func TestOptions(t *testing.T) {
	for _, o := range [][2]string{{"xml", "info"}, {"json", "loud"}} {
		if _, err := Handler(nil, o[0], o[1]); err == nil {
			t.Error(o)
		}
	}
}
