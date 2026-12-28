// Package testoidc is an OpenID Connect provider for the tests.
package testoidc

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
)

// Provider signs tokens. Down makes it answer errors.
type Provider struct {
	*httptest.Server
	Down  atomic.Bool
	Reads atomic.Int32 // of the keys

	// Discovery changes the description, if it is not nil.
	Discovery func(map[string]any)

	mu  sync.Mutex
	kid string
	key *rsa.PrivateKey
}

// New starts a provider.
func New(t *testing.T) *Provider {
	t.Helper()
	p := &Provider{}
	p.Rotate(t, "k1")
	answer := func(w http.ResponseWriter, v any) {
		if p.Down.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(v) // the client is gone
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		doc := map[string]any{"issuer": p.URL, "jwks_uri": p.URL + "/keys"}
		if p.Discovery != nil {
			p.Discovery(doc)
		}
		answer(w, doc)
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		p.Reads.Add(1)
		p.mu.Lock()
		defer p.mu.Unlock()
		answer(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &p.key.PublicKey, KeyID: p.kid, Use: "sig"}}})
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

// Rotate replaces the key.
func (p *Provider) Rotate(t *testing.T, kid string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.key, p.kid = key, kid
}

// Token signs these claims, over the ones of a token that is valid for an hour. nil removes a claim.
func (p *Provider) Token(t *testing.T, claims map[string]any) string {
	t.Helper()
	all := jwt.MapClaims{"iss": p.URL, "aud": "kumigraph", "exp": time.Now().Add(time.Hour).Unix()}
	for name, v := range claims {
		if all[name] = v; v == nil {
			delete(all, name)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, all)
	token.Header["kid"] = p.kid
	text, err := token.SignedString(p.key)
	if err != nil {
		t.Fatal(err)
	}
	return text
}
