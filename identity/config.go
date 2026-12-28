// Package identity says who sends a request: a key that the configuration has, or a token of an OpenID Connect provider.
// It has nothing to do with the rules of @auth, which are in the package authorization.
package identity

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the file of -auth.
type Config struct {
	// AnonymousGraphQL leaves /graphql open to everybody: only the administration asks who it is.
	AnonymousGraphQL bool       `yaml:"anonymousGraphQL"`
	OIDC             []Provider `yaml:"oidc"`
	APIKeys          []APIKey   `yaml:"apiKeys"`
	// Admins are the IDs that may administer, besides the superadmins.
	Admins []string `yaml:"admins"`
}

// Provider is an OpenID Connect provider, and how to read its tokens.
type Provider struct {
	Issuer    string   `yaml:"issuer"`
	Audiences []string `yaml:"audiences"` // a token must be for one of them
	Claims    struct {
		ID          string `yaml:"id"`
		Username    string `yaml:"username"`
		DisplayName string `yaml:"displayName"`
		Email       string `yaml:"email"`
	} `yaml:"claims"`
	Superadmin struct {
		Claim string `yaml:"claim"`
		Value string `yaml:"value"`
	} `yaml:"superadmin"`
}

// APIKey is a program, or a person, that has a key.
type APIKey struct {
	ID          string `yaml:"id"`
	Username    string `yaml:"username"`
	DisplayName string `yaml:"displayName"`
	Email       string `yaml:"email"`
	KeyEnv      string `yaml:"keyEnv"` // the variable of the environment that has the key: the file has no secret
	Superadmin  bool   `yaml:"superadmin"`
}

const shortestKey = 32 // characters

// Read checks the text of a file of configuration. getenv is os.Getenv. adminToken is the one of -admin-token, if any.
func Read(text []byte, adminToken string, getenv func(string) string) (*Checker, error) {
	var c Config
	d := yaml.NewDecoder(bytes.NewReader(text))
	d.KnownFields(true) // a setting that is not understood must not be ignored
	if err := d.Decode(&c); err != nil {
		return nil, fmt.Errorf("-auth: %w", err)
	}
	k, err := c.checker(adminToken, getenv)
	if err != nil {
		return nil, fmt.Errorf("-auth: %w", err)
	}
	return k, nil
}

func (c *Config) checker(adminToken string, getenv func(string) string) (*Checker, error) {
	if len(c.OIDC)+len(c.APIKeys) == 0 {
		return nil, errors.New("it needs oidc or apiKeys")
	}
	k := &Checker{AnonymousGraphQL: c.AnonymousGraphQL, keys: map[[sha256.Size]byte]*Identity{}, providers: map[string]*provider{}}
	if adminToken != "" {
		sum := sha256.Sum256([]byte(adminToken))
		k.adminToken = &sum
	}
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return errors.New("too many redirections")
		}
		return secure(r.URL.String())
	}}
	for _, p := range c.OIDC {
		if err := p.check(); err != nil {
			return nil, err
		}
		if k.providers[p.Issuer] != nil {
			return nil, fmt.Errorf("the issuer %s is there twice", p.Issuer)
		}
		k.providers[p.Issuer] = &provider{Provider: p, client: client, admins: map[string]bool{}}
	}
	byID := map[string]*Identity{}
	for _, a := range c.APIKeys {
		if a.ID == "" {
			return nil, errors.New("an API key has no id")
		}
		if byID[a.ID] != nil {
			return nil, fmt.Errorf("the API key %s is there twice", a.ID)
		}
		if a.KeyEnv == "" {
			return nil, fmt.Errorf("the API key %s has no keyEnv: the name of the variable of the environment that has the key", a.ID)
		}
		key := strings.TrimSpace(getenv(a.KeyEnv)) // a file that became a secret often ends with a new line
		if len(key) < shortestKey {
			return nil, fmt.Errorf("the API key %s needs %d characters or more in %s, which has %d", a.ID, shortestKey, a.KeyEnv, len(key))
		}
		sum := sha256.Sum256([]byte(key))
		if other := k.keys[sum]; other != nil {
			return nil, fmt.Errorf("the API keys %s and %s are the same", other.ID, a.ID)
		}
		who := &Identity{ID: a.ID, Username: a.Username, DisplayName: a.DisplayName, Email: a.Email, Superadmin: a.Superadmin, Admin: a.Superadmin}
		k.keys[sum], byID[a.ID] = who, who
	}
	return k, k.admit(c.Admins, byID)
}

// admit gives the administration to the IDs of the list. An ID is only unique for its issuer: a token must not get the
// rights of an API key, nor of a user of another provider, that has the same ID.
func (k *Checker) admit(admins []string, keys map[string]*Identity) error {
	for _, id := range admins {
		if who := keys[id]; who != nil {
			who.Admin = true
			continue
		}
		issuer, user, found := strings.Cut(id, "#")
		if p := k.providers[issuer]; found && p != nil && user != "" {
			p.admins[user] = true
			continue
		}
		switch {
		case id == "":
			return errors.New("admins has an empty ID")
		case len(k.providers) == 0:
			return fmt.Errorf("the admin %s is not one of the apiKeys", id)
		case len(k.providers) > 1:
			return fmt.Errorf("the admin %s is not one of the apiKeys, and there are several issuers: write issuer#id", id)
		}
		for _, p := range k.providers {
			p.admins[id] = true
		}
	}
	return nil
}

func (p *Provider) check() error {
	if err := secure(p.Issuer); err != nil {
		return fmt.Errorf("the issuer %w", err)
	}
	for _, several := range []string{"/common", "/organizations", "/consumers"} {
		if strings.HasPrefix(p.Issuer, "https://login.microsoftonline.com"+several) {
			return fmt.Errorf("the issuer %s is for the users of any company: name your tenant instead", p.Issuer)
		}
	}
	if len(p.Audiences) == 0 {
		return fmt.Errorf("the issuer %s needs audiences, or a token for another application would open this one", p.Issuer)
	}
	for _, a := range p.Audiences {
		if a == "" {
			return fmt.Errorf("the issuer %s has an empty audience", p.Issuer)
		}
	}
	if (p.Superadmin.Claim == "") != (p.Superadmin.Value == "") {
		return fmt.Errorf("the superadmin of %s needs a claim and a value", p.Issuer)
	}
	for name, standard := range map[*string]string{&p.Claims.ID: "sub", &p.Claims.Username: "preferred_username", &p.Claims.DisplayName: "name", &p.Claims.Email: "email"} {
		if *name == "" {
			*name = standard
		}
	}
	return nil
}

// secure refuses an address where somebody on the way could change the keys.
func secure(address string) error {
	u, err := url.Parse(address)
	if err == nil && u.Host != "" {
		switch host := u.Hostname(); {
		case u.Scheme == "https", u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1"):
			return nil
		}
	}
	return fmt.Errorf("must be an https address, not %q", address)
}
