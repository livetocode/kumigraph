// Package plan is the logical form of a GraphQL query, between the schema and the backends. It says
// what to read, not how.
package plan

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/schema"
)

// Node reads the objects of one type.
type Node struct {
	Type   *model.Type
	Filter Expr // nil: everything
	Order  []Order
	First  *int64 // negative: the last ones, and then there is no Order
	Offset *int64
	Fields []*Field
	// Aggregate is set when the node gives one object of values computed over the nodes, instead of the
	// nodes. Order, First, Offset and Fields are not used then.
	Aggregate []*Aggregate
	// Denied: the rules give nothing for this type. An aggregate then has no value, where one over no node counts 0.
	Denied bool
	// Password is what the node must have for password, for the query checkXPassword.
	Password *Password
}

// Password is a password to compare with the one of a node.
type Password struct {
	Field *model.Field
	Plain string
}

// Aggregate is one value computed over the nodes.
type Aggregate struct {
	Key  string
	Func string       // count, min, max, sum or avg; empty for __typename
	Def  *model.Field // nil for count
	Type string       // the value of __typename
	// Required: see Field. The nodes without a value do not count when the parent looks for one.
	Required  bool
	predicate string
}

// Order is one sort key.
type Order struct {
	Field string
	Desc  bool
}

// Field is one entry of a selection.
type Field struct {
	Key      string // key in the response
	Typename bool
	Def      *model.Field // nil for __typename
	Child    *Node        // relations only
	Source   schema.Field // for the errors and the null rules
	// Required comes from @cascade: a node without a value for this field is left out.
	Required bool
	// On says for which object types the field was asked; nil means all of them.
	On map[string]bool
}

// For tells whether the field is part of the objects of type t.
func (f *Field) For(t *model.Type) bool { return f.On == nil || f.On[t.Name] }

// Expr is a filter.
type Expr interface{ isExpr() }

type (
	// And is true when all its filters are.
	And []Expr
	// Or is true when one of its filters is.
	Or []Expr
	// Not is true when its filter is not.
	Not struct{ X Expr }
	// Has is true when the field has a value.
	Has struct{ Field string }
	// Compare applies Op (eq, in, lt, le, gt, ge, between, regexp...) to a field.
	Compare struct {
		Field string
		Op    string
		Args  []any
	}
	// UIDs keeps the nodes with one of these identities.
	UIDs []uint64
	// ByType applies a filter of its own to each type of a union. The nodes of the other types are left out.
	ByType map[string]Expr
	// Matches keeps the nodes that a query would give, with all that it asks below them: a rule of @auth.
	Matches struct{ *Node }
)

func (And) isExpr()     {}
func (Or) isExpr()      {}
func (Not) isExpr()     {}
func (Has) isExpr()     {}
func (Compare) isExpr() {}
func (UIDs) isExpr()    {}
func (ByType) isExpr()  {}
func (Matches) isExpr() {}

// Build translates a query, for somebody who has the access a.
func Build(a *Access, q schema.Query) (*Node, error) {
	s := selector{m: a.model, access: a}
	switch q.QueryType() {
	case schema.FilterQuery:
		return s.selection(q, nil, Read)
	case schema.GetQuery:
		n, err := s.selection(q, nil, Read)
		if err != nil {
			return nil, err
		}
		return n, n.named(q)
	case schema.PasswordQuery:
		n, err := s.selection(q, nil, CheckPassword)
		if err != nil {
			return nil, err
		}
		for _, f := range n.Type.Fields {
			if f.Scalar == model.Password {
				n.Password = &Password{f, fmt.Sprint(q.ArgValue(f.Name))}
			}
		}
		if n.Password == nil {
			return nil, fmt.Errorf("%s: %s has no password", q.Name(), n.Type.Name)
		}
		return n, n.named(q)
	case schema.AggregateQuery:
		return s.aggregate(q)
	}
	return nil, fmt.Errorf("%s: this kind of query is not supported yet", q.Name())
}

// named keeps the node that the arguments of q name.
func (n *Node) named(q schema.Query) error {
	var and And
	for _, f := range n.Type.Fields {
		v := q.ArgValue(f.Name)
		if v == nil || f.Scalar == model.Password {
			continue
		}
		if f.Kind == model.UID {
			ids, err := parseUIDs([]any{v})
			if err != nil {
				return err
			}
			and = append(and, ids)
		} else {
			and = append(and, Compare{f.Name, "eq", []any{v}})
		}
	}
	if len(and) == 0 {
		and = And{UIDs{}}
	}
	if n.Filter != nil {
		and = append(and, n.Filter)
	}
	n.Filter = and
	return nil
}

// Select translates the arguments and the selection of a field that returns objects.
func Select(a *Access, f schema.Field) (*Node, error) {
	return selector{m: a.model, access: a}.selection(f, nil, Read)
}

// selector translates selections.
type selector struct {
	m      *model.Model
	access *Access // nil in a rule, which sees all the nodes
	strict bool    // the cascade cannot be changed
}

// guard adds the rules of its type to the filter of n.
func (s selector) guard(n *Node, do Action) error {
	if s.access == nil {
		return nil
	}
	g, err := s.access.Guard(n.Type, do)
	if err != nil {
		return err
	}
	n.Denied = g.Denied
	switch {
	case g.Expr == nil:
	case n.Filter == nil:
		n.Filter = g.Expr
	default:
		n.Filter = And{g.Expr, n.Filter}
	}
	return nil
}

// cascade is the set of the predicates that @cascade requires, as Dgraph names them.
type cascade []string

func (c cascade) has(predicate string) bool {
	return slices.Contains(c, "__all__") || slices.Contains(c, predicate)
}

// selection is Select below a field with the cascade c, that goes down until another @cascade replaces it.
func (s selector) selection(f schema.Field, c0 cascade, do Action) (*Node, error) {
	if own := f.Cascade(); len(own) > 0 && !s.strict {
		c0 = own
	}
	t := s.m.Types[f.Type().Name()]
	if t == nil {
		return nil, fmt.Errorf("%s: unknown type %s", f.Name(), f.Type().Name())
	}
	n := &Node{Type: t}
	err := n.page(f)
	if err != nil {
		return nil, err
	}
	if err = s.guard(n, do); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, c := range f.SelectionSet() {
		if c.Skip() || !c.Include() {
			continue
		}
		pf := &Field{Key: c.ResponseName(), Source: c}
		if t.Interface {
			pf.On = map[string]bool{}
			for _, mt := range t.Members {
				if key := mt.Name + "/" + pf.Key; !seen[key] && c.IncludeAbstractField([]string{mt.DgraphName}) {
					pf.On[mt.Name], seen[key] = true, true
				}
			}
			if len(pf.On) == 0 {
				continue
			}
		} else {
			if seen[pf.Key] {
				continue
			}
			seen[pf.Key] = true
		}
		if c.Name() == schema.Typename {
			pf.Typename = true
			n.Fields = append(n.Fields, pf)
			continue
		}
		name := c.Name()
		if c.IsAggregateField() {
			name = strings.TrimSuffix(name, "Aggregate")
			if pf.Child, err = s.aggregate(c); err != nil {
				return nil, err
			}
			// Dgraph reads a count apart from the relation, so that it is always there
			for _, a := range pf.Child.Aggregate {
				if a.Def != nil && c0.has(c.ConstructedForDgraphPredicate()) {
					pf.Required = true
				}
				a.Required = a.Def != nil && c0.has(a.predicate)
			}
		} else {
			pf.Required = c0.has(c.DgraphPredicate())
		}
		if pf.Def = t.Field(name); pf.Def == nil {
			// a field of a fragment on an object type
			for _, mt := range t.Members {
				if pf.On[mt.Name] {
					pf.Def = mt.Field(name)
				}
			}
		}
		if pf.Def == nil {
			return nil, fmt.Errorf("%s.%s: unknown field", t.Name, c.Name())
		}
		if pf.Def.Kind == model.Link && pf.Child == nil {
			if pf.Child, err = s.selection(c, c0, Read); err != nil {
				return nil, err
			}
		}
		n.Fields = append(n.Fields, pf)
	}
	return n, nil
}

// page reads the arguments of a list: which nodes, in which order.
func (n *Node) page(f schema.Field) error {
	var err error
	if n.First, err = intArg(f, "first"); err != nil {
		return err
	}
	if n.First != nil && *n.First == 0 {
		n.First = nil // no limit in Dgraph
	}
	if n.Offset, err = intArg(f, "offset"); err != nil {
		return err
	}
	last := n.First != nil && *n.First < 0
	if n.Offset != nil && (last || *n.Offset < 0) {
		n.Offset = nil // ignored, as in Dgraph
	}
	if last && f.ArgValue("order") != nil {
		return fmt.Errorf("%s: a negative first needs a list without an order: reverse the order instead", f.Name())
	}
	for o, _ := f.ArgValue("order").(map[string]any); o != nil; o, _ = o["then"].(map[string]any) {
		if a, ok := o["asc"].(string); ok {
			n.Order = append(n.Order, Order{Field: a})
		} else if d, ok := o["desc"].(string); ok {
			n.Order = append(n.Order, Order{Field: d, Desc: true})
		}
	}
	if filter, ok := f.ArgValue("filter").(map[string]any); ok {
		if n.Filter, err = buildFilter(n.Type, filter); err != nil {
			return err
		}
	}
	return nil
}

// aggregate translates aggregateX, or the field xAggregate of an object.
func (s selector) aggregate(f schema.Field) (*Node, error) {
	t := s.m.Types[f.ConstructedFor().Name()]
	if t == nil {
		return nil, fmt.Errorf("%s: unknown type %s", f.Name(), f.ConstructedFor().Name())
	}
	n := &Node{Type: t, Aggregate: []*Aggregate{}}
	if filter, ok := f.ArgValue("filter").(map[string]any); ok {
		var err error
		if n.Filter, err = buildFilter(t, filter); err != nil {
			return nil, err
		}
	}
	if err := s.guard(n, Read); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, c := range f.SelectionSet() {
		if c.Skip() || !c.Include() || seen[c.ResponseName()] {
			continue
		}
		seen[c.ResponseName()] = true
		a := &Aggregate{Key: c.ResponseName()}
		switch name := c.Name(); name {
		case schema.Typename:
			a.Type = f.Type().Name()
		case "count":
			a.Func = "count"
		default:
			cut := len(name) - 3 // Min, Max, Sum, Avg
			a.Func, a.Def = strings.ToLower(name[cut:]), t.Field(name[:cut])
			if a.Def == nil {
				return nil, fmt.Errorf("%s.%s: unknown field", t.Name, name)
			}
			a.predicate = c.DgraphPredicateForAggregateField()
		}
		n.Aggregate = append(n.Aggregate, a)
	}
	return n, nil
}

// Filter translates a filter argument, as given to an update or a delete.
func Filter(t *model.Type, filter map[string]any) (Expr, error) { return buildFilter(t, filter) }

// buildFilter follows buildFilter of Dgraph (graphql/resolve/query_rewriter.go): the keys are joined
// by AND, then `or` applies to the whole of them.
func buildFilter(t *model.Type, filter map[string]any) (Expr, error) {
	if t.Union {
		return unionFilter(t, filter)
	}
	keys := make([]string, 0, len(filter))
	for k := range filter {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var ands And
	var or Expr
	each := func(v any) ([]Expr, error) {
		l, ok := v.([]any)
		if !ok {
			l = []any{v}
		}
		var out []Expr
		for _, o := range l {
			obj, _ := o.(map[string]any)
			e, err := buildFilter(t, obj)
			if err != nil {
				return nil, err
			}
			if e != nil {
				out = append(out, e)
			}
		}
		return out, nil
	}
	for _, k := range keys {
		v := filter[k]
		if v == nil {
			continue
		}
		switch k {
		case "and":
			l, err := each(v)
			if err != nil {
				return nil, err
			}
			ands = append(ands, l...)
		case "or":
			l, err := each(v)
			if err != nil {
				return nil, err
			}
			if len(l) > 0 {
				or = Or(l)
			}
		case "not":
			l, err := each(v)
			if err != nil {
				return nil, err
			}
			for _, e := range l {
				ands = append(ands, Not{e})
			}
		case "has":
			l, ok := v.([]any)
			if !ok {
				l = []any{v}
			}
			for _, f := range l {
				ands = append(ands, Has{fmt.Sprint(f)})
			}
		default:
			f := t.Field(k)
			if f == nil {
				return nil, fmt.Errorf("%s: no field %s to filter on", t.Name, k)
			}
			e, err := compare(f, v)
			if err != nil {
				return nil, err
			}
			if e != nil {
				ands = append(ands, e)
			}
		}
	}
	var and Expr
	switch len(ands) {
	case 0:
		return or, nil
	case 1:
		and = ands[0]
	default:
		and = ands
	}
	if or == nil {
		return and, nil
	}
	return Or{and, or}, nil
}

func unionFilter(t *model.Type, filter map[string]any) (Expr, error) {
	wanted, some := filter["memberTypes"].([]any)
	out := ByType{}
	for _, mt := range t.Members {
		if some && !slices.Contains(wanted, any(mt.Name)) {
			continue
		}
		own, _ := filter[strings.ToLower(mt.Name[:1])+mt.Name[1:]+"Filter"].(map[string]any)
		e, err := buildFilter(mt, own)
		if err != nil {
			return nil, err
		}
		out[mt.Name] = e
	}
	return out, nil
}

func compare(f *model.Field, v any) (Expr, error) {
	if f.Kind == model.UID {
		l, ok := v.([]any)
		if !ok {
			l = []any{v}
		}
		ids := UIDs{}
		for _, id := range l { // Dgraph ignores what is not an ID
			if one, err := parseUIDs([]any{id}); err == nil {
				ids = append(ids, one...)
			}
		}
		return ids, nil
	}
	ops, ok := v.(map[string]any)
	if !ok {
		return Compare{f.Name, "eq", []any{v}}, nil // isPublished: true
	}
	if len(ops) > 1 { // the validation refuses it, but does not see the filters that come from a token, in a rule of @auth
		return nil, fmt.Errorf("the filter on %s expects only one filter function, got: %d", f, len(ops))
	}
	for op, arg := range ops {
		if arg == nil {
			if op == "eq" {
				return Not{Has{f.Name}}, nil
			}
			return nil, nil
		}
		switch a := arg.(type) {
		case []any:
			return Compare{f.Name, op, a}, nil
		case map[string]any:
			if op == "between" {
				return Compare{f.Name, op, []any{a["min"], a["max"]}}, nil
			}
			return Compare{f.Name, op, []any{a}}, nil // the filters of the maps
		}
		return Compare{f.Name, op, []any{arg}}, nil
	}
	return nil, nil
}

func parseUIDs(l []any) (UIDs, error) {
	out := UIDs{}
	for _, v := range l {
		var id uint64
		if _, err := fmt.Sscanf(fmt.Sprint(v), "0x%x", &id); err != nil {
			if _, err := fmt.Sscanf(fmt.Sprint(v), "%d", &id); err != nil {
				return nil, fmt.Errorf("ID argument (%v) was not able to be parsed", v)
			}
		}
		out = append(out, id)
	}
	return out, nil
}

func intArg(f schema.Field, name string) (*int64, error) {
	v := f.ArgValue(name)
	if v == nil {
		return nil, nil
	}
	var n int64
	if _, err := fmt.Sscan(fmt.Sprint(v), &n); err != nil {
		return nil, fmt.Errorf("%s: %s must be an integer", f.Name(), name)
	}
	return &n, nil
}
