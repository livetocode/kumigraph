package server

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/livetocode/kumigraph/identity"
	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/internal/testoidc"
)

const (
	userKey  = "a-key-of-32-characters-for-a-user"
	adminKey = "a-key-of-32-characters-for-an-admin"
)

func identified(t *testing.T, more string) (*identity.Checker, *testoidc.Provider) {
	t.Helper()
	p := testoidc.New(t)
	c, err := identity.Read([]byte(more+`
oidc: [{issuer: `+p.URL+`, audiences: [kumigraph], superadmin: {claim: roles, value: Super}}]
apiKeys: [{id: user, keyEnv: USER}, {id: admin, keyEnv: ADMIN}]
admins: [admin, u2]`), "the-admin-token", func(name string) string {
		return map[string]string{"USER": userKey, "ADMIN": adminKey}[name]
	})
	if err != nil {
		t.Fatal(err)
	}
	return c, p
}

// Every address of the server, for nobody, for a user and for an admin.
func TestWhoMayAsk(t *testing.T) {
	const input = `type A { n: String! @id }`
	a := admin(t, input)
	var p *testoidc.Provider
	a.Auth, p = identified(t, "")
	a.AnyAddress = true
	send := func(method, path, body, from string, h map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/graphql")
		r.RemoteAddr = from + ":1234"
		for name, v := range h {
			r.Header.Set(name, v)
		}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		return w
	}
	key := func(k string) map[string]string { return map[string]string{"X-API-Key": k} }
	bearer := func(claims map[string]any) map[string]string {
		return map[string]string{"Authorization": "Bearer " + p.Token(t, claims)}
	}
	nobody := []map[string]string{nil, key("wrong"), {"Authorization": "Bearer x"}, {"X-Dgraph-AuthToken": "wrong"}}
	users := []map[string]string{key(userKey), bearer(map[string]any{"sub": "u1"}), bearer(map[string]any{"sub": "admin"})}
	admins := []map[string]string{key(adminKey), bearer(map[string]any{"sub": "u2"}), bearer(map[string]any{"sub": "u1", "roles": []string{"Super"}}),
		{"X-Dgraph-AuthToken": "the-admin-token"}}
	expect := func(who []map[string]string, code int, method, path, body string) {
		t.Helper()
		for i, h := range who {
			for _, from := range []string{"10.1.2.3", "127.0.0.1"} { // the machine itself has no privilege
				w := send(method, path, body, from, h)
				if w.Code != code || (code >= 400) != strings.Contains(w.Body.String(), `"code":"ErrorUnauthorized"`) {
					t.Errorf("%s %s, number %d from %s: %d %s", method, path, i, from, w.Code, w.Body)
				}
				if got := w.Header().Get("WWW-Authenticate"); (got == "Bearer") != (code == http.StatusUnauthorized) {
					t.Errorf("WWW-Authenticate: %q", got)
				}
			}
		}
	}
	for _, path := range []string{"/health", "/probe/graphql", "/metrics", "/dashboard", "/state", "/openapi.json"} {
		expect(nobody, http.StatusOK, "GET", path, "")
	}
	asks := []struct{ method, path, body string }{
		{"POST", "/admin", `{ getGQLSchema { id } }`},
		{"POST", "/admin/schema", input},
		{"POST", "/admin/schema/validate", input},
		{"GET", "/debug/pprof/goroutine", ""},
	}
	for _, q := range asks {
		expect(nobody, http.StatusUnauthorized, q.method, q.path, q.body)
		expect(users, http.StatusForbidden, q.method, q.path, q.body)
		expect(admins, http.StatusOK, q.method, q.path, q.body)
	}
	for _, q := range []struct{ method, path, body string }{{"POST", "/alter", `{"drop_attr": "A.n"}`}, {"GET", "/admin/export?task=0x1", ""}} {
		expect(nobody, http.StatusUnauthorized, q.method, q.path, q.body)
		expect(users, http.StatusForbidden, q.method, q.path, q.body)
	}
	expect(nobody, http.StatusUnauthorized, "POST", "/graphql", `mutation { addA(input: [{n: "bad"}]) { numUids } }`)
	expect(users, http.StatusOK, "POST", "/graphql", `{ queryA { n } }`)
	if got := send("POST", "/graphql", `{ queryA { n } }`, "10.1.2.3", key(userKey)).Body.String(); strings.TrimSpace(got) != `{"data":{"queryA":[]}}` {
		t.Errorf("a refused request wrote: %s", got)
	}
	for _, h := range []map[string]string{key(userKey), key(adminKey)} {
		h["X-Kumigraph-Explain"] = "sql"
		w := send("POST", "/graphql", `{ queryA { n } }`, "10.1.2.3", h)
		if admin := h["X-API-Key"] == adminKey; admin != strings.Contains(w.Body.String(), "SELECT") || admin == (w.Code == http.StatusForbidden) {
			t.Errorf("explain: %d %s", w.Code, w.Body)
		}
	}
	// the page of an application asks first, without the token
	w := send("OPTIONS", "/graphql", "", "10.1.2.3", nil)
	if got := w.Header().Get("Access-Control-Allow-Headers"); w.Code != http.StatusOK || !strings.Contains(got, "Authorization") || !strings.Contains(got, "X-API-Key") {
		t.Errorf("%d %s", w.Code, got)
	}
	if w = send("POST", "/graphql", "{}", "10.1.2.3", nil); w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("the page cannot read why it is refused")
	}
	// a cache between the clients must not answer the ones who have no identity
	w = send("GET", "/graphql?query="+url.QueryEscape(`query @cacheControl(maxAge: 5) { queryA { n } }`), "", "10.1.2.3", key(userKey))
	if got := w.Header().Get("Cache-Control"); got != "private,max-age=5" {
		t.Errorf("Cache-Control: %q", got)
	}
	// the addresses still count, unless -no-whitelist is there
	a.AnyAddress = false
	if w = send("POST", "/admin", `{ getGQLSchema { id } }`, "10.1.2.3", key(adminKey)); !strings.Contains(w.Body.String(), "unauthorized ip address") {
		t.Error(w.Body)
	}
	var who identity.Identity
	w = send("GET", "/whoami", "", "10.1.2.3", bearer(map[string]any{"sub": "u1", "name": "Ann", "email": "ann@example.com", "roles": "Super"}))
	if err := json.Unmarshal(w.Body.Bytes(), &who); err != nil || who != (identity.Identity{ID: "u1", DisplayName: "Ann", Email: "ann@example.com", Issuer: p.URL, Superadmin: true, Admin: true}) {
		t.Errorf("%v %+v", err, who)
	}
	expect(nobody, http.StatusUnauthorized, "GET", "/whoami", "")
}

func TestAnonymousGraphQL(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	a.Auth, _ = identified(t, "anonymousGraphQL: true")
	// the header may be for @auth
	r := httptest.NewRequest("GET", "/graphql?query="+url.QueryEscape(`{ queryA { n } }`), nil)
	r.Header.Set("Authorization", "Bearer of-something-else")
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, r)
	if got := strings.TrimSpace(w.Body.String()); got != `{"data":{"queryA":[]}}` {
		t.Error(got)
	}
	if code, got := (call{"POST", "/admin", `{ getGQLSchema { id } }`, "", ""}).do(t, a); code != http.StatusUnauthorized {
		t.Error(code, got)
	}
}

// The log says who did what, and has no key, no token, no name and no email.
func TestUserInLog(t *testing.T) {
	a := admin(t, `type A { n: String! @id m: Int }`)
	var p *testoidc.Provider
	a.Auth, p = identified(t, "")
	var out bytes.Buffer
	before := slog.Default()
	h, err := logs.Handler(&out, "text", "info")
	if err != nil {
		t.Fatal(err)
	}
	slog.SetDefault(slog.New(h))
	defer slog.SetDefault(before)
	token := p.Token(t, map[string]any{"sub": "u2", "name": "Ann", "email": "ann@example.com"})
	r := httptest.NewRequest("POST", "/alter", strings.NewReader(`{"drop_attr": "A.m"}`))
	r.RemoteAddr = "127.0.0.1:1"
	r.Header.Set("Authorization", "Bearer "+token)
	a.Handler().ServeHTTP(httptest.NewRecorder(), r)
	r = httptest.NewRequest("POST", "/graphql", nil)
	r.Header.Set("X-API-Key", "wrong-key")
	a.Handler().ServeHTTP(httptest.NewRecorder(), r)
	log := out.String()
	if !strings.Contains(log, "msg=administration action=drop_attr") || !strings.Contains(log, "user=u2") || !strings.Contains(log, "msg=refused path=/graphql") {
		t.Error(log)
	}
	for _, secret := range []string{token, "wrong-key", "Ann", "ann@"} {
		if strings.Contains(log, secret) {
			t.Errorf("%s is in the log: %s", secret, log)
		}
	}
}

// Each action of the administration is in the log, also when it fails, and also without -auth.
func TestAdministrationInLog(t *testing.T) {
	a := admin(t, `type A { n: String! @id m: Int }`)
	a.ExportDir = t.TempDir()
	before := slog.Default()
	defer slog.SetDefault(before)
	for _, tc := range []struct {
		call
		want string // empty for nothing at the level info
	}{
		{call{method: "POST", path: "/admin/schema", body: `type A { n: String! @id m: Int k: Int }`}, `level=INFO msg=administration action=updateGQLSchema client=127.0.0.1:1234 request_id=`},
		{call{method: "POST", path: "/admin/schema", body: `type A {`}, `level=WARN msg=administration action=updateGQLSchema client=127.0.0.1:1234 error=`},
		{call{method: "POST", path: "/admin", body: `mutation { updateGQLSchema(input: {set: {schema: "type A { n: String! @id m: Int }"}}) { gqlSchema { id } } }`}, `level=INFO msg=administration action=updateGQLSchema`},
		{call{method: "POST", path: "/alter", body: `{"drop_attr": "A.m"}`}, `level=INFO msg=administration action=drop_attr client=127.0.0.1:1234 predicate=A.m`},
		{call{method: "POST", path: "/alter", body: `{"drop_attr": "A.zzz"}`}, `level=WARN msg=administration action=drop_attr client=127.0.0.1:1234 predicate=A.zzz error=`},
		{call{method: "POST", path: "/alter", body: `{"drop_all": true}`}, `level=WARN msg=administration action=alter`},
		{call{method: "POST", path: "/admin", body: `mutation { export(input: {}) { taskId } }`}, `level=INFO msg=administration action=export client=127.0.0.1:1234 anonymized=false task=0x1`},
		{call{method: "POST", path: "/admin", body: `mutation { export(input: {anonymizeRules: ""}) { taskId } }`}, `level=WARN msg=administration action=export client=127.0.0.1:1234 anonymized=true error=`},
		{call{method: "GET", path: "/admin/export?task=0x1"}, `level=INFO msg=administration action=downloadExport client=127.0.0.1:1234 task=0x1`},
		{call{method: "GET", path: "/admin/export?task=0x9"}, `level=WARN msg=administration action=downloadExport client=127.0.0.1:1234 task=0x9 error=`},
		{call{method: "GET", path: "/debug/pprof/goroutine"}, `level=INFO msg=administration action=profile client=127.0.0.1:1234 path=/debug/pprof/goroutine`},
		{call{method: "POST", path: "/admin", body: `{ getGQLSchema { id } health { status } }`}, ""},
	} {
		var out bytes.Buffer
		h, err := logs.Handler(&out, "text", "info")
		if err != nil {
			t.Fatal(err)
		}
		slog.SetDefault(slog.New(h))
		tc.do(t, a)
		a.Wait() // the indexes, that write in the log too
		slog.SetDefault(before)
		if got := out.String(); !strings.Contains(got, tc.want) || strings.Count(got, "msg=administration") != min(len(tc.want), 1) {
			t.Errorf("%s %s\n got %s\nwant %s", tc.path, tc.body, got, tc.want)
		}
	}
}

func TestSubscriptionIdentity(t *testing.T) {
	c, p := identified(t, "")
	_, address := serve(t, watched, func(s *Server) { s.Auth = c })
	nobody := dial(t, address, newProtocol)
	nobody.say(`{"type":"connection_init"}`)
	nobody.closed(forbidden)
	nobody = dial(t, address, oldProtocol)
	nobody.say(`{"type":"start","id":"1","payload":{"query":"subscription { queryA { v } }"}}`)
	nobody.hear(`connection_error  {"message":"this server wants to know who asks: send an API key in X-API-Key, or a token in Authorization: Bearer"}`)
	nobody.closed(forbidden)

	user := dial(t, address, newProtocol)
	user.say(`{"type":"connection_init","payload":{"X-API-Key":"` + userKey + `"}}`)
	user.hear("connection_ack")
	user.say(ask1)
	user.hear(`next 1 {"data":{"getA":null}}`)

	// the minute for the clocks counts: this token has 2 seconds left
	short := dial(t, address, oldProtocol)
	short.say(`{"type":"connection_init","payload":{"authorization":"Bearer ` + p.Token(t, map[string]any{"sub": "u1", "exp": time.Now().Add(-58 * time.Second).Unix()}) + `"}}`)
	short.hear("connection_ack")
	short.say(`{"type":"start","id":"1","payload":{"query":"subscription { queryA { v } }"}}`)
	short.hear(`data 1 {"data":{"queryA":[]}}`)
	short.closed(forbidden)
}

// The file of the documentation is one that the server takes.
func TestAuthenticationDocumentation(t *testing.T) {
	text, err := os.ReadFile("../docs/AUTHENTICATION.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := strings.Split(string(text), "```yaml\n")[1:]
	for _, b := range blocks {
		b, _, _ = strings.Cut(b, "```")
		if !strings.Contains(b, "issuer:") && !strings.Contains(b, "apiKeys:") || strings.Contains(b, "auth:") {
			continue
		}
		if _, err := identity.Read([]byte(b), "", func(name string) string { return name + strings.Repeat("x", 32) }); err != nil {
			t.Errorf("%v\n%s", err, b)
		}
	}
	if len(blocks) == 0 {
		t.Error("no example")
	}
}
