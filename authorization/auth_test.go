package authorization

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/livetocode/kumigraph/internal/x"
)

const key = "secretkey-long-enough"

func sign(t *testing.T, method jwt.SigningMethod, key any, kid string, claims jwt.MapClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(method, claims)
	if kid != "" {
		token.Header["kid"] = kid
	}
	s, err := token.SignedString(key)
	require.NoError(t, err)
	return s
}

func TestParse(t *testing.T) {
	const line = `# Dgraph.Authorization `
	for name, c := range map[string]struct{ text, want string }{
		"nothing":        {`type A { b: Int }`, ""},
		"complete":       {line + `{"VerificationKey":"k","Header":"H","Namespace":"n","Algo":"HS256"}`, ""},
		"old format":     {line + `H n HS256 "k"`, ""},
		"no key":         {line + `{"Header":"H","Namespace":"n","Algo":"HS256"}`, "required field missing"},
		"no header":      {line + `{"VerificationKey":"k","Namespace":"n","Algo":"HS256"}`, "`Header`"},
		"algorithm":      {line + `{"VerificationKey":"k","Header":"H","Namespace":"n","Algo":"none"}`, "invalid jwt algorithm"},
		"public key":     {line + `{"VerificationKey":"k","Header":"H","Namespace":"n","Algo":"RS256"}`, "public key"},
		"both keys":      {line + `{"VerificationKey":"k","JWKUrl":"u","Header":"H","Namespace":"n","Algo":"HS256"}`, "both were given"},
		"both addresses": {line + `{"JWKUrls":["u"],"JWKUrl":"u","Header":"H","Namespace":"n","Audience":["a"]}`, "both were given"},
		"no audience":    {line + `{"JWKUrl":"u","Header":"H","Namespace":"n"}`, "`Audience`"},
		"not JSON":       {line + `what`, "Invalid `Dgraph.Authorization` format"},
	} {
		_, err := Parse(c.text)
		if c.want == "" {
			require.NoError(t, err, name)
		} else {
			require.ErrorContains(t, err, c.want, name)
		}
	}
}

func TestClaims(t *testing.T) {
	a, err := Parse(`# Dgraph.Authorization {"VerificationKey":"` + key + `","Header":"H","Namespace":"ns","Algo":"HS256","Audience":["me"],"ClosedByDefault":true}`)
	require.NoError(t, err)
	hs := jwt.SigningMethodHS256
	for name, c := range map[string]struct{ token, user, err string }{
		"object":         {sign(t, hs, []byte(key), "", jwt.MapClaims{"ns": map[string]any{"USER": "ann"}, "USER": "other"}), "ann", ""},
		"text":           {sign(t, hs, []byte(key), "", jwt.MapClaims{"ns": `{"USER": "ann"}`}), "ann", ""},
		"standard claim": {sign(t, hs, []byte(key), "", jwt.MapClaims{"USER": "ann", "aud": []string{"x", "me"}}), "ann", ""},
		"audience":       {sign(t, hs, []byte(key), "", jwt.MapClaims{"USER": "ann", "aud": "x"}), "", "audience"},
		"expired":        {sign(t, hs, []byte(key), "", jwt.MapClaims{"exp": time.Now().Add(-time.Minute).Unix()}), "", "expired"},
		"not yet":        {sign(t, hs, []byte(key), "", jwt.MapClaims{"nbf": time.Now().Add(time.Hour).Unix()}), "", "not valid yet"},
		"another key":    {sign(t, hs, []byte("another-key-long-enough"), "", jwt.MapClaims{}), "", "signature is invalid"},
		"another method": {sign(t, jwt.SigningMethodHS512, []byte(key), "", jwt.MapClaims{}), "", "unexpected signing method"},
		"no signature":   {sign(t, jwt.SigningMethodNone, jwt.UnsafeAllowNoneSignatureType, "", jwt.MapClaims{"USER": "ann"}), "", "unexpected signing method"},
		"nothing":        {"", "", "a valid JWT is required"},
		"garbage":        {"x", "", "unable to parse"},
	} {
		got, err := a.Claims(context.Background(), c.token)
		if c.err != "" {
			require.ErrorContains(t, err, c.err, name)
			require.Nil(t, got, name)
			continue
		}
		require.NoError(t, err, name)
		require.Equal(t, c.user, got["USER"], name)
	}
	a.ClosedByDefault = false
	got, err := a.Claims(context.Background(), "")
	require.NoError(t, err)
	require.Empty(t, got)
}

// The keys at an address may change: they are read again once they expire, and without them nobody comes in.
func TestKeysAtAnAddress(t *testing.T) {
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	var kid atomic.Value
	var asked atomic.Int32
	kid.Store("one")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		if kid.Load() == "" {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=60")
		b, _ := json.Marshal(jose.JSONWebKey{Key: private.Public(), KeyID: kid.Load().(string), Algorithm: "RS256"})
		_, _ = w.Write([]byte(`{"keys": [{"kty": "unknown", "kid": "x"}, ` + string(b) + `]}`))
	}))
	defer server.Close()
	ctx := context.Background()
	a, err := Parse(`# Dgraph.Authorization {"JWKUrl":"` + server.URL + `","Header":"H","Namespace":"ns","Audience":["me"]}`)
	require.NoError(t, err)
	require.NoError(t, a.FetchJWKs(ctx))
	token := func(kid string) string {
		return sign(t, jwt.SigningMethodRS256, private, kid, jwt.MapClaims{"USER": "ann", "aud": "me"})
	}
	claims, err := a.Claims(ctx, token("one"))
	require.NoError(t, err)
	require.Equal(t, "ann", claims["USER"])
	for _, bad := range []string{token("two"), token(""), sign(t, jwt.SigningMethodRS512, private, "one", jwt.MapClaims{"aud": "me"}), sign(t, jwt.SigningMethodHS256, []byte(key), "one", jwt.MapClaims{"aud": "me"})} {
		_, err = a.Claims(ctx, bad)
		require.Error(t, err)
	}
	require.EqualValues(t, 1, asked.Load())

	kid.Store("two")
	a.expiryTime[0] = time.Now().Add(-time.Second)
	_, err = a.Claims(ctx, token("two"))
	require.NoError(t, err)
	_, err = a.Claims(ctx, token("one"))
	require.ErrorContains(t, err, "Invalid kid")

	kid.Store("")
	a.expiryTime[0] = time.Now().Add(-time.Second)
	_, err = a.Claims(ctx, token("two"))
	require.ErrorContains(t, err, "while refreshing JWK")
	require.ErrorContains(t, a.FetchJWKs(ctx), server.URL)
	require.NoError(t, (*AuthMeta)(nil).FetchJWKs(ctx))
}

func TestToken(t *testing.T) {
	a := &AuthMeta{Header: "H"}
	for in, want := range map[string]string{"abc": "abc", "Bearer abc": "abc", "bearer abc": "abc", "": ""} {
		got, err := a.Token(http.Header{"H": {in}})
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	_, err := a.Token(http.Header{"H": {"Bearer a b"}})
	require.Error(t, err)
	require.True(t, strings.HasPrefix(err.Error(), "invalid Bearer"))
}

// Without a time to live, a new key is found when a token names it, and a slow service only slows the tokens that need it.
func TestNewKey(t *testing.T) {
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	var kid atomic.Value
	var asked atomic.Int32
	kid.Store("one")
	slow, arrived := make(chan struct{}), make(chan struct{}, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if asked.Add(1) > 1 {
			arrived <- struct{}{}
			<-slow
		}
		b, _ := json.Marshal(jose.JSONWebKey{Key: private.Public(), KeyID: kid.Load().(string), Algorithm: "RS256", Use: "sig"})
		secret, _ := json.Marshal(jose.JSONWebKey{Key: []byte(key), KeyID: "secret"})
		_, _ = w.Write([]byte(`{"keys": [` + string(b) + `,` + string(secret) + `]}`))
	}))
	defer server.Close()
	ctx := context.Background()
	a, err := Parse(`# Dgraph.Authorization {"JWKUrl":"` + server.URL + `","Header":"H","Namespace":"ns","Audience":["me"]}`)
	require.NoError(t, err)
	require.NoError(t, a.FetchJWKs(ctx))
	token := func(kid string) string {
		return sign(t, jwt.SigningMethodRS256, private, kid, jwt.MapClaims{"aud": "me"})
	}
	_, err = a.Claims(ctx, sign(t, jwt.SigningMethodHS256, []byte(key), "secret", jwt.MapClaims{"aud": "me"}))
	require.ErrorContains(t, err, "signing method", "a published secret proves nothing")

	kid.Store("two")
	_, err = a.Claims(ctx, token("two"))
	require.ErrorContains(t, err, "Invalid kid") // it was read a moment ago
	a.readTime[0] = time.Now().Add(-reread)
	done := make(chan error, 3)
	for range 3 {
		go func() { _, err := a.Claims(ctx, token("two")); done <- err }()
	}
	<-arrived
	_, err = a.Claims(ctx, token("one"))
	require.NoError(t, err, "the known key must not wait")
	late, stop := context.WithTimeout(ctx, 10*time.Millisecond)
	defer stop()
	a.mu.Lock()
	a.readTime[0] = time.Time{}
	a.mu.Unlock()
	_, err = a.Claims(late, token("two"))
	require.ErrorIs(t, late.Err(), context.DeadlineExceeded)
	require.Error(t, err)
	close(slow)
	for range 3 {
		if err := <-done; err != nil {
			require.ErrorContains(t, err, "Invalid kid") // it came just after the new read began
		}
	}
	_, err = a.Claims(ctx, token("two"))
	require.NoError(t, err)
	require.LessOrEqual(t, asked.Load(), int32(3))
}

func TestRequireAudience(t *testing.T) {
	a, err := Parse(`# Dgraph.Authorization {"VerificationKey":"` + key + `","Header":"H","Namespace":"ns","Algo":"HS256","Audience":["me"]}`)
	require.NoError(t, err)
	none := sign(t, jwt.SigningMethodHS256, []byte(key), "", jwt.MapClaims{"USER": "ann"})
	_, err = a.Claims(t.Context(), none)
	require.NoError(t, err, "like Dgraph")
	x.Config.RequireAudience = true
	defer func() { x.Config.RequireAudience = false }()
	_, err = a.Claims(t.Context(), none)
	require.ErrorContains(t, err, "aud")
	_, err = a.Claims(t.Context(), sign(t, jwt.SigningMethodHS256, []byte(key), "", jwt.MapClaims{"aud": "me"}))
	require.NoError(t, err)
}
