// Package anonymize decides what an export for development leaves out or changes, from rules that name the fields. It is
// closed by default: a field with text and without a rule is an error, so that a new field never leaks silently.
package anonymize

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/livetocode/kumigraph/model"
)

// Action is what happens to a value. When several rules name a field, the last one of this list wins.
type Action int

// The actions.
const (
	none    Action = iota
	Keep           // as it is
	Mask           // as it is, but for the mail addresses and the values of Rules.Keys in it
	Replace        // by a pseudonym: the same one for the same value, everywhere in the export
	Drop           // nothing, or an empty text when the schema requires a value
)

// Rules name fields by type, as in {User: [name, email]}. The type may be an interface. "*" stands for all the types, but
// only to change or to drop: what is kept is always named with its type. Drop: {Question: ["*"]} drops the nodes too.
type Rules struct {
	Keep    map[string][]string `yaml:"keep"`
	Mask    map[string][]string `yaml:"mask"`
	Replace map[string][]string `yaml:"replace"`
	Drop    map[string][]string `yaml:"drop"`
	// Keys are names of JSON: in the masked texts, their values are replaced, wherever they are.
	Keys []string `yaml:"keys"`
	// Secret makes the pseudonyms the same in all the exports that have it. Without it, each export has its own. It is not in
	// the file: whoever has it can find a value again by trying names.
	Secret string `yaml:"-"`
}

// MinSecret is the least length of Rules.Secret.
const MinSecret = 32

// Read reads the rules in YAML.
func Read(text []byte) (*Rules, error) {
	r := &Rules{}
	d := yaml.NewDecoder(bytes.NewReader(text))
	d.KnownFields(true)
	if err := d.Decode(r); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("the rules to anonymize: %w", err)
	}
	return r, nil
}

// Plan is the rules for one schema and one export.
type Plan struct {
	fields map[*model.Field]Action
	types  map[*model.Type]bool // the dropped ones
	key    []byte
	keys   []string
	unseen map[string]bool
	// Mails counts the values that are kept with a mail address in them, by field.
	Mails map[string]int
}

// Plan checks the rules against the schema, and reports all the problems at once. Without a Secret, the key of the
// pseudonyms is random and never leaves the plan: nobody can find a value again by trying names.
func (r *Rules) Plan(m *model.Model) (*Plan, error) {
	p := &Plan{fields: map[*model.Field]Action{}, types: map[*model.Type]bool{}, key: make([]byte, 32), keys: r.Keys, unseen: map[string]bool{}, Mails: map[string]int{}}
	for _, k := range r.Keys {
		p.unseen[k] = true
	}
	_, _ = rand.Read(p.key) // it never fails
	var errs []error
	if r.Secret != "" {
		p.key = []byte(r.Secret)
		if len(r.Secret) < MinSecret {
			errs = append(errs, fmt.Errorf("the key of the pseudonyms has less than %d characters", MinSecret))
		}
	}
	for _, rule := range []struct {
		action Action
		fields map[string][]string
	}{{Keep, r.Keep}, {Mask, r.Mask}, {Replace, r.Replace}, {Drop, r.Drop}} {
		for _, name := range sortedKeys(rule.fields) {
			for _, field := range rule.fields[name] {
				if err := p.add(m, rule.action, name, field); err != nil {
					errs = append(errs, err)
				}
			}
		}
	}
	missing := map[string][]string{}
	for _, name := range m.Names {
		t := m.Types[name]
		if t.Interface || p.types[t] {
			continue
		}
		for _, f := range t.Fields {
			if f.Kind == model.Scalar && f.Coalesce == nil && p.fields[f] == none && (freeText(f) || f.Geo != "" || f.Embedding) {
				missing[name] = append(missing[name], f.Name)
			} else if err := p.check(f); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if len(missing) > 0 {
		var b strings.Builder
		for _, name := range sortedKeys(missing) {
			fmt.Fprintf(&b, "\n  %s: [%s]", name, strings.Join(missing[name], ", "))
		}
		errs = append(errs, fmt.Errorf("no rule for these fields, that may hold anything:%s", b.String()))
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("the rules to anonymize: %w", errors.Join(errs...))
	}
	return p, nil
}

func sortedKeys(m map[string][]string) []string {
	l := make([]string, 0, len(m))
	for k := range m {
		l = append(l, k)
	}
	sort.Strings(l)
	return l
}

// freeText tells whether f holds a text that anybody writes: not an enum, nor a password.
func freeText(f *model.Field) bool { return f.Scalar == "String" && !f.Enum }

// add records one rule. A name that is not in the schema is an error: a field may have changed its name.
func (p *Plan) add(m *model.Model, a Action, name, field string) error {
	types := []*model.Type{}
	if name == "*" {
		if a < Replace {
			return fmt.Errorf("%s: only replace and drop may name all the types with \"*\"", field)
		}
		for _, n := range m.Names {
			types = append(types, m.Types[n].Members...)
		}
	} else if t := m.Types[name]; t != nil && (field == "*" || t.Field(field) != nil) {
		types = t.Members
	}
	if field == "*" {
		if a != Drop || name == "*" {
			return fmt.Errorf("%s: \"*\" for the fields only drops one type", name)
		}
		for _, t := range types {
			p.types[t] = true
		}
	}
	found := field == "*" && len(types) > 0
	for _, t := range types {
		if f := t.Field(field); f != nil && f.Coalesce == nil {
			p.fields[f] = max(p.fields[f], a)
			found = true
		}
	}
	if !found {
		return fmt.Errorf("%s.%s: the schema has no such field", name, field)
	}
	return nil
}

// check tells whether the export can do what the rules ask for f, and still follow the schema.
func (p *Plan) check(f *model.Field) error {
	a := p.fields[f]
	switch {
	case f.Kind == model.UID && a != none:
		return fmt.Errorf("%s: it is the identity of the node, and no value", f)
	case f.Scalar == model.Password && a != none && a != Drop:
		return fmt.Errorf("%s: a password is always dropped", f)
	case (a == Replace || a == Mask) && !freeText(f):
		return fmt.Errorf("%s: only a text can be replaced", f)
	case f.Kind == model.Link && f.NonNull && !f.List:
		if p.Relation(f) {
			return fmt.Errorf("%s: it cannot be dropped, the schema requires it", f)
		}
		if l := p.Without(f); len(l) > 0 {
			return fmt.Errorf("%s: the schema requires it, and %s is dropped", f, l[0].Name)
		}
	case a == Drop && f.XID:
		return fmt.Errorf("%s: an @id cannot be dropped, only replaced", f)
	case a == Drop && f.NonNull && !f.List && !freeText(f):
		return fmt.Errorf("%s: it cannot be dropped, the schema requires it", f)
	}
	return nil
}

// Type tells whether the nodes of t are dropped.
func (p *Plan) Type(t *model.Type) bool { return p.types[t] }

// Relation tells whether the relation of f is dropped: a rule may name one side or the other.
func (p *Plan) Relation(f *model.Field) bool {
	if p.fields[f] == Drop {
		return true
	}
	return f.Inverse != nil && slices.ContainsFunc(f.Target.Members, func(t *model.Type) bool {
		g := t.Field(f.Inverse.Name)
		return g != nil && p.fields[g] == Drop
	})
}

// Without lists the dropped types that f may point to.
func (p *Plan) Without(f *model.Field) (l []*model.Type) {
	for _, t := range f.Target.Members {
		if p.types[t] {
			l = append(l, t)
		}
	}
	return l
}

// Drops tells whether the values of f are dropped.
func (p *Plan) Drops(f *model.Field) bool { return p.fields[f] == Drop || f.Scalar == model.Password }

var (
	mail = regexp.MustCompile(`[\p{L}\p{N}._%+-]+@[\p{L}\p{N}-]+(\.[\p{L}\p{N}-]+)*\.\p{L}{2,}`)
	uuid = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
)

// noMail is not the address of a person, but the usual start of the address of a git repository.
const noMail = "git@"

// Text returns what the export writes for the text v of f.
func (p *Plan) Text(f *model.Field, v string) string {
	switch p.fields[f] {
	case Replace:
		return p.pseudonym(v)
	case Mask:
		v = p.maskKeys(v)
		if strings.Contains(v, "@") {
			return mail.ReplaceAllStringFunc(v, func(s string) string {
				if strings.HasPrefix(s, noMail) {
					return s
				}
				return p.pseudonym(s)
			})
		}
	case Keep:
		if strings.Contains(v, "@") && slices.ContainsFunc(mail.FindAllString(v, -1), func(s string) bool { return !strings.HasPrefix(s, noMail) }) {
			p.Mails[f.String()]++
		}
	}
	return v
}

// Unseen lists the keys of the rules that no text had: a name may be wrong.
func (p *Plan) Unseen() (l []string) {
	for _, k := range p.keys {
		if p.unseen[k] {
			l = append(l, k)
		}
	}
	return l
}

// pseudonym looks like v when it is a mail address or a UUID, since a program may check that.
func (p *Plan) pseudonym(v string) string {
	if v == "" {
		return ""
	}
	h := hmac.New(sha256.New, p.key)
	_, _ = io.WriteString(h, v)
	s := hex.EncodeToString(h.Sum(nil))
	switch {
	case uuid.MatchString(v):
		return s[:8] + "-" + s[8:12] + "-4" + s[13:16] + "-8" + s[17:20] + "-" + s[20:32]
	case mail.FindString(v) == v:
		return "anon-" + s[:16] + "@example.invalid"
	}
	return "anon-" + s[:16]
}

var keyComment = regexp.MustCompile(`#[^#\n]*Dgraph\.(Authorization|Secret)`)

// Schema takes the keys out of a GraphQL schema: the comments Dgraph.Authorization and Dgraph.Secret. They only work on
// a line of their own, but a key that somebody left after something else is still a key.
func Schema(text string) string {
	var b strings.Builder
	for l := range strings.SplitAfterSeq(text, "\n") {
		if at := keyComment.FindStringIndex(l); at != nil {
			if l = strings.TrimRight(l[:at[0]], " \t"); l == "" {
				continue
			}
			l += "\n"
		}
		b.WriteString(l)
	}
	return b.String()
}
