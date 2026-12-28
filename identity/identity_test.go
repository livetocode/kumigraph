package identity

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/livetocode/kumigraph/internal/testoidc"
)

const (
	key1 = "0123456789abcdef0123456789abcdef"
	key2 = "fedcba9876543210fedcba9876543210"
)

func env(name string) string {
	return map[string]string{"KEY1": key1 + "\n", "KEY2": key2, "SHORT": "secret"}[name]
}

func checker(t *testing.T, text, adminToken string) *Checker {
	t.Helper()
	c, err := Read([]byte(text), adminToken, env)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func refused(t *testing.T, err error, status int, want string) {
	t.Helper()
	var r *Refusal
	if !errors.As(err, &r) || r.Status != status || !strings.Contains(r.Reason, want) {
		t.Errorf("%v, want %d %s", err, status, want)
	}
}

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func TestKeys(t *testing.T) {
	c := checker(t, `
apiKeys:
  - {id: refresh, username: r, displayName: Refresh, email: ops@example.com, keyEnv: KEY1}
  - {id: boss, keyEnv: KEY2, superadmin: true}
admins: [refresh]`, "the-admin-token")
	ask := func(name, value string) (*Identity, error) {
		h := http.Header{}
		h.Set(name, value)
		return c.Identify(t.Context(), h)
	}
	who, err := ask(KeyHeader, key1)
	if want := (Identity{ID: "refresh", Username: "r", DisplayName: "Refresh", Email: "ops@example.com", Admin: true}); err != nil || *who != want {
		t.Errorf("%+v %v", who, err)
	}
	if who, err = ask(KeyHeader, key2); err != nil || who.ID != "boss" || !who.Superadmin || !who.Admin {
		t.Errorf("%+v %v", who, err)
	}
	if who, err = ask(AdminTokenHeader, "the-admin-token"); err != nil || !who.Superadmin || !who.Admin {
		t.Errorf("%+v %v", who, err)
	}
	_, err = ask(KeyHeader, key1[1:])
	refused(t, err, 401, "not known")
	_, err = ask(AdminTokenHeader, "the-admin-toke")
	refused(t, err, 401, "Invalid X-Dgraph-AuthToken")
	_, err = ask("Authorization", "Basic abc")
	refused(t, err, 401, "wants to know who asks")
	_, err = ask("Authorization", "Bearer abc")
	refused(t, err, 401, "only takes API keys")
}

// Two claims of Entra ID have other names than the standard, and the names of the others may have dots.
func TestTokens(t *testing.T) {
	p := testoidc.New(t)
	c := checker(t, `
oidc:
  - issuer: `+p.URL+`
    audiences: [kumigraph, "api://kumigraph"]
    claims: {id: oid, email: "https://example.com/email"}
    superadmin: {claim: realm.roles, value: Super}
admins: [u2]`, "")
	if errs := c.Warm(t.Context()); len(errs) > 0 {
		t.Fatal(errs)
	}
	who, err := c.Identify(t.Context(), bearer(p.Token(t, map[string]any{"oid": "u1", "sub": "other", "preferred_username": "ann", "name": "Ann",
		"https://example.com/email": "ann@example.com", "aud": []string{"x", "api://kumigraph"}, "realm": map[string]any{"roles": []string{"Reader", "Super"}}})))
	if err != nil {
		t.Fatal(err)
	}
	if left := time.Until(who.Expiry); left < time.Hour || left > time.Hour+2*time.Minute {
		t.Errorf("it expires in %s", left)
	}
	who.Expiry = time.Time{}
	if want := (Identity{ID: "u1", Username: "ann", DisplayName: "Ann", Email: "ann@example.com", Issuer: p.URL, Superadmin: true, Admin: true}); *who != want {
		t.Errorf("%+v", who)
	}
	for _, tc := range []struct {
		claims            map[string]any
		superadmin, admin bool
	}{
		{map[string]any{"oid": "u2"}, false, true},
		{map[string]any{"oid": "u3"}, false, false},
		{map[string]any{"oid": "u3", "realm": map[string]any{"roles": "Super"}}, true, true},
		{map[string]any{"oid": "u3", "realm": map[string]any{"roles": []any{"Superb", map[string]any{}}}}, false, false},
		{map[string]any{"oid": "u3", "preferred_username": "u2", "sub": "u2"}, false, false},
	} {
		if who, err := c.Identify(t.Context(), bearer(p.Token(t, tc.claims))); err != nil || who.Superadmin != tc.superadmin || who.Admin != tc.admin {
			t.Errorf("%v: %+v %v", tc.claims, who, err)
		}
	}
}

func TestTokensRefused(t *testing.T) {
	p, stranger := testoidc.New(t), testoidc.New(t)
	c := checker(t, "oidc: [{issuer: "+p.URL+", audiences: [kumigraph]}]", "")
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"iss": p.URL, "aud": "kumigraph", "sub": "x", "exp": time.Now().Add(time.Hour).Unix()}).
		SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ token, want string }{
		"not a token":     {"abc", "not a JWT"},
		"no signature":    {unsigned, "signing method none is invalid"},
		"other key":       {stranger.Token(t, map[string]any{"iss": p.URL, "sub": "x"}), "signature is invalid"},
		"other issuer":    {stranger.Token(t, map[string]any{"sub": "x"}), "does not trust"},
		"version 1":       {p.Token(t, map[string]any{"iss": "https://sts.windows.net/t/", "sub": "x"}), "requestedAccessTokenVersion"},
		"other audience":  {p.Token(t, map[string]any{"aud": "other", "sub": "x"}), "audience"},
		"no audience":     {p.Token(t, map[string]any{"aud": nil, "sub": "x"}), "aud"},
		"expired":         {p.Token(t, map[string]any{"exp": time.Now().Add(-2 * time.Minute).Unix(), "sub": "x"}), "expired"},
		"never expires":   {p.Token(t, map[string]any{"exp": nil, "sub": "x"}), "exp"},
		"not yet":         {p.Token(t, map[string]any{"nbf": time.Now().Add(5 * time.Minute).Unix(), "sub": "x"}), "not valid yet"},
		"no ID":           {p.Token(t, nil), "no text in the claim sub"},
		"ID not a string": {p.Token(t, map[string]any{"sub": 12}), "sub"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Identify(t.Context(), bearer(tc.token))
			refused(t, err, 401, tc.want)
		})
	}
}

func TestProviderDown(t *testing.T) {
	p := testoidc.New(t)
	c := checker(t, "oidc: [{issuer: "+p.URL+", audiences: [kumigraph]}]", "")
	token := p.Token(t, map[string]any{"sub": "x"})
	at := c.providers[p.URL]
	p.Down.Store(true)
	if errs := c.Warm(t.Context()); len(errs) != 1 {
		t.Error(errs)
	}
	_, err := c.Identify(t.Context(), bearer(token))
	refused(t, err, 503, "try again later")
	var r *Refusal
	if errors.As(err, &r); strings.Contains(r.Reason, p.URL) || !strings.Contains(r.Error(), "502") {
		t.Errorf("the client reads %q, and the log %q", r.Reason, r.Error())
	}
	p.Down.Store(false)
	at.next = time.Time{} // instead of waiting
	if _, err := c.Identify(t.Context(), bearer(token)); err != nil {
		t.Error("it came back:", err)
	}
	p.Down.Store(true)
	at.next = time.Time{}
	if _, err := c.Identify(t.Context(), bearer(token)); err != nil {
		t.Error("the keys that are there go on:", err)
	}
	p.Down.Store(false)
	p.Rotate(t, "k2")
	at.next = time.Time{}
	if _, err := c.Identify(t.Context(), bearer(p.Token(t, map[string]any{"sub": "x"}))); err != nil {
		t.Error("a new key:", err)
	}
	_, err = c.Identify(t.Context(), bearer(token))
	refused(t, err, 401, "Invalid kid") // the provider withdrew it
	reads := p.Reads.Load()
	for range 20 {
		_, _ = c.Identify(t.Context(), bearer(token))
	}
	if n := p.Reads.Load() - reads; n > 1 {
		t.Errorf("anybody can make the server ask the provider: %d times", n)
	}
}

func TestDiscoveryRefused(t *testing.T) {
	for want, change := range map[string]func(map[string]any){
		"write that one":        func(d map[string]any) { d["issuer"] = "https://other.example" },
		"jwks_uri must be an h": func(d map[string]any) { d["jwks_uri"] = "http://other.example/keys" },
	} {
		p := testoidc.New(t)
		p.Discovery = change
		c := checker(t, "oidc: [{issuer: "+p.URL+", audiences: [kumigraph]}]", "")
		if errs := c.Warm(t.Context()); len(errs) != 1 || !strings.Contains(errs[0].Error(), want) {
			t.Errorf("%v, want %s", errs, want)
		}
	}
}

// An ID is only unique for its issuer.
func TestAdminsOfSeveralIssuers(t *testing.T) {
	a, b := testoidc.New(t), testoidc.New(t)
	providers := "oidc: [{issuer: " + a.URL + ", audiences: [kumigraph]}, {issuer: " + b.URL + ", audiences: [kumigraph]}]\napiKeys: [{id: k, keyEnv: KEY1}]\n"
	c := checker(t, providers+"admins: ['"+a.URL+"#x', k]", "")
	for _, tc := range []struct {
		p     *testoidc.Provider
		id    string
		admin bool
	}{{a, "x", true}, {b, "x", false}, {a, "k", false}, {b, "k", false}} {
		who, err := c.Identify(t.Context(), bearer(tc.p.Token(t, map[string]any{"sub": tc.id})))
		if err != nil || who.Admin != tc.admin {
			t.Errorf("%s: %+v %v", tc.id, who, err)
		}
	}
	if _, err := Read([]byte(providers+"admins: [x]"), "", env); err == nil || !strings.Contains(err.Error(), "issuer#id") {
		t.Error(err)
	}
}

func TestConfigRefused(t *testing.T) {
	const one = "apiKeys: [{id: a, keyEnv: KEY1}]\n"
	for text, want := range map[string]string{
		"":                                  "EOF",
		"anonymousGraphQL: true":            "it needs oidc or apiKeys",
		one + "admin: [a]":                  "admin not found",
		one + "admins: [b]":                 "not one of the apiKeys",
		one + "admins: ['']":                "empty ID",
		"apiKeys: [{keyEnv: KEY1}]":         "no id",
		"apiKeys: [{id: a}]":                "no keyEnv",
		"apiKeys: [{id: a, key: x}]":        "key not found",
		"apiKeys: [{id: a, keyEnv: SHORT}]": "32 characters",
		"apiKeys: [{id: a, keyEnv: NONE}]":  "32 characters",
		"apiKeys: [{id: a, keyEnv: KEY1}, {id: a, keyEnv: KEY2}]":                                              "twice",
		"apiKeys: [{id: a, keyEnv: KEY1}, {id: b, keyEnv: KEY1}]":                                              "are the same",
		"oidc: [{issuer: 'http://a.example', audiences: [x]}]":                                                 "https",
		"oidc: [{issuer: 'a.example', audiences: [x]}]":                                                        "https",
		"oidc: [{issuer: 'https://a.example'}]":                                                                "needs audiences",
		"oidc: [{issuer: 'https://a.example', audiences: ['']}]":                                               "empty audience",
		"oidc: [{issuer: 'https://a.example', audiences: [x], superadmin: {claim: roles}}]":                    "a claim and a value",
		"oidc: [{issuer: 'https://a.example', audiences: [x]}, {issuer: 'https://a.example', audiences: [y]}]": "twice",
		"oidc: [{issuer: 'https://login.microsoftonline.com/common/v2.0', audiences: [x]}]":                    "name your tenant",
	} {
		if _, err := Read([]byte(text), "", env); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %s", text, err, want)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("the key is in %v", err)
		}
	}
}
