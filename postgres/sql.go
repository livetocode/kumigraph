package postgres

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/plan"
)

// builder writes one SQL statement. Every value goes through a parameter.
//
// The JSON that PostgreSQL returns has no key: an object is the array of its values, in the order of the plan. It is
// faster to build, and encode.go writes the keys.
type builder struct {
	l    *Layout
	sql  strings.Builder
	args []any
	n    int // aliases
	err  error
	// stream: the root list gives one row per object instead of a single JSON array, that would be whole in the
	// memory of PostgreSQL.
	stream bool
}

func (b *builder) w(parts ...string) {
	for _, p := range parts {
		b.sql.WriteString(p)
	}
}

func (b *builder) arg(v any) string {
	b.args = append(b.args, v)
	return "$" + strconv.Itoa(len(b.args))
}

// col is the value of f in the row a.
func col(a string, f *model.Field) string {
	if f.Coalesce == nil {
		return a + "." + quote(f.Name)
	}
	parts := make([]string, len(f.Coalesce))
	for i, g := range f.Coalesce {
		parts[i] = col(a, g)
	}
	return "coalesce(" + strings.Join(parts, ", ") + ")"
}

func (b *builder) alias() string {
	b.n++
	return "t" + strconv.Itoa(b.n)
}

func (b *builder) fail(format string, args ...any) {
	if b.err == nil {
		b.err = fmt.Errorf(format, args...)
	}
}

// Query returns the statement that reads n: one row for each object, or a single row for an aggregate.
func (l *Layout) Query(n *plan.Node) (string, []any, error) {
	if n.Aggregate != nil && n.Denied {
		return "SELECT NULL::json", nil, nil
	}
	b := &builder{l: l, stream: n.Aggregate == nil && len(n.Type.Members) > 0}
	if !b.stream {
		b.w("SELECT ")
	}
	b.list(n, func(t *model.Type, a string) string { return " FROM " + quote(t.Name) + " " + a + " WHERE true" }, nil)
	return b.sql.String(), b.args, b.err
}

// list writes a scalar subquery: the JSON array of the objects of n. from gives the rows of a member, up to a first
// condition. With one, a relation to a single node, it is the object itself.
func (b *builder) list(n *plan.Node, from func(t *model.Type, alias string) string, one *model.Field) {
	if n.Aggregate != nil && len(n.Type.Members) > 0 {
		b.aggregate(n, from)
		return
	}
	members := n.Type.Members
	if len(members) == 0 {
		b.w("NULL::json")
		return
	}
	src := b.alias()
	if one != nil && len(members) == 1 {
		b.w("(SELECT ")
		b.object(n, members[0], src)
		b.rows(n, members[0], src, from)
		if b.l.links[one].kind != ownColumn { // else it is found by its uid
			b.w(" ORDER BY ", src, ".uid LIMIT 1")
		}
		b.w(")")
		return
	}
	stream := b.stream
	b.stream = false
	row := b.alias()
	if stream {
		b.w("SELECT ")
	} else if one != nil {
		b.w("(SELECT ", row, ".j FROM (SELECT ")
	} else {
		b.w("(SELECT json_agg(", row, ".j) FROM (SELECT ")
	}
	var key func(j int) string
	if len(members) == 1 {
		t := members[0]
		key = func(j int) string { return col(src, t.Field(n.Order[j].Field)) }
		b.object(n, t, src)
		b.w(" AS j")
		if n.First == nil && n.Offset == nil {
			b.rows(n, t, src, from)
		} else if stream && b.lastFirst(n, t, src, from) { // it is written
		} else { // the objects are built after the sort and the page, from the few rows that are left
			a := b.alias()
			b.w(" FROM (SELECT ", a, ".uid")
			for _, c := range b.columns(n, t) {
				b.w(", ", a, ".", quote(c))
			}
			b.rows(n, t, a, from)
			b.page(n, a+".", func(j int) string { return col(a, t.Field(n.Order[j].Field)) })
			b.w(") ", src)
		}
	} else {
		key = func(j int) string { return src + ".o" + strconv.Itoa(j) }
		b.w("CASE ", src, ".m")
		for i, t := range members {
			a := b.alias()
			b.w(" WHEN ", strconv.Itoa(i), " THEN (SELECT ")
			b.object(n, t, a)
			b.w(" FROM ", quote(t.Name), " ", a, " WHERE ", a, ".uid = ", src, ".uid)")
		}
		b.w(" END AS j FROM (")
		for i, t := range members {
			if i > 0 {
				b.w(" UNION ALL ")
			}
			a := b.alias()
			b.w("SELECT ", strconv.Itoa(i), " AS m, ", a, ".uid")
			for j, o := range n.Order {
				b.w(", ", col(a, t.Field(o.Field)), " AS o", strconv.Itoa(j))
			}
			b.rows(n, t, a, from)
		}
		b.page(n, "", func(j int) string { return "o" + strconv.Itoa(j) })
		b.w(") ", src)
	}
	// also when the page is sorted: only the outer order is certain to reach json_agg
	b.w(" ORDER BY ")
	b.keys(n, src+".", key)
	if stream {
		return
	}
	b.w(") ", row)
	if one != nil {
		b.w(" LIMIT 1")
	}
	b.w(")")
}

// lastFirst writes the page of n when its first key is in descending order. An index has the nulls at its end, so read
// backwards it starts with them, and these pages want them last: PostgreSQL would read and sort the whole table. Here it
// reads the values backwards, and the nodes without a value only if they are not enough. It returns false, and writes
// nothing, when there is no such index or no end to the page.
func (b *builder) lastFirst(n *plan.Node, t *model.Type, src string, from func(t *model.Type, alias string) string) bool {
	if n.First == nil || len(n.Order) == 0 || !n.Order[0].Desc || !ordered(t.Field(n.Order[0].Field)) {
		return false
	}
	most := *n.First
	if n.Offset != nil {
		if *n.Offset > math.MaxInt64-most {
			return false
		}
		most += *n.Offset
	}
	first := t.Field(n.Order[0].Field)
	keys := func(a string, order []plan.Order) {
		b.keys(&plan.Node{Order: order}, a+".", func(j int) string { return col(a, t.Field(order[j].Field)) })
	}
	part := func() (a string) {
		a = b.alias()
		b.w("SELECT ", a, ".uid")
		for _, c := range b.columns(n, t) {
			b.w(", ", a, ".", quote(c))
		}
		b.rows(n, t, a, from)
		return a
	}
	found, all := b.alias(), b.alias()
	limit := b.arg(most)
	b.w(" FROM (WITH ", found, " AS (")
	a := part()
	b.w(" AND ", col(a, first), " IS NOT NULL ORDER BY ", col(a, first), " DESC, ")
	keys(a, n.Order[1:])
	b.w(" LIMIT ", limit, ") SELECT * FROM (SELECT * FROM ", found, " UNION ALL (")
	a = part()
	b.w(" AND ", col(a, first), " IS NULL AND (SELECT count(*) FROM ", found, ") < ", limit, " ORDER BY ")
	keys(a, n.Order[1:])
	b.w(" LIMIT ", limit, ")) ", all)
	b.page(n, all+".", func(j int) string { return col(all, t.Field(n.Order[j].Field)) })
	b.w(") ", src)
	return true
}

// rows writes FROM and WHERE for the nodes of n that are of the type t.
func (b *builder) rows(n *plan.Node, t *model.Type, a string, from func(t *model.Type, alias string) string) {
	b.w(from(t, a), " AND ")
	b.filter(n.Filter, t, a)
	b.cascade(n, t, a)
}

// columns are the columns of t that object and the sort of n read, without the uid.
func (b *builder) columns(n *plan.Node, t *model.Type) []string {
	var out []string
	var add func(f *model.Field)
	add = func(f *model.Field) {
		name := f.Name
		switch {
		case f.Coalesce != nil:
			for _, g := range f.Coalesce {
				add(g)
			}
			return
		case f.Kind == model.UID:
			return
		case f.Kind == model.Link:
			k := b.l.links[f]
			if k.kind != ownColumn {
				return
			}
			name = k.column
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, f := range n.Fields {
		if !f.Typename && f.For(t) {
			add(t.Field(f.Def.Name))
		}
	}
	for _, o := range n.Order {
		add(t.Field(o.Field))
	}
	return out
}

// maxValues is the number of values of an array before the rest goes to an array of its own, the last value of this
// one: a function of PostgreSQL takes 100 arguments.
const maxValues = 90

// array writes a JSON array of n values.
func (b *builder) array(n int, value func(i int)) {
	b.w("json_build_array(")
	for i := range n {
		if i > 0 {
			b.w(", ")
			if i%maxValues == 0 {
				b.w("json_build_array(")
			}
		}
		value(i)
	}
	b.w(strings.Repeat(")", 1+max(0, n-1)/maxValues))
}

// computed are the values of an aggregate. col gives the column of the value i.
func computed(n *plan.Node, col func(i int) string) (values []string) {
	for i, g := range n.Aggregate {
		switch g.Func {
		case "":
		case "count":
			values = append(values, "count(*)")
		case "avg":
			values = append(values, "avg("+col(i)+"::float8)") // Dgraph divides floats, and a numeric would have other digits
		default:
			values = append(values, g.Func+"("+col(i)+")")
		}
	}
	return values
}

// aggregate writes a scalar subquery: one object of values computed over the nodes of n.
func (b *builder) aggregate(n *plan.Node, from func(t *model.Type, alias string) string) {
	src := b.alias()
	values := computed(n, func(i int) string { return src + ".a" + strconv.Itoa(i) })
	if n.Denied {
		b.w("(SELECT ")
		b.array(len(values), func(int) { b.w("NULL") })
		b.w(")")
		return
	}
	b.w("(SELECT ")
	b.array(len(values), func(i int) { b.w(values[i]) })
	b.w(" FROM (")
	for i, t := range n.Type.Members {
		if i > 0 {
			b.w(" UNION ALL ")
		}
		a := b.alias()
		b.w("SELECT ", a, ".uid")
		for j, g := range n.Aggregate {
			if g.Def != nil {
				b.w(", ", col(a, t.Field(g.Def.Name)), " AS a", strconv.Itoa(j))
			}
		}
		b.w(from(t, a), " AND ")
		b.filter(n.Filter, t, a)
	}
	// one row even when no value is computed (__typename alone)
	b.w(") ", src, " HAVING true)")
}

// cascade writes the conditions of @cascade: the node has a value for each required field. A page does not
// count here, but an offset that leaves nothing does.
func (b *builder) cascade(n *plan.Node, t *model.Type, a string) {
	for _, f := range n.Fields {
		if !f.Required || f.Def.Kind == model.UID {
			continue
		}
		b.w(" AND ")
		def := t.Field(f.Def.Name)
		if def == nil || !f.For(t) && def.Predicate != f.Def.Predicate {
			b.w("false") // a field of a fragment on another type: Dgraph wants it on every node
			return
		}
		if def.Kind != model.Link {
			b.has(def, a)
			continue
		}
		var offset int64
		if f.Child.Offset != nil {
			offset = *f.Child.Offset
		}
		b.w("(")
		for i, target := range def.Target.Members {
			ta := b.alias()
			switch {
			case offset > 0 && i > 0:
				b.w(" + ")
			case i > 0:
				b.w(" OR ")
			}
			if offset > 0 {
				b.w("(SELECT count(*)")
			} else {
				b.w("EXISTS (SELECT 1")
			}
			b.w(b.targets(def, a, target, ta), " AND ")
			b.filter(f.Child.Filter, target, ta)
			b.cascade(f.Child, target, ta)
			for _, g := range f.Child.Aggregate {
				if g.Required {
					b.w(" AND ")
					b.has(target.Field(g.Def.Name), ta)
				}
			}
			b.w(")")
		}
		if len(def.Target.Members) == 0 {
			b.w("false")
		}
		b.w(")")
		if offset > 0 {
			b.w(" > ", b.arg(offset))
		}
	}
}

// page writes the sort and the limits of n, if it has any.
func (b *builder) page(n *plan.Node, prefix string, col func(int) string) {
	if n.First == nil && n.Offset == nil {
		return
	}
	b.w(" ORDER BY ")
	if n.First != nil && *n.First < 0 {
		b.w(prefix, "uid DESC LIMIT ", b.arg(-*n.First))
		return
	}
	b.keys(n, prefix, col)
	if n.First != nil {
		b.w(" LIMIT ", b.arg(*n.First))
	}
	if n.Offset != nil {
		b.w(" OFFSET ", b.arg(*n.Offset))
	}
}

// keys writes the sort keys. The uid is always the last one, like in Dgraph, so that pages are stable.
func (b *builder) keys(n *plan.Node, prefix string, col func(int) string) {
	for j, o := range n.Order {
		b.w(col(j))
		if o.Desc {
			b.w(" DESC")
		}
		b.w(" NULLS LAST, ")
	}
	b.w(prefix, "uid")
}

// object writes the values of one row of t, after the name of t when n may have others.
func (b *builder) object(n *plan.Node, t *model.Type, a string) {
	var values []func()
	together, groups := b.together(n, t)
	if len(n.Type.Members) > 1 {
		values = append(values, func() { b.w("'", t.Name, "'") })
	}
	for _, f := range n.Fields {
		if f.Typename || !f.For(t) {
			continue
		}
		def := t.Field(f.Def.Name) // the same field, as this member stores it
		if value := together[f]; value != "" {
			values = append(values, func() { b.w(value) })
			continue
		}
		values = append(values, func() {
			switch def.Kind {
			case model.UID:
				b.w("'0x' || to_hex(", a, ".uid)")
			case model.Scalar:
				b.w(col(a, def))
			case model.Link:
				one := def
				if def.List {
					one = nil
				}
				b.list(f.Child, func(target *model.Type, ta string) string { return b.targets(def, a, target, ta) }, one)
			}
		})
	}
	if len(groups) == 0 {
		b.array(len(values), func(i int) { values[i]() })
		return
	}
	b.w("(SELECT ")
	b.array(len(values), func(i int) { values[i]() })
	b.w(" FROM ")
	for i, g := range groups {
		if i > 0 {
			b.w(", ")
		}
		b.w("(SELECT ")
		target, ta := g.def.Target.Members[0], b.alias()
		for j, f := range g.fields {
			if j > 0 {
				b.w(", ")
			}
			list := computed(f.Child, func(i int) string { return col(ta, target.Field(f.Child.Aggregate[i].Def.Name)) })
			b.array(len(list), func(i int) {
				b.w(list[i])
				if !everything(f.Child.Filter) {
					b.w(" FILTER (WHERE ")
					b.filter(f.Child.Filter, target, ta)
					b.w(")")
				}
			})
			b.w(" AS v", strconv.Itoa(j))
		}
		b.w(b.targets(g.def, a, target, ta), ") ", g.alias)
	}
	b.w(")")
}

// bundle is several aggregates over one relation.
type bundle struct {
	def    *model.Field
	fields []*plan.Field
	alias  string
}

// together finds the aggregates that one read of a relation can give: a page often counts the same nodes in several ways.
// One of them must read all the nodes, or else each filter may be faster alone, with its index. For the same reason, the
// filters of the others are only those that take no time on a row. It returns the value of each of these fields.
func (b *builder) together(n *plan.Node, t *model.Type) (values map[*plan.Field]string, groups []*bundle) {
	var all []*bundle
	for _, f := range n.Fields {
		if f.Typename || !f.For(t) || f.Child == nil || f.Child.Aggregate == nil || f.Child.Denied {
			continue
		}
		def := t.Field(f.Def.Name)
		if len(def.Target.Members) != 1 || !b.quick(f.Child.Filter, def.Target.Members[0]) ||
			!slices.ContainsFunc(f.Child.Aggregate, func(g *plan.Aggregate) bool { return g.Func != "" }) {
			continue
		}
		i := slices.IndexFunc(all, func(g *bundle) bool { return g.def == def })
		if i < 0 {
			i = len(all)
			all = append(all, &bundle{def: def})
		}
		all[i].fields = append(all[i].fields, f)
	}
	for _, g := range all {
		if len(g.fields) < 2 || !slices.ContainsFunc(g.fields, func(f *plan.Field) bool { return everything(f.Child.Filter) }) {
			continue
		}
		if values == nil {
			values = map[*plan.Field]string{}
		}
		g.alias = b.alias()
		for j, f := range g.fields {
			values[f] = g.alias + ".v" + strconv.Itoa(j)
		}
		groups = append(groups, g)
	}
	return values, groups
}

// everything recognizes the filter that keeps all the nodes.
func everything(e plan.Expr) bool {
	and, ok := e.(plan.And)
	return e == nil || ok && !slices.ContainsFunc(and, func(x plan.Expr) bool { return !everything(x) })
}

// quick recognizes the filters that take no time once the row of the node is there.
func (b *builder) quick(e plan.Expr, t *model.Type) bool {
	all := func(l []plan.Expr) bool {
		return !slices.ContainsFunc(l, func(x plan.Expr) bool { return !b.quick(x, t) })
	}
	switch e := e.(type) {
	case nil:
		return true
	case plan.And:
		return all(e)
	case plan.Or:
		return all(e)
	case plan.Not:
		return b.quick(e.X, t)
	case plan.Has:
		f := t.Field(e.Field)
		return f != nil && (f.Kind != model.Link || b.l.links[f].kind == ownColumn)
	case plan.Compare:
		f := t.Field(e.Field)
		return f != nil && !f.List && f.Geo == "" && slices.Contains([]string{"eq", "in", "lt", "le", "gt", "ge", "between"}, e.Op)
	}
	return false
}

// targets reads the rows of target that f links to a row of src, up to the condition of the relation. It joins the
// link table instead of looking into it with IN: PostgreSQL then sees one join per level, whatever the depth, and
// finds good plans.
func (b *builder) targets(f *model.Field, src string, target *model.Type, dst string) string {
	from := " FROM " + quote(target.Name) + " " + dst
	switch k := b.l.links[f]; k.kind {
	case ownColumn:
		return from + " WHERE " + dst + ".uid = " + src + "." + quote(k.column)
	case targetColumn:
		return from + " WHERE " + dst + "." + quote(k.column) + " = " + src + ".uid"
	default:
		link := b.alias()
		return fmt.Sprintf("%s, %s %s WHERE %s.%s = %s.uid AND %s.uid = %s.%s", from, quote(short(k.table)), link,
			link, k.src, src, dst, link, k.dst)
	}
}

// filter writes a condition on a row of t. A missing value gives NULL, which a WHERE takes as false; Not
// turns it into true, like Dgraph, where `not` keeps the nodes that lack the field.
func (b *builder) filter(e plan.Expr, t *model.Type, a string) {
	group := func(l []plan.Expr, op, empty string) {
		if len(l) == 0 {
			b.w(empty)
			return
		}
		b.w("(")
		for i, x := range l {
			if i > 0 {
				b.w(op)
			}
			b.filter(x, t, a)
		}
		b.w(")")
	}
	switch e := e.(type) {
	case nil:
		b.w("true")
	case plan.And:
		group(e, " AND ", "true")
	case plan.Or:
		group(e, " OR ", "false")
	case plan.Not:
		if h, ok := e.X.(plan.Has); ok && b.hasNot(t.Field(h.Field), a) {
			return
		}
		b.w("(")
		b.filter(e.X, t, a)
		b.w(") IS NOT TRUE")
	case plan.UIDs:
		ids := make([]int64, len(e))
		for i, id := range e {
			ids[i] = int64(id)
		}
		b.w(a, ".uid = ANY(", b.arg(ids), ")")
	case plan.ByType:
		if x, ok := e[t.Name]; ok {
			b.filter(x, t, a)
		} else {
			b.w("false")
		}
	case plan.Matches:
		b.w("(")
		b.filter(e.Filter, t, a)
		b.cascade(e.Node, t, a)
		b.w(")")
	case plan.Has:
		b.has(t.Field(e.Field), a)
	case plan.Compare:
		b.compare(e, t.Field(e.Field), a)
	default:
		b.fail("unknown filter %T", e)
	}
}

func (b *builder) has(f *model.Field, a string) {
	switch {
	case f == nil:
		b.fail("has: unknown field")
	case f.Kind == model.UID:
		b.w("true")
	case f.Kind == model.Scalar && f.List:
		b.w("cardinality(", col(a, f), ") > 0")
	case f.Kind == model.Scalar:
		b.w(col(a, f), " IS NOT NULL")
	default:
		b.w("(")
		for i, t := range f.Target.Members {
			if i > 0 {
				b.w(" OR ")
			}
			ta := b.alias()
			b.w("EXISTS (SELECT 1", b.targets(f, a, t, ta), ")")
		}
		b.w(")")
	}
}

// hasNot writes the opposite of has in a form that PostgreSQL can answer with an index: a join for NOT EXISTS, that it does
// not find behind IS NOT TRUE. Neither form is ever NULL. It returns false when it has nothing better.
func (b *builder) hasNot(f *model.Field, a string) bool {
	switch {
	case f == nil || f.Kind == model.UID || f.Kind == model.Scalar && f.List:
		return false
	case f.Kind == model.Scalar:
		b.w(col(a, f), " IS NULL")
	default:
		b.w("(")
		for i, t := range f.Target.Members {
			if i > 0 {
				b.w(" AND ")
			}
			ta := b.alias()
			b.w("NOT EXISTS (SELECT 1", b.targets(f, a, t, ta), ")")
		}
		b.w(")")
	}
	return true
}

var operators = map[string]string{"lt": "<", "le": "<=", "gt": ">", "ge": ">="}

func (b *builder) compare(e plan.Compare, f *model.Field, a string) {
	if f.Geo != "" {
		b.geo(e, f, a)
		return
	}
	if t, ok := textFilters[e.Op]; ok {
		if f.Coalesce != nil {
			b.fail("%s: the filter %s is not supported on several languages", f, e.Op)
			return
		}
		list := queryWords(t.index, fmt.Sprint(e.Args[0]))
		if len(list) == 0 { // nothing to look for finds nothing, even with allof
			b.w("false")
			return
		}
		column := a + "." + quote(textColumn(f, t.index))
		if !t.all {
			b.w(column, " && ", b.arg(slices.Concat(list...)), "::text[]")
			return
		}
		var all []string // the words with a single form
		b.w("(")
		sep := ""
		for _, forms := range list {
			if len(forms) == 1 {
				all = append(all, forms[0])
				continue
			}
			b.w(sep, column, " && ", b.arg(forms), "::text[]")
			sep = " AND "
		}
		if len(all) > 0 {
			b.w(sep, column, " @> ", b.arg(all), "::text[]")
		}
		b.w(")")
		return
	}
	col := col(a, f)
	vals := make([]any, len(e.Args))
	for i, v := range e.Args {
		if e.Op == "regexp" {
			vals[i] = v
			continue
		}
		var err error
		if vals[i], err = value(f, v); err != nil {
			b.fail("%s: %v", f, err)
			return
		}
	}
	if f.List && e.Op != "eq" && e.Op != "in" {
		v := b.alias()
		b.w("EXISTS (SELECT 1 FROM unnest(", col, ") ", v, "(v) WHERE ")
		defer b.w(")")
		col = v + ".v"
	}
	cast := "::" + strings.Fields(columnTypes[f.Scalar])[0]
	if f.Scalar == "Float" {
		cast = "::float8"
	}
	switch e.Op {
	case "eq", "in":
		list := b.arg(typed(f, vals)) + cast + "[]"
		if f.List {
			b.w(col, " && ", list)
		} else if len(vals) == 1 {
			b.args[len(b.args)-1] = vals[0]
			b.w(col, " = $", strconv.Itoa(len(b.args)), cast)
		} else {
			b.w(col, " = ANY(", list, ")")
		}
	case "lt", "le", "gt", "ge":
		b.w(col, " ", operators[e.Op], " ", b.arg(vals[0]), cast)
	case "between":
		b.w(col, " BETWEEN ", b.arg(vals[0]), cast, " AND ", b.arg(vals[1]), cast)
	case "regexp":
		// /pattern/flags
		s := fmt.Sprint(vals[0])
		end := strings.LastIndexByte(s, '/')
		if len(s) < 2 || s[0] != '/' || end == 0 || strings.Trim(s[end+1:], "i") != "" {
			b.fail("%s: %q is not a regular expression like /pattern/ or /pattern/i", f, s)
			return
		}
		op := " ~ "
		if end+1 < len(s) {
			op = " ~* "
		}
		b.w(col, op, b.arg(s[1:end]))
	default:
		b.fail("%s: the filter %s is not supported yet", f, e.Op)
	}
}

// value converts a GraphQL value to the Go type of the column.
func value(f *model.Field, v any) (any, error) {
	s := fmt.Sprint(v)
	switch f.Scalar {
	case "Int", "Int64":
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			if fl, ferr := strconv.ParseFloat(s, 64); ferr == nil && fl == float64(int64(fl)) {
				return int64(fl), nil
			}
		}
		return n, err
	case "Float":
		if n, ok := v.(json.Number); ok {
			return n.Float64()
		}
		if n, ok := v.(float64); ok {
			return n, nil
		}
		return strconv.ParseFloat(s, 64)
	case "Boolean":
		return strconv.ParseBool(s)
	case "DateTime":
		return x.ParseTime(s)
	case "Geo":
		return json.Marshal(v)
	case model.Password:
		return hashPassword(s)
	}
	return s, nil
}

// typed turns values into a slice that the driver can send as an array.
func typed(f *model.Field, vals []any) any {
	switch f.Scalar {
	case "Int", "Int64":
		return convert[int64](vals)
	case "Float":
		return convert[float64](vals)
	case "Boolean":
		return convert[bool](vals)
	case "DateTime":
		return convert[time.Time](vals)
	}
	return convert[string](vals)
}

func convert[T any](vals []any) []T {
	out := make([]T, len(vals))
	for i, v := range vals {
		out[i] = v.(T)
	}
	return out
}
