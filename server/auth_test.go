package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/schema"
)

const authLine = `# Dgraph.Authorization {"VerificationKey":"secretkey-long-enough","Header":"X-Auth","Namespace":"ns","Algo":"HS256"}`

// The suite of Dgraph on @auth is in compat/auth. Here is what goes around it.
func TestClosedByDefault(t *testing.T) {
	s := open(t, `type A { n: String! @id }`+"\n"+strings.Replace(authLine, `"}`, `","ClosedByDefault":true}`, 1))
	for q, want := range map[string]string{
		`{ queryA { n } }`: `"couldn't rewrite query queryA because a valid JWT is required but was not provided"`,
		`mutation { addA(input: [{n: "x"}]) { numUids } }`: `"couldn't rewrite mutation addA because a valid JWT is required but was not provided"`,
		`mutation { deleteA(filter: {}) { numUids } }`:     `"couldn't rewrite mutation deleteA because`,
	} {
		if got := ask(s, q); !strings.Contains(got, want) {
			t.Errorf("%s: %s", q, got)
		}
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{}).SignedString([]byte("secretkey-long-enough"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	resp := s.Do(context.Background(), &schema.Request{Query: `mutation { addA(input: [{n: "x"}]) { a { n } } }`, Header: http.Header{"X-Auth": {token}}})
	if _, err := resp.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	if want := `{"data":{"addA":{"a":[{"n":"x"}]}}}`; strings.TrimSpace(out.String()) != want {
		t.Errorf("with a token: %s", out.String())
	}
}

// A new schema whose keys cannot be read is refused, and the old one goes on.
func TestUpdateSchemaWithoutKeys(t *testing.T) {
	s := open(t, `type A { n: String! @id }`)
	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	err := s.Update(context.Background(), "type A { n: String! @id m: Int }\n"+`# Dgraph.Authorization {"JWKUrl":"`+gone.URL+`","Header":"X-Auth","Namespace":"ns","Audience":["me"]}`)
	if err == nil || !strings.Contains(err.Error(), "cannot read the keys") {
		t.Fatal(err)
	}
	must(t, s, `{ queryA { n } }`)
}

// The browser of an application must be allowed to send the token.
func TestAuthHeaderInCORS(t *testing.T) {
	s := open(t, "type A { n: String! @id }\n"+authLine)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodOptions, "/graphql", nil))
	if got := w.Header().Get("Access-Control-Allow-Headers"); !strings.Contains(got, "X-Auth") {
		t.Error(got)
	}
}

// An export has the hash of a password, that must still open after the import.
func TestImportPassword(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("secret"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(`type A @secret(field: "pwd") { n: String! @id }`)
	if err != nil {
		t.Fatal(err)
	}
	s.Store.Pool = testdb.Open(t)
	ctx := context.Background()
	if err := s.Store.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	rdf := `<0x1> <dgraph.type> "A" <0x0> .
<0x1> <A.n> "x" <0x0> .
<0x1> <A.pwd> "` + string(hash) + `"^^<xs:password> <0x0> .
`
	if r, err := s.Store.Load(ctx, strings.NewReader(rdf), nil); err != nil || len(r.Notes) > 0 {
		t.Fatal(r, err)
	}
	if got := must(t, s, `{ yes: checkAPassword(n: "x", pwd: "secret") { n } no: checkAPassword(n: "x", pwd: "secrex") { n } }`); got != `{"data":{"yes":{"n":"x"},"no":null}}` {
		t.Error(got)
	}
	must(t, s, `mutation { updateA(input: {filter: {n: {eq: "x"}}, remove: {pwd: null}}) { numUids } }`)
	if got := must(t, s, `{ checkAPassword(n: "x", pwd: "secret") { n } }`); got != `{"data":{"checkAPassword":null}}` {
		t.Error(got)
	}
}

// With a list of sites, a cache must keep one answer for each of them.
func TestVaryByOrigin(t *testing.T) {
	s := open(t, "type A { n: String! @id }\n# Dgraph.Allow-Origin \"https://a.example\"")
	for origin, want := range map[string]string{"https://a.example": "https://a.example", "https://b.example": ""} {
		r := httptest.NewRequest(http.MethodGet, "/graphql?query="+url.QueryEscape(`query @cacheControl(maxAge: 5) { queryA { n } }`), nil)
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if h := w.Header(); h.Get("Access-Control-Allow-Origin") != want || strings.Join(h["Vary"], ",") != "Origin,Accept-Encoding" {
			t.Errorf("%s: %v", origin, h)
		}
	}
}
