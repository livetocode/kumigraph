package assess

import (
	"bytes"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/formatter"
	"github.com/dgraph-io/gqlparser/v2/parser"
	"github.com/dgraph-io/gqlparser/v2/validator"

	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/server"
)

// directives says what to do about the ones that Kumigraph refuses, and with drop that the field does not work without.
var directives = map[string]struct {
	drop   bool
	advice string
}{
	"custom":         {true, "Move the call to the application or to a gateway. A `dql` query has to become a GraphQL one."},
	"lambda":         {true, "Move the code of the lambda to the application."},
	"lambdaOnMutate": {false, "Do in the application what the lambda does after a write."},
	"remote":         {true, "It goes with `@custom`: remove the type with the fields that use it."},
	"remoteResponse": {true, "It goes with `@custom`."},
	"default":        {false, "Remove the directive, and give the value in the mutations: without it, a field that is not given stays empty, or is refused if it is required."},
}

const federation = "Kumigraph is not a subgraph of Apollo Federation. If no gateway uses this one, remove the directive."

// candidate is the schema without what Kumigraph refuses.
type candidate struct {
	doc      *ast.SchemaDocument
	metadata string          // the comments that configure Dgraph
	lost     map[string]bool // the names of the fields and types that were taken out
	bad      map[string]bool // the elements that have a problem: "Type" or "Type.field"
	server   *server.Server  // nil if the schema does not load
}

var metadata = regexp.MustCompile(`(?m)^\s*#\s*Dgraph\..*$`)

func (r *Report) schema(input string) *candidate {
	c := &candidate{lost: map[string]bool{}, bad: map[string]bool{}, metadata: strings.Join(metadata.FindAllString(input, -1), "\n")}
	doc, gqlErr := parser.ParseSchemas(validator.Prelude, &ast.Source{Input: input})
	if gqlErr != nil {
		r.add(Blocks, "The schema cannot be read", "Dgraph should refuse it too: is it the right file?", gqlErr.Error())
		return c
	}
	c.doc = doc
	for _, d := range c.types() {
		r.Schema.All += 1 + len(d.Fields)
	}
	defer func() { r.Schema.Good = r.Schema.All - len(c.bad) }()
	r.refusedDirectives(c)
	// what is left may still have a relation or a type that cannot be stored: one is found each time
	for range r.Schema.All + 1 {
		s, err := server.New(c.text(input))
		if err == nil {
			c.server = s
			r.differences(s.Store.Model, s.Schema.Meta().AuthMeta() != nil || c.has("auth"))
			return c
		}
		var no *model.Refused
		if !errors.As(err, &no) || !c.remove(no.Type, no.Field) {
			r.add(Blocks, "The schema does not load", "The checks stop here: correct this, then assess again.", err.Error())
			return c
		}
		where := no.Type
		if no.Field != "" {
			where += "." + no.Field
		}
		c.bad[where] = true
		r.add(Blocks, "Refused in the schema: "+no.Reason, "Change this part of the schema, or open an issue: it may be possible to support it.", where)
	}
	return c
}

// types are the definitions of the user.
func (c *candidate) types() (out []*ast.Definition) {
	for _, d := range slices.Concat(c.doc.Definitions, c.doc.Extensions) {
		if !d.BuiltIn {
			out = append(out, d)
		}
	}
	return out
}

func (c *candidate) has(directive string) bool {
	return slices.ContainsFunc(c.types(), func(d *ast.Definition) bool { return d.Directives.ForName(directive) != nil })
}

// refusedDirectives finds them all, and before anything loads the schema: that would ask the addresses of @custom.
func (r *Report) refusedDirectives(c *candidate) {
	check := func(list ast.DirectiveList, known func(string) bool, where string) (left ast.DirectiveList, drop bool) {
		for _, d := range list {
			if known(d.Name) {
				left = append(left, d)
				continue
			}
			about, ok := directives[d.Name]
			if !ok {
				about.advice = federation
			}
			c.bad[where] = true
			drop = drop || about.drop
			r.add(Blocks, "`@"+d.Name+"` is not supported", about.advice, where)
		}
		return left, drop
	}
	c.doc.Extensions = slices.DeleteFunc(c.doc.Extensions, func(d *ast.Definition) bool { // as Dgraph reads them
		if d.Kind != ast.Object && d.Kind != ast.Interface || d.Name == "Query" || d.Name == "Mutation" {
			return false
		}
		d.Directives = append(d.Directives, &ast.Directive{Name: "extends", Position: d.Position})
		c.doc.Definitions = append(c.doc.Definitions, d)
		return true
	})
	var drops [][2]string // at the end: a field that goes with a type may have a problem of its own
	for _, d := range c.types() {
		if d.Kind != ast.Object && d.Kind != ast.Interface {
			continue
		}
		var drop bool
		d.Directives, drop = check(d.Directives, func(n string) bool { return model.TypeDirectives[n] }, d.Name)
		for _, f := range d.Fields {
			var gone bool
			value := f.Directives.ForName("default") != nil
			f.Directives, gone = check(f.Directives, func(n string) bool { return model.Directives[n] != nil }, d.Name+"."+f.Name)
			if value {
				f.Type.NonNull = false // the requests may leave it out
			}
			if gone {
				drops = append(drops, [2]string{d.Name, f.Name})
			}
		}
		if drop {
			drops = append(drops, [2]string{d.Name, ""})
		}
	}
	for _, d := range drops {
		c.remove(d[0], d[1])
	}
}

// remove takes a field out, with the ones that it has the same data as in the interfaces and their types, or a type, with
// the fields that give it. It says whether there was something to remove.
func (c *candidate) remove(typ, field string) bool {
	type at struct{ typ, field string }
	todo, found := []at{{typ, field}}, false
	for len(todo) > 0 {
		x := todo[0]
		todo = todo[1:]
		var family []string
		for _, d := range c.types() {
			if d.Name == x.typ {
				family = append(family, d.Interfaces...)
			}
		}
		for _, d := range c.types() {
			switch {
			case x.field == "":
				if len(d.Types) > 0 {
					d.Types = slices.DeleteFunc(d.Types, func(n string) bool { return n == x.typ })
					if len(d.Types) == 0 {
						todo = append(todo, at{d.Name, ""}) // a union of nothing
					}
				}
				d.Interfaces = slices.DeleteFunc(d.Interfaces, func(n string) bool { return n == x.typ })
				for _, f := range d.Fields {
					if d.Name != x.typ && f.Type.Name() == x.typ {
						todo = append(todo, at{d.Name, f.Name})
					}
				}
			case d.Name == x.typ || slices.Contains(d.Interfaces, x.typ) || slices.Contains(family, d.Name):
				n := len(d.Fields)
				d.Fields = slices.DeleteFunc(d.Fields, func(f *ast.FieldDefinition) bool { return f.Name == x.field })
				if len(d.Fields) == n {
					continue
				}
				found, c.lost[x.field] = true, true
				if slices.Contains(family, d.Name) {
					todo = append(todo, at{d.Name, x.field}) // and from the other types of the interface
				}
				if len(d.Fields) == 0 {
					todo = append(todo, at{d.Name, ""})
				}
			}
			for _, f := range d.Fields { // the other side of a relation stays, alone
				if i := f.Directives.ForName("hasInverse"); i != nil && f.Type.Name() == x.typ {
					// without the argument, the schema is refused when it loads
					if a := i.Arguments.ForName("field"); a != nil && a.Value.Raw == x.field {
						f.Directives = slices.DeleteFunc(f.Directives, func(d *ast.Directive) bool { return d == i })
					}
				}
			}
		}
		if x.field == "" {
			gone := func(d *ast.Definition) bool { return d.Name == x.typ }
			n := len(c.types())
			c.doc.Definitions, c.doc.Extensions = slices.DeleteFunc(c.doc.Definitions, gone), slices.DeleteFunc(c.doc.Extensions, gone)
			if len(c.types()) < n {
				found, c.lost[x.typ] = true, true
			}
		}
	}
	return found
}

// text is the schema that is left. Nothing is written again if nothing was removed.
func (c *candidate) text(input string) string {
	if len(c.bad) == 0 {
		return input
	}
	var b bytes.Buffer
	doc := *c.doc
	doc.Directives = nil // the ones of GraphQL
	formatter.NewFormatter(&b).FormatSchemaDocument(&doc)
	return b.String() + "\n" + c.metadata + "\n"
}

// differences are the parts of a supported schema that do not behave exactly the same.
func (r *Report) differences(m *model.Model, auth bool) {
	for _, name := range m.Names {
		t := m.Types[name]
		unique := t.Interface // looked at in its types
		for _, f := range t.Fields {
			unique = unique || f.XID
			switch {
			case f.Embedding && len(f.Search) > 0:
				r.add(Change, "Vector search is not supported", "The vectors are kept, read and written, but the queries `querySimilar...` are refused.", f.String())
			case f.Geo != "" && f.Geo != "Point" && len(f.Search) > 0:
				r.add(Change, "Filters on polygons are not supported", "The values are kept, read and written, but a filter on them is refused.", f.String())
			case f.Scalar == "DateTime":
				r.add(Know, "Dates keep microseconds", "Dgraph keeps nanoseconds. It matters only if the application compares or sends back dates that precise.", f.String())
			}
		}
		if !unique {
			r.add(Know, "Types without `@id`", "They work. But while both databases run behind the relay, a failure may write one of their nodes twice, and a new node does not have the same `ID` in both.", name)
		}
	}
	if auth {
		r.add(Know, "The rules of `@auth` are sometimes stricter", "See [Access rules](https://github.com/livetocode/kumigraph/blob/main/docs/GRAPHQL.md). Test with the tokens of real users: this report does not evaluate the rules.")
	}
}
