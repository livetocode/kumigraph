package identity

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/sync/singleflight"

	"github.com/livetocode/kumigraph/authorization"
)

// The headers of a request that say who sends it, by order of preference. The third one is Authorization: Bearer.
const (
	KeyHeader        = "X-API-Key"
	AdminTokenHeader = "X-Dgraph-AuthToken" //nolint:gosec // the name of a header
)

// Identity is who sends a request.
type Identity struct {
	ID          string `json:"id"`
	Username    string `json:"username,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	Email       string `json:"email,omitempty"`
	Issuer      string `json:"issuer,omitempty"` // of a token
	Superadmin  bool   `json:"superadmin"`
	Admin       bool   `json:"admin"` // a superadmin, or one of the list

	Expiry time.Time `json:"-"` // zero for never
}

// Refusal is why a request has no identity.
type Refusal struct {
	Status int    // of HTTP
	Reason string // for the client
	Cause  error  // for the log, if any
}

func (r *Refusal) Error() string {
	if r.Cause != nil {
		return r.Reason + ": " + r.Cause.Error()
	}
	return r.Reason
}

func refuse(format string, args ...any) error {
	return &Refusal{Status: http.StatusUnauthorized, Reason: fmt.Sprintf(format, args...)}
}

// Checker finds the identity of the requests.
type Checker struct {
	AnonymousGraphQL bool

	adminToken *[sha256.Size]byte
	keys       map[[sha256.Size]byte]*Identity // by their sums: the time to find one says nothing about the others
	providers  map[string]*provider            // by issuer
}

// Identify reads the headers of a request. The error is a Refusal.
func (c *Checker) Identify(ctx context.Context, h http.Header) (*Identity, error) {
	if key := h.Get(KeyHeader); key != "" {
		if who := c.keys[sha256.Sum256([]byte(key))]; who != nil {
			return who, nil
		}
		return nil, refuse("the API key is not known")
	}
	if token := h.Get(AdminTokenHeader); token != "" && c.adminToken != nil {
		sum := sha256.Sum256([]byte(token))
		if subtle.ConstantTimeCompare(sum[:], c.adminToken[:]) == 1 {
			return &Identity{ID: "admin-token", Superadmin: true, Admin: true}, nil
		}
		return nil, refuse("Invalid %s", AdminTokenHeader)
	}
	if kind, token, _ := strings.Cut(h.Get("Authorization"), " "); strings.EqualFold(kind, "bearer") {
		return c.token(ctx, strings.TrimSpace(token))
	}
	return nil, refuse("this server wants to know who asks: send an API key in %s, or a token in Authorization: Bearer", KeyHeader)
}

func (c *Checker) token(ctx context.Context, text string) (*Identity, error) {
	if len(c.providers) == 0 {
		return nil, refuse("this server only takes API keys, in %s", KeyHeader)
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(text, claims); err != nil {
		return nil, refuse("the token is not a JWT")
	}
	issuer, _ := claims["iss"].(string)
	p := c.providers[issuer]
	if p == nil {
		hint := ""
		if strings.HasPrefix(issuer, "https://sts.windows.net/") {
			hint = ". It is a token of version 1 of Entra ID: set requestedAccessTokenVersion to 2 in the manifest of the application"
		}
		return nil, refuse("the token comes from %q, which this server does not trust%s", issuer, hint)
	}
	return p.identify(ctx, text)
}

// Warm asks each provider for its keys, so that a mistake is seen when the server starts, and not at the first request.
// A provider that does not answer now may answer later: it is asked again when a token comes.
func (c *Checker) Warm(ctx context.Context) (errs []error) {
	for _, p := range c.providers {
		if _, err := p.current(ctx); err != nil {
			errs = append(errs, fmt.Errorf("the tokens of %s cannot be checked: %w", p.Issuer, err))
		}
	}
	return errs
}

type provider struct {
	Provider
	client *http.Client
	admins map[string]bool

	reads singleflight.Group
	mu    sync.Mutex // holds what follows, and never waits for the network
	keys  *authorization.Keys
	next  time.Time // when to ask the provider again where its keys are
	err   error     // of the last time, when there are no keys
}

const (
	again = time.Hour        // a key that the provider withdrew is refused after this time at most
	retry = 10 * time.Second // after an error
)

// current gives the keys of the provider, from the address that its configuration has.
func (p *provider) current(ctx context.Context) (*authorization.Keys, error) {
	state := func() (*authorization.Keys, error, bool) {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.keys, p.err, time.Now().Before(p.next)
	}
	if keys, err, fresh := state(); fresh {
		return keys, err
	}
	// one read for all the requests that wait, and it goes on when the first of them leaves
	read := p.reads.DoChan("", func() (any, error) {
		if _, _, fresh := state(); fresh {
			return nil, nil
		}
		keys, err := p.discover(context.WithoutCancel(ctx))
		p.mu.Lock()
		defer p.mu.Unlock()
		if err != nil {
			p.next = time.Now().Add(retry)
			if p.keys == nil {
				p.err = err
			}
			return nil, nil // the keys that are there go on
		}
		p.keys, p.err, p.next = keys, nil, time.Now().Add(again)
		return nil, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-read:
		keys, err, _ := state()
		return keys, err
	}
}

func (p *provider) discover(ctx context.Context) (*authorization.Keys, error) {
	address := strings.TrimSuffix(p.Issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answers %s", address, resp.Status)
	}
	var doc struct {
		Issuer string `json:"issuer"`
		Keys   string `json:"jwks_uri"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", address, err)
	}
	if doc.Issuer != p.Issuer {
		return nil, fmt.Errorf("%s says that its issuer is %q: write that one", address, doc.Issuer)
	}
	if err := secure(doc.Keys); err != nil {
		return nil, fmt.Errorf("%s: jwks_uri %w", address, err)
	}
	keys := authorization.NewKeys(doc.Keys, p.client)
	return keys, keys.Fetch(ctx) // so that the old ones stay when the new ones cannot be read
}

func (p *provider) identify(ctx context.Context, text string) (*Identity, error) {
	unavailable := func(err error) error {
		return &Refusal{http.StatusServiceUnavailable, "the token cannot be checked now: try again later", err}
	}
	keys, err := p.current(ctx)
	if err != nil {
		return nil, unavailable(err)
	}
	claims := jwt.MapClaims{}
	_, err = jwt.NewParser(jwt.WithValidMethods(authorization.PublicMethods), jwt.WithIssuer(p.Issuer), jwt.WithAudience(p.Audiences...),
		jwt.WithExpirationRequired(), jwt.WithLeeway(leeway)).ParseWithClaims(text, claims, func(t *jwt.Token) (any, error) { return keys.Of(ctx, t) })
	if errors.Is(err, authorization.ErrKeysUnavailable) {
		return nil, unavailable(err)
	}
	if err != nil {
		return nil, refuse("the token is refused: %v", err)
	}
	who := &Identity{Issuer: p.Issuer, ID: word(claims, p.Claims.ID), Username: word(claims, p.Claims.Username),
		DisplayName: word(claims, p.Claims.DisplayName), Email: word(claims, p.Claims.Email)}
	if who.ID == "" {
		return nil, refuse("the token has no text in the claim %s, which gives the ID", p.Claims.ID)
	}
	expiry, err := claims.GetExpirationTime()
	if err != nil {
		return nil, refuse("the token is refused: %v", err)
	}
	who.Expiry = expiry.Add(leeway)
	who.Superadmin = p.Superadmin.Claim != "" && has(find(claims, p.Superadmin.Claim), p.Superadmin.Value)
	who.Admin = who.Superadmin || p.admins[who.ID]
	return who, nil
}

// leeway is for the clocks that do not agree.
const leeway = time.Minute

// find gives a claim by its name, or by its path: realm_access.roles. A name may have dots too: https://example.com/roles.
func find(claims map[string]any, name string) any {
	if v, ok := claims[name]; ok {
		return v
	}
	first, rest, ok := strings.Cut(name, ".")
	if inside, is := claims[first].(map[string]any); ok && is {
		return find(inside, rest)
	}
	return nil
}

func word(claims map[string]any, name string) string {
	text, _ := find(claims, name).(string)
	return text
}

// has is for a claim with one value or with a list, such as the roles. true is a value too.
func has(claim any, value string) bool {
	switch v := claim.(type) {
	case string:
		return v == value
	case bool:
		return v && value == "true"
	case []any:
		return slices.Contains(v, any(value))
	}
	return false
}
