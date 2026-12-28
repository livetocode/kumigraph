/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 * Modified for Kumigraph: derived from dgraph-io/dgraph graphql/authorization/auth.go
 * (commit 6c1f2b642395c6a7d61ac98668fa8d8585c33b55). The token comes from the HTTP headers instead of the gRPC metadata,
 * the RSA key is read with the schema, the sets of keys are safe for concurrent requests and are read again for a key that
 * they do not have, a token without audience can be refused, and the sets of keys also serve other tokens (Keys).
 */

// Package authorization reads the line Dgraph.Authorization of a schema, and checks the tokens of the requests.
package authorization

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"
	"github.com/golang/glog"
	"github.com/pkg/errors"
	"golang.org/x/sync/singleflight"

	"github.com/dgraph-io/gqlparser/v2/gqlerror"

	"github.com/livetocode/kumigraph/internal/x"
)

const (
	// AuthMetaHeader starts the line of the schema that says how to read the tokens.
	AuthMetaHeader = "Dgraph.Authorization"
)

var (
	supportedAlgorithms = map[string]jwt.SigningMethod{
		jwt.SigningMethodRS256.Name: jwt.SigningMethodRS256,
		jwt.SigningMethodRS384.Name: jwt.SigningMethodRS384,
		jwt.SigningMethodRS512.Name: jwt.SigningMethodRS512,
		jwt.SigningMethodHS256.Name: jwt.SigningMethodHS256,
		jwt.SigningMethodHS384.Name: jwt.SigningMethodHS384,
		jwt.SigningMethodHS512.Name: jwt.SigningMethodHS512,
	}
)

// AuthMeta says where the token of a request is, and how to check it.
type AuthMeta struct {
	VerificationKey string
	JWKUrl          string
	JWKUrls         []string
	mu              sync.Mutex            // holds jwkSet, expiryTime and readTime, and never waits for the network
	jwkSet          []*jose.JSONWebKeySet // nil until it is fetched
	expiryTime      []time.Time
	readTime        []time.Time // the last try
	reads           singleflight.Group
	RSAPublicKey    *rsa.PublicKey `json:"-"` // Ignoring this field
	Header          string
	Namespace       string
	Algo            string
	SigningMethod   jwt.SigningMethod `json:"-"` // Ignoring this field
	Audience        []string
	httpClient      *http.Client
	ClosedByDefault bool
}

// Validate required fields.
func (a *AuthMeta) validate() error {
	var fields string

	// If JWKUrl/JWKUrls is provided, we don't expect (VerificationKey, Algo),
	// they are needed only if JWKUrl/JWKUrls is not present there.
	if len(a.JWKUrls) != 0 || a.JWKUrl != "" {

		// User cannot provide both JWKUrl and JWKUrls.
		if len(a.JWKUrls) != 0 && a.JWKUrl != "" {
			return fmt.Errorf("expecting either JWKUrl or JWKUrls, both were given")
		}

		if a.VerificationKey != "" || a.Algo != "" {
			return fmt.Errorf("expecting either JWKUrl/JWKUrls or (VerificationKey, Algo), both were given")
		}

		// Audience should be a required field if JWKUrl is provided.
		if len(a.Audience) == 0 {
			fields = " `Audience` "
		}
	} else {
		if a.VerificationKey == "" {
			fields = " `Verification key`/`JWKUrl`/`JWKUrls`"
		}

		if a.Algo == "" {
			fields += " `Algo`"
		}
	}

	if a.Header == "" {
		fields += " `Header`"
	}

	if a.Namespace == "" {
		fields += " `Namespace`"
	}

	if len(fields) > 0 {
		return fmt.Errorf("required field missing in Dgraph.Authorization:%s", fields)
	}
	return nil
}

// Parse reads the line Dgraph.Authorization of a schema. It returns nil without one.
func Parse(schema string) (*AuthMeta, error) {
	meta := &AuthMeta{httpClient: &http.Client{Timeout: 10 * time.Second}}
	authInfoIdx := strings.LastIndex(schema, AuthMetaHeader)
	if authInfoIdx == -1 {
		return nil, nil
	}
	authInfo := schema[authInfoIdx:]
	err := json.Unmarshal([]byte(authInfo[len(AuthMetaHeader):]), meta)
	if err == nil {
		if err := meta.validate(); err != nil {
			return nil, err
		}

		if algoErr := meta.initSigningMethod(); algoErr != nil {
			return nil, algoErr
		}

		if meta.JWKUrl != "" {
			meta.JWKUrls = append(meta.JWKUrls, meta.JWKUrl)
			meta.JWKUrl = ""
		}

		if len(meta.JWKUrls) != 0 {
			meta.expiryTime = make([]time.Time, len(meta.JWKUrls))
			meta.readTime = make([]time.Time, len(meta.JWKUrls))
			meta.jwkSet = make([]*jose.JSONWebKeySet, len(meta.JWKUrls))
		}
		return meta, meta.readKey()
	}

	// Note: This is the old format for passing authorization information and this code
	// is there to maintain backward compatibility. It may be removed in future release.

	// This regex matches authorization information present in the last line of the schema.
	// Format: # Dgraph.Authorization <HTTP header> <Claim namespace> <Algorithm> "<verification key>"
	// Example: # Dgraph.Authorization X-Test-Auth https://xyz.io/jwt/claims HS256 "secretkey"
	// On successful regex match the index for the following strings will be returned.
	// [0][0]:[0][1] : # Dgraph.Authorization X-Test-Auth https://xyz.io/jwt/claims HS256 "secretkey"
	// [0][2]:[0][3] : Authorization, [0][4]:[0][5] : X-Test-Auth,
	// [0][6]:[0][7] : https://xyz.io/jwt/claims,
	// [0][8]:[0][9] : HS256, [0][10]:[0][11] : secretkey
	authMetaRegex, err :=
		regexp.Compile(`^#[\s]([^\s]+)[\s]+([^\s]+)[\s]+([^\s]+)[\s]+([^\s]+)[\s]+"([^\"]+)"`)
	if err != nil {
		return nil, gqlerror.Errorf("JWT parsing failed: %v", err)
	}

	// authInfo with be like `Dgraph.Authorization ...`, we append prefix `# ` to authinfo
	// to make it work with the regex matching algorithm.
	authInfo = "# " + authInfo
	idx := authMetaRegex.FindAllStringSubmatchIndex(authInfo, -1)
	if len(idx) != 1 || len(idx[0]) != 12 ||
		!strings.HasPrefix(authInfo, authInfo[idx[0][0]:idx[0][1]]) {
		return nil, gqlerror.Errorf("Invalid `Dgraph.Authorization` format: %s", authInfo)
	}

	meta.Header = authInfo[idx[0][4]:idx[0][5]]
	meta.Namespace = authInfo[idx[0][6]:idx[0][7]]
	meta.Algo = authInfo[idx[0][8]:idx[0][9]]
	meta.VerificationKey = authInfo[idx[0][10]:idx[0][11]]

	if err := meta.initSigningMethod(); err != nil {
		return nil, err
	}

	return meta, meta.readKey()
}

// readKey parses the public key of RS256 and its kin.
func (a *AuthMeta) readKey() error {
	if _, ok := a.SigningMethod.(*jwt.SigningMethodRSA); !ok {
		return nil
	}
	// The jwt library internally uses `bytes.IndexByte(data, '\n')` to fetch new line and fails
	// if we have newline "\n" as ASCII value {92,110} instead of the actual ASCII value of 10.
	// To fix this we replace "\n" with new line's ASCII value.
	key, err := jwt.ParseRSAPublicKeyFromPEM(bytes.ReplaceAll([]byte(a.VerificationKey), []byte{92, 110}, []byte{10}))
	if err != nil {
		return errors.Wrap(err, "Dgraph.Authorization: cannot read the public key")
	}
	a.RSAPublicKey = key
	return nil
}

// GetHeader is the HTTP header that holds the token.
func (a *AuthMeta) GetHeader() string {
	if a == nil {
		return ""
	}
	return a.Header
}

// Token returns the token of a request, or nothing.
func (a *AuthMeta) Token(header http.Header) (string, error) {
	if a == nil {
		return "", nil
	}
	val := header.Get(a.Header)
	if strings.HasPrefix(strings.ToLower(val), "bearer ") {
		parts := strings.Split(val, " ")
		if len(parts) != 2 {
			return "", fmt.Errorf("invalid Bearer-formatted header value for JWT (%s)", val)
		}
		val = parts[1]
	}
	return val, nil
}

// CustomClaims are the claims of a token: the ones of JWT, and the ones of the namespace.
type CustomClaims struct {
	authMeta      *AuthMeta
	AuthVariables map[string]interface{}
	jwt.RegisteredClaims
}

// UnmarshalJSON unmarshalls the claims present in the JWT.
// It also adds standard claims to the `AuthVariables`. If
// there is an auth variable with name same as one of auth
// variable then the auth variable supersedes the standard claim.
func (c *CustomClaims) UnmarshalJSON(data []byte) error {
	// Unmarshal the standard claims first.
	if err := json.Unmarshal(data, &c.RegisteredClaims); err != nil {
		return err
	}

	var result map[string]interface{}
	if err := json.Unmarshal(data, &result); err != nil {
		return err
	}

	// Unmarshal the auth variables for a particular namespace.
	if authValue, ok := result[c.authMeta.Namespace]; ok {
		if authJson, ok := authValue.(string); ok {
			if err := json.Unmarshal([]byte(authJson), &c.AuthVariables); err != nil {
				return err
			}
		} else {
			c.AuthVariables, _ = authValue.(map[string]interface{})
		}
	}

	// `result` contains all the claims, delete the claim of the namespace mentioned
	// in the Authorization Header.
	delete(result, c.authMeta.Namespace)
	// add AuthVariables into the `result` map, Now it contains all the AuthVariables
	// and other claims present in the token.
	for k, v := range c.AuthVariables {
		result[k] = v
	}

	// update `AuthVariables` with `result` map
	c.AuthVariables = result
	return nil
}

func (c *CustomClaims) validateAudience() error {
	// If there's no audience claim, ignore, like Dgraph
	if len(c.Audience) == 0 {
		if x.Config.RequireAudience && len(c.authMeta.Audience) > 0 {
			return fmt.Errorf("JWT has no `aud`, which is required")
		}
		return nil
	}

	// If there is an audience claim, but no value provided, fail
	if c.authMeta.Audience == nil {
		return fmt.Errorf("audience value was expected but not provided")
	}

	var match = false
	for _, audStr := range c.Audience {
		for _, expectedAudStr := range c.authMeta.Audience {
			if subtle.ConstantTimeCompare([]byte(audStr), []byte(expectedAudStr)) == 1 {
				match = true
				break
			}
		}
	}
	if !match {
		return fmt.Errorf("JWT `aud` value doesn't match with the audience")
	}
	return nil
}

// Claims checks the token of a request and returns what it says: the variables of the rules. Without a token there are
// none, or an error when the schema is closed by default.
func (a *AuthMeta) Claims(ctx context.Context, token string) (map[string]interface{}, error) {
	claims, _, err := a.Verify(ctx, token)
	return claims, err
}

// Verify is Claims, with the moment when the token expires, zero for never.
func (a *AuthMeta) Verify(ctx context.Context, token string) (map[string]interface{}, time.Time, error) {
	if a == nil {
		return nil, time.Time{}, nil
	}
	if token == "" {
		if a.ClosedByDefault {
			return nil, time.Time{}, fmt.Errorf("a valid JWT is required but was not provided")
		}
		return nil, time.Time{}, nil
	}
	claims, err := a.validateJWTCustomClaims(ctx, token)
	if err != nil {
		return nil, time.Time{}, err
	}
	if claims.ExpiresAt == nil {
		return claims.AuthVariables, time.Time{}, nil
	}
	return claims.AuthVariables, claims.ExpiresAt.Time, nil
}

// validateThroughJWKUrl validates the JWT token against the given list of JWKUrls.
// It returns an error only if the token is not validated against even one of the
// JWKUrl.
func (a *AuthMeta) validateThroughJWKUrl(ctx context.Context, jwtStr string) (*jwt.Token, error) {
	var last error
	for i := range a.JWKUrls {
		token, err := jwt.ParseWithClaims(
			jwtStr,
			&CustomClaims{authMeta: a},
			func(token *jwt.Token) (interface{}, error) {
				return a.key(ctx, i, token)
			},
			jwt.WithValidMethods(PublicMethods), // a key that everybody can read cannot be a secret
		)
		if err == nil {
			return token, nil
		}
		last = err
	}
	return nil, last
}

// key finds the key of a token in the set i.
func (a *AuthMeta) key(ctx context.Context, i int, token *jwt.Token) (any, error) {
	kid, _ := token.Header["kid"].(string)
	if kid == "" {
		return nil, errors.Errorf("kid not present in JWT")
	}
	set, err := a.keys(ctx, i, kid)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrKeysUnavailable, err)
	}
	for _, k := range set.Key(kid) {
		if k.Use == "enc" { // that one is not for signatures
			continue
		}
		if k.Algorithm == "" || k.Algorithm == token.Method.Alg() { // a key may be for one algorithm only
			return k.Key, nil
		}
	}
	return nil, errors.Errorf("Invalid kid")
}

// ErrKeysUnavailable says that a token cannot be checked now, which does not mean that it is wrong.
var ErrKeysUnavailable = errors.New("while refreshing JWK from the URL")

// Keys are the public keys at an address, for tokens that a schema does not describe.
type Keys struct{ meta *AuthMeta }

// NewKeys reads nothing yet.
func NewKeys(address string, client *http.Client) *Keys {
	return &Keys{&AuthMeta{JWKUrls: []string{address}, httpClient: client, expiryTime: make([]time.Time, 1),
		readTime: make([]time.Time, 1), jwkSet: make([]*jose.JSONWebKeySet, 1)}}
}

// Fetch reads the keys, unless they are there.
func (k *Keys) Fetch(ctx context.Context) error {
	_, err := k.meta.keys(ctx, 0, "")
	return err
}

// Of finds the key of a token. The token must have one of PublicMethods.
func (k *Keys) Of(ctx context.Context, token *jwt.Token) (any, error) {
	return k.meta.key(ctx, 0, token)
}

// PublicMethods are the ones whose key can be at an address.
var PublicMethods = []string{"RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}

// reread is how long an unknown key waits before the set is read again: anybody can invent one.
const reread = time.Minute

// keys returns the set i. It is read the first time, once it is expired, and when it does not have the key kid: the
// service may have a new one. Without a set that is valid no token is.
func (a *AuthMeta) keys(ctx context.Context, i int, kid string) (*jose.JSONWebKeySet, error) {
	a.mu.Lock()
	set, expiry, last := a.jwkSet[i], a.expiryTime[i], a.readTime[i]
	a.mu.Unlock()
	valid := set != nil && (expiry.IsZero() || time.Now().Before(expiry))
	if valid && (kid == "" || len(set.Key(kid)) > 0 || time.Since(last) < reread) {
		return set, nil
	}
	// one read for all the requests that wait, and it goes on when the first of them leaves
	read := a.reads.DoChan(strconv.Itoa(i), func() (any, error) { return a.fetchJWK(context.WithoutCancel(ctx), i) })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-read:
		if r.Err == nil {
			return r.Val.(*jose.JSONWebKeySet), nil
		}
		if valid {
			return set, nil
		}
		return nil, r.Err
	}
}

func (a *AuthMeta) validateJWTCustomClaims(ctx context.Context, jwtStr string) (*CustomClaims, error) {
	var token *jwt.Token
	var err error
	// Verification through JWKUrl
	if len(a.JWKUrls) != 0 {
		token, err = a.validateThroughJWKUrl(ctx, jwtStr)
	} else {
		if a.Algo == "" {
			return nil, fmt.Errorf(
				"jwt token cannot be validated because verification algorithm is not set")
		}

		// The JWT library supports comparison of `aud` in JWT against a single string. Hence, we
		// disable the `aud` claim verification at the library end using `WithoutAudienceValidation` and
		// use our custom validation function `validateAudience`.
		token, err =
			jwt.ParseWithClaims(jwtStr, &CustomClaims{authMeta: a}, func(token *jwt.Token) (interface{}, error) {
				algo, _ := token.Header["alg"].(string)
				if algo != a.Algo {
					return nil, errors.Errorf("unexpected signing method: Expected %s Found %s",
						a.Algo, algo)
				}

				switch a.SigningMethod.(type) {
				case *jwt.SigningMethodHMAC:
					return []byte(a.VerificationKey), nil
				case *jwt.SigningMethodRSA:
					return a.RSAPublicKey, nil
				}

				return nil, errors.Errorf("couldn't parse signing method from token header: %s", algo)
			})
	}

	if err != nil {
		return nil, errors.Errorf("unable to parse jwt token:%v", err)
	}

	claims, ok := token.Claims.(*CustomClaims)
	if !ok || !token.Valid {
		return nil, errors.Errorf("claims in jwt token is not map claims")
	}

	if err := claims.validateAudience(); err != nil {
		return nil, err
	}
	return claims, nil
}

// FetchJWKs fetches all the sets of keys, so that a new schema with a wrong address is refused.
func (a *AuthMeta) FetchJWKs(ctx context.Context) error {
	if a == nil {
		return nil
	}
	for i := range a.JWKUrls {
		if _, err := a.keys(ctx, i, ""); err != nil {
			return errors.Wrapf(err, "Dgraph.Authorization: cannot read the keys of %s", a.JWKUrls[i])
		}
	}
	return nil
}

// keyIDOf reports a raw JWK's kid for log messages, since a key that failed to
// parse cannot be asked for one.
func keyIDOf(jwk json.RawMessage) string {
	var header struct {
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(jwk, &header); err != nil || header.Kid == "" {
		return "key with no kid"
	}
	return "kid " + header.Kid
}

// fetchJWK fetches the JSON web Key set for the JWKUrl at a given index.
func (a *AuthMeta) fetchJWK(ctx context.Context, i int) (*jose.JSONWebKeySet, error) {
	a.mu.Lock()
	a.readTime[i] = time.Now()
	a.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.JWKUrls[i], nil)
	if err != nil {
		return nil, err
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			glog.Warningf("error closing body: %v", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf("the answer is %s", resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}

	type JwkArray struct {
		JWKs []json.RawMessage `json:"keys"`
	}

	var jwkArray JwkArray
	err = json.Unmarshal(data, &jwkArray)
	if err != nil {
		return nil, err
	}

	// Skip keys go-jose cannot parse rather than discarding the whole set.
	// go-jose 4.1.6 began rejecting RSA moduli over MaxRSAModulusBits (4096),
	// and one such key in a JWKS used to fail FetchJWKs, which fails
	// NewHandler, which stops the GraphQL schema loading at all. A key that
	// cannot be parsed cannot verify anything either way, so dropping it only
	// loses tokens signed by that key, while the rest of the set keeps working.
	set := &jose.JSONWebKeySet{}
	var skipped []string
	for _, jwk := range jwkArray.JWKs {
		var key jose.JSONWebKey
		if err := key.UnmarshalJSON(jwk); err != nil {
			skipped = append(skipped, fmt.Sprintf("%s (%v)", keyIDOf(jwk), err))
			continue
		}
		set.Keys = append(set.Keys, key)
	}
	if len(set.Keys) == 0 && len(jwkArray.JWKs) > 0 {
		return nil, errors.Errorf("no usable key in the JWK set at %s: %s",
			a.JWKUrls[i], strings.Join(skipped, "; "))
	}
	if len(skipped) > 0 {
		glog.Warningf("authorization: ignoring %d unusable key(s) in the JWK set at %s: %s",
			len(skipped), a.JWKUrls[i], strings.Join(skipped, "; "))
	}
	// Try to Parse the Remaining time in the expiry of signing keys
	// from the `max-age` directive in the `Cache-Control` Header
	var maxAge int64

	if resp.Header["Cache-Control"] != nil {
		maxAge = parseMaxAge(resp.Header["Cache-Control"][0])
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	a.jwkSet[i] = set
	if maxAge == 0 {
		a.expiryTime[i] = time.Time{}
	} else {
		a.expiryTime[i] = time.Now().Add(time.Duration(maxAge) * time.Second)
	}

	return set, nil
}

// initSigningMethod takes the current Algo value, validates it's a supported SigningMethod, then sets the SigningMethod
// field.
func (a *AuthMeta) initSigningMethod() error {
	// configurations using JWK URLs do not use signing methods.
	if len(a.JWKUrls) != 0 || a.JWKUrl != "" {
		return nil
	}

	signingMethod, ok := supportedAlgorithms[a.Algo]
	if !ok {
		arr := make([]string, 0, len(supportedAlgorithms))
		for k := range supportedAlgorithms {
			arr = append(arr, k)
		}

		return errors.Errorf(
			"invalid jwt algorithm: found %s, but supported options are: %s",
			a.Algo, strings.Join(arr, ","),
		)
	}

	a.SigningMethod = signingMethod

	return nil
}

var maxAge = regexp.MustCompile(`max-age\s*=\s*"?(\d+)`)

func parseMaxAge(cacheControl string) int64 {
	m := maxAge.FindStringSubmatch(strings.ToLower(cacheControl))
	if m == nil {
		return 0
	}
	n, _ := strconv.ParseInt(m[1], 10, 64) // 0 for a number that is too large: no expiry
	return n
}
