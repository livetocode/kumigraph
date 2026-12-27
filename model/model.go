// Package model describes the stored entities of a GraphQL schema, without any reference to a
// storage engine: the types, their scalar fields and their relations.
package model

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/dgraph-io/gqlparser/v2/ast"
)

// Model is the set of the stored types.
type Model struct {
	Types map[string]*Type
	// Names is sorted, so that everything generated from the model is stable.
	Names []string
}

// Type is an object type or an interface.
type Type struct {
	Name string
	// DgraphName is the name in the data of Dgraph: Name, unless @dgraph(type) gives another one.
	DgraphName string
	// Interface is true when the nodes are in the tables of the members: for an interface and for a union.
	Interface  bool
	Union      bool // it has no fields of its own
	Interfaces []*Type
	// Members are the object types behind the type: itself for an object type.
	Members []*Type
	Fields  []*Field
	byName  map[string]*Field
}

// Field returns the field called name, or nil.
func (t *Type) Field(name string) *Field { return t.byName[name] }

// Kind is what a field holds.
type Kind int

// The kinds of field.
const (
	Scalar Kind = iota
	UID         // the ID! field: the identity of the node, not a stored value
	Link
)

// Password is the scalar of a @secret field: a hash, that no query gives.
const Password = "Password"

// Field is a stored field.
type Field struct {
	Parent *Type
	Name   string
	// Predicate is the name in Dgraph. The types that get a field from the same interface share it.
	Predicate string
	Kind      Kind
	List      bool
	// NonNull is true for T!, false for [T!].
	NonNull bool
	// Scalar is String, Int, Int64, Float, Boolean, DateTime, Geo, or Password. Enums are String.
	Scalar string
	Enum   bool
	Geo    string // Point, Polygon or MultiPolygon
	XID    bool   // @id
	// Unique is the interface that wants the @id to be unique in all its types, with @id(interface: true).
	Unique    *Type
	unique    bool
	Search    []string // arguments of @search; "default" for a bare @search, but "term" for a String
	Embedding bool
	Target    *Type
	Inverse   *Field
	inverse   string
	// Reverse is true for a relation that only reads another one backwards: @dgraph(pred: "~...").
	Reverse bool
	// Coalesce is set for a field that is not stored: its value is the first one of these fields. It is what
	// a list of languages does, @dgraph(pred: "name@en:fr:.").
	Coalesce []*Field
}

func (f *Field) String() string { return f.Parent.Name + "." + f.Name }

// HasSearch tells whether f has one of the given indexes.
func (f *Field) HasSearch(names ...string) bool {
	for _, s := range f.Search {
		for _, n := range names {
			if s == n {
				return true
			}
		}
	}
	return false
}

// Refused is a part of a valid schema that Kumigraph does not support.
type Refused struct {
	Type, Field string // Field is empty for a type
	Reason      string
}

func (r *Refused) Error() string {
	if r.Field == "" {
		return "type " + r.Type + ": " + r.Reason
	}
	return r.Type + "." + r.Field + ": " + r.Reason
}

// Refuse is the error for f.
func (f *Field) Refuse(format string, args ...any) error {
	return &Refused{f.Parent.Name, f.Name, fmt.Sprintf(format, args...)}
}

// directive validates a directive of a field and records it on the field.
type directive func(f *Field, d *ast.Directive) error

func ignore(*Field, *ast.Directive) error { return nil }

// Directives is the registry of the field directives. A directive that is not in it is refused:
// nothing in a schema is ignored silently.
var Directives = map[string]directive{
	"id": func(f *Field, d *ast.Directive) error {
		a := d.Arguments.ForName("interface")
		f.XID, f.unique = true, a != nil && a.Value.Raw == "true"
		return nil
	},
	"search": func(f *Field, d *ast.Directive) error {
		a := d.Arguments.ForName("by")
		if a == nil {
			f.Search = []string{"default"}
			return nil
		}
		for _, c := range a.Value.Children {
			f.Search = append(f.Search, c.Value.Raw)
		}
		if len(a.Value.Children) == 0 {
			f.Search = []string{a.Value.Raw}
		}
		return nil
	},
	"hasInverse": func(f *Field, d *ast.Directive) error {
		f.inverse = d.Arguments.ForName("field").Value.Raw
		return nil
	},
	"embedding":  func(f *Field, _ *ast.Directive) error { f.Embedding = true; return nil },
	"deprecated": ignore,
	"dgraph":     ignore, // the predicates are already computed
}

// TypeDirectives is the same for the types. @generate only shapes the API, which is already built, like @withSubscription,
// and the rules of @auth are read by the package schema.
var TypeDirectives = map[string]bool{"generate": true, "dgraph": true, "auth": true, "secret": true, "withSubscription": true}

// Build reads the user types (defs) of a complete schema. predicates gives the Dgraph names by type and field.
func Build(s *ast.Schema, defs []string, predicates map[string]map[string]string) (*Model, error) {
	m := &Model{Types: map[string]*Type{}}
	for _, name := range defs {
		d := s.Types[name]
		if d == nil || name == "Query" || name == "Mutation" || name == "Subscription" {
			continue
		}
		switch d.Kind {
		case ast.Union:
			m.Types[name] = &Type{Name: name, Interface: true, Union: true}
			m.Names = append(m.Names, name)
		case ast.Object, ast.Interface:
			for _, dir := range d.Directives {
				if !TypeDirectives[dir.Name] {
					return nil, &Refused{Type: name, Reason: "@" + dir.Name + " is not supported"}
				}
			}
			t := &Type{Name: name, DgraphName: name, Interface: d.Kind == ast.Interface, byName: map[string]*Field{}}
			if dir := d.Directives.ForName("dgraph"); dir != nil {
				if a := dir.Arguments.ForName("type"); a != nil {
					t.DgraphName = a.Value.Raw
				}
			}
			m.Types[name] = t
			m.Names = append(m.Names, name)
		}
	}
	sort.Strings(m.Names)
	dgraphNames := map[string]string{}
	for _, name := range m.Names {
		t, d := m.Types[name], s.Types[name]
		if t.Union {
			for _, member := range d.Types {
				t.Members = append(t.Members, m.Types[member])
			}
			continue
		}
		if other, ok := dgraphNames[t.DgraphName]; ok {
			return nil, &Refused{Type: name, Reason: fmt.Sprintf("it shares the Dgraph type %s with the type %s, this is not supported", t.DgraphName, other)}
		}
		dgraphNames[t.DgraphName] = name
		if !t.Interface {
			t.Members = []*Type{t}
		}
		for _, i := range d.Interfaces {
			if it := m.Types[i]; it != nil {
				t.Interfaces = append(t.Interfaces, it)
				if !t.Interface {
					it.Members = append(it.Members, t)
				}
			}
		}
		for _, fd := range d.Fields {
			if strings.HasPrefix(fd.Name, "__") || strings.HasSuffix(fd.Type.Name(), "AggregateResult") {
				continue
			}
			f, err := m.field(s, t, fd)
			if err != nil {
				return nil, err
			}
			f.Predicate = predicates[name][f.Name]
			t.Fields = append(t.Fields, f)
			t.byName[f.Name] = f
		}
		if dir := d.Directives.ForName("secret"); dir != nil {
			// the API requires it in an input, but not in an object below another one: it is not NonNull here
			f := &Field{Parent: t, Name: dir.Arguments.ForName("field").Value.Raw, Scalar: Password}
			f.Predicate = predicates[name][f.Name]
			t.Fields = append(t.Fields, f)
			t.byName[f.Name] = f
		}
	}
	for _, name := range m.Names {
		for _, f := range m.Types[name].Fields {
			if f.inverse == "" {
				continue
			}
			if f.Inverse = f.Target.Field(f.inverse); f.Inverse == nil {
				return nil, f.Refuse("the inverse %s.%s does not exist", f.Target.Name, f.inverse)
			}
		}
	}
	for _, name := range m.Names {
		for _, f := range m.Types[name].Fields {
			if err := f.connect(); err != nil {
				return nil, err
			}
		}
	}
	return m, nil
}

// connect finds the fields that f depends on, once all of them are known.
func (f *Field) connect() error {
	if f.unique {
		for _, i := range f.Parent.Interfaces {
			if g := i.Field(f.Name); g != nil && g.unique {
				f.Unique = i
			}
		}
	}
	if pred, ok := strings.CutPrefix(f.Predicate, "~"); ok {
		f.Reverse = true
		for _, g := range f.Target.Fields {
			if g.Kind == Link && g.Predicate == pred {
				if g.Inverse != nil {
					return f.Refuse("%s already has an inverse", g)
				}
				f.Inverse, g.Inverse = g, f
				return nil
			}
		}
		return f.Refuse("%s has no field for the predicate %s", f.Target.Name, pred)
	}
	base, tags, ok := strings.Cut(f.Predicate, "@")
	if langs := strings.Split(tags, ":"); ok && (len(langs) > 1 || tags == ".") {
		var tagged []*Field
		stored := map[string]*Field{}
		for _, g := range f.Parent.Fields {
			b, lang, _ := strings.Cut(g.Predicate, "@")
			if b == base && lang != "." && !strings.Contains(lang, ":") {
				stored[lang] = g
				if lang != "" {
					tagged = append(tagged, g)
				}
			}
		}
		slices.SortStableFunc(tagged, func(a, b *Field) int { return strings.Compare(a.Predicate, b.Predicate) })
		for _, lang := range langs {
			if lang == "." { // without a language, else any of them
				if g := stored[""]; g != nil {
					f.Coalesce = append(f.Coalesce, g)
				}
				f.Coalesce = append(f.Coalesce, tagged...)
			} else if g := stored[lang]; g != nil {
				f.Coalesce = append(f.Coalesce, g)
			}
		}
		if len(f.Coalesce) == 0 {
			return f.Refuse("no field stores one of the languages of %s", f.Predicate)
		}
	}
	return nil
}

func (m *Model) field(s *ast.Schema, t *Type, fd *ast.FieldDefinition) (*Field, error) {
	f := &Field{Parent: t, Name: fd.Name, List: fd.Type.Elem != nil, NonNull: fd.Type.NonNull}
	for _, d := range fd.Directives {
		handle, ok := Directives[d.Name]
		if !ok {
			return nil, f.Refuse("@%s is not supported", d.Name)
		}
		if err := handle(f, d); err != nil {
			return nil, err
		}
	}
	base := fd.Type.Name()
	switch base {
	case "ID":
		f.Kind = UID
		return f, nil
	case "String", "Int", "Int64", "Float", "Boolean", "DateTime":
		f.Scalar = base
		if base == "String" && f.HasSearch("default") {
			f.Search = []string{"term"} // as in Dgraph; an enum has hash
		}
		return f, nil
	}
	switch base {
	case "Point", "Polygon", "MultiPolygon":
		if f.List {
			return nil, f.Refuse("a list of %s is not supported", base)
		}
		f.Scalar, f.Geo = "Geo", base
		return f, nil
	}
	if s.Types[base].Kind == ast.Enum {
		f.Scalar, f.Enum = "String", true
		return f, nil
	}
	if f.Target = m.Types[base]; f.Target == nil {
		return nil, f.Refuse("the type %s is not supported", base)
	}
	f.Kind = Link
	return f, nil
}
