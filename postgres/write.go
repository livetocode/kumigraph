package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

// node is a stored node.
type node struct {
	uid int64
	t   *model.Type // an object type
}

// ref names a node by the value of an @id field, or by its uid when field is empty.
type ref struct {
	t     *model.Type
	field string
	value string
}

// writer applies one mutation, in two passes like Dgraph (graphql/resolve/mutation_rewriter.go):
//   - scan reads the whole input and finds the nodes that it names, then resolve looks for them in the
//     database, all together;
//   - rewrite decides for each object between a new node and a reference, and queues the writes, that flush
//     sends together.
type writer struct {
	ctx  context.Context
	tx   *transaction
	l    *Layout
	name string // of the mutation, for the errors
	// access has the rules of @auth. taken are the links that it must check before they go (access.go).
	access    *plan.Access
	taken     map[*model.Field]*pairs
	forbidden map[int64]bool // the nodes that an upsert may not update

	roots   []node // the nodes of the payload
	numUids int

	defs    map[ref]map[string]any // the definition of each node: the object that says the most
	top     map[ref]bool           // seen as an input, not below another one
	exist   map[ref]node
	unique  map[ref]bool // the values of @id(interface: true) that are taken, by interface
	args    map[ref]any  // the value of the ref, typed for the driver
	objects int          // how many nodes may be created
	uids    []int64      // reserved for them

	// The links wait for the nodes: a relation may be a column of a node that is created later.
	nodes, links pgx.Batch
	// last are the writes that are ready. They wait for the read of the payload and for the commit, to go with them.
	last pgx.Batch
	// news are the nodes to create, by uid. A relation that is one of their columns goes in the same INSERT: an UPDATE
	// just after would write the row, and an entry in each of its indexes, a second time.
	news    map[int64]*insert
	newUIDs []int64 // their order
	// pairs and moves are the links to make since the last unlink, all together.
	pairs map[string]*pairs          // rows of link tables, by statement
	moves map[string]map[int64]int64 // columns of existing nodes, by statement: uid -> target
	// recut are the lists of the roots that lost a value: the words of what is left are cut again.
	recut []*model.Field
	// long are the columns, by table, that get a text that may not fit in an index.
	long map[[2]string]bool
}

func newWriter(ctx context.Context, l *Layout, m schema.Mutation, access *plan.Access) *writer {
	return &writer{ctx: ctx, l: l, name: m.Name(), access: access, taken: map[*model.Field]*pairs{}, forbidden: map[int64]bool{}, defs: map[ref]map[string]any{}, top: map[ref]bool{},
		exist: map[ref]node{}, unique: map[ref]bool{}, args: map[ref]any{}, news: map[int64]*insert{},
		pairs: map[string]*pairs{}, moves: map[string]map[int64]int64{}, long: map[[2]string]bool{}}
}

func (w *writer) refuse(format string, args ...any) error {
	return x.GqlErrorf("couldn't rewrite mutation %s because failed to rewrite mutation payload because %s",
		w.name, fmt.Sprintf(format, args...))
}

func (w *writer) mutate(m schema.Mutation) error {
	t := w.l.Model.Types[m.MutatedType().Name()]
	if t == nil {
		return fmt.Errorf("%s: unknown type", m.Name())
	}
	var err error
	switch m.MutationType() {
	case schema.AddMutation:
		upsert, _ := m.ArgValue(schema.UpsertArgName).(bool)
		in, ok := m.ArgValue(schema.InputArgName).([]any)
		if !ok {
			in = []any{m.ArgValue(schema.InputArgName)}
		}
		err = w.add(t, in, upsert)
	case schema.UpdateMutation:
		err = w.update(t, m.ArgValue(schema.InputArgName).(map[string]any))
	case schema.DeleteMutation:
		filter, _ := m.ArgValue(schema.FilterArgName).(map[string]any)
		if w.roots, err = w.find(t, filter, plan.Delete); err == nil {
			w.numUids = len(w.roots)
			w.delete()
		}
	default:
		return fmt.Errorf("%s: this kind of mutation is not supported yet", m.Name())
	}
	if err != nil {
		return err
	}
	if err := w.checkTaken(); err != nil {
		return err
	}
	w.queue()
	for _, f := range w.recut {
		if err := w.cutAgain(f); err != nil {
			return err
		}
	}
	return w.checkNew()
}

// send runs the writes that are ready, for what must see them before the end.
func (w *writer) send() error {
	b := w.last
	w.last = pgx.Batch{}
	return w.tx.send(w.ctx, &b)
}

func (w *writer) cutAgain(f *model.Field) error {
	if err := w.send(); err != nil {
		return err
	}
	for _, n := range w.roots {
		var texts []string
		err := w.tx.QueryRow(w.ctx, "SELECT coalesce("+quote(f.Name)+", '{}') FROM "+quote(n.t.Name)+" WHERE uid = $1", n.uid).Scan(&texts)
		if err != nil {
			return err
		}
		for _, kind := range textIndexes(f) {
			w.last.Queue("UPDATE "+quote(n.t.Name)+" SET "+quote(textColumn(f, kind))+" = $1 WHERE uid = $2", words(kind, texts...), n.uid)
		}
	}
	return nil
}

// queue makes the writes ready. The new nodes are first: an upsert may name again, and change, a node that it creates.
func (w *writer) queue() {
	for _, uid := range w.newUIDs {
		n := w.news[uid]
		marks := make([]string, len(n.cols))
		for i := range marks {
			marks[i] = "$" + strconv.Itoa(i+1)
		}
		w.last.Queue("INSERT INTO "+quote(n.t.Name)+" ("+strings.Join(n.cols, ", ")+") VALUES ("+strings.Join(marks, ", ")+")", n.args...)
	}
	w.queueLinks()
	w.last.QueuedQueries = slices.Concat(w.last.QueuedQueries, w.nodes.QueuedQueries, w.links.QueuedQueries)
}

func (w *writer) add(t *model.Type, in []any, upsert bool) error {
	for _, o := range in {
		if err := w.scan(t, o.(map[string]any), nil); err != nil {
			return err
		}
	}
	if err := w.resolve(); err != nil {
		return err
	}
	if upsert {
		if err := w.lock(t, in); err != nil {
			return err
		}
	}
	var refused x.GqlErrorList // for all the objects, as Dgraph
	refuse := func(err error) error {
		var e *x.GqlError
		if errors.As(err, &e) {
			refused = append(refused, e)
			return nil
		}
		return err
	}
	for _, o := range in {
		obj := o.(map[string]any)
		n, at, err := w.existing(t, obj, !upsert)
		switch {
		case err != nil:
		case n.uid == 0:
			n, err = w.create(t, obj, nil)
		case !upsert:
			err = w.refuse("%sid %s already exists for field %s inside type %s", w.debug(t), at.value, at.field, t.Name)
		case w.forbidden[n.uid]:
			continue // like Dgraph, which says nothing
		default:
			err = w.set([]node{n}, t, obj)
		}
		if err != nil {
			if err = refuse(err); err != nil {
				return err
			}
		}
		w.roots = append(w.roots, n)
	}
	if refused != nil {
		return refused
	}
	return nil
}

// lock takes the nodes that an upsert updates, always in the same order: two batches that share nodes wait
// for each other instead of blocking each other.
func (w *writer) lock(t *model.Type, in []any) error {
	var uids []int64
	for _, o := range in {
		n, _, err := w.existing(t, o.(map[string]any), false)
		if err != nil {
			return err
		}
		if n.uid != 0 {
			uids = append(uids, n.uid)
		}
	}
	if len(uids) == 0 {
		return nil
	}
	allowed, err := w.locked(t, uids)
	if err != nil {
		return err
	}
	for _, uid := range uids {
		w.forbidden[uid] = !slices.Contains(allowed, uid)
	}
	return nil
}

func (w *writer) update(t *model.Type, in map[string]any) error {
	set, _ := in["set"].(map[string]any)
	remove, _ := in["remove"].(map[string]any)
	if len(set) == 0 && len(remove) == 0 {
		return nil
	}
	patches := []map[string]any{set, remove}
	for _, p := range patches {
		if err := w.scan(t, p, nil); err != nil {
			return err
		}
	}
	w.objects -= len(patches) // they are not new nodes
	if err := w.resolve(); err != nil {
		return err
	}
	for _, p := range patches {
		if n, at, err := w.existing(t, p, true); err != nil {
			return err
		} else if n.uid != 0 {
			return w.refuse("%sid %s already exists for field %s inside type %s", w.debug(t), at.value, at.field, t.Name)
		}
	}
	if len(w.refs(t, remove)) > 0 { // Dgraph checks it like a new node
		if err := w.complete(t, remove, nil); err != nil {
			return err
		}
	}
	filter, _ := in["filter"].(map[string]any)
	var err error
	if w.roots, err = w.find(t, filter, plan.Update); err != nil {
		return err
	}
	if len(w.roots) == 0 { // the objects must still be valid
		nobody := []node{{0, t.Members[0]}}
		if err = w.set(nobody, t, set); err == nil {
			err = w.remove(nobody, t, remove)
		}
		w.nodes, w.links, w.recut, w.numUids = pgx.Batch{}, pgx.Batch{}, nil, 0
		w.news, w.newUIDs = nil, nil
		clear(w.pairs)
		clear(w.moves)
		clear(w.taken)
		return err
	}
	if len(w.refs(t, set)) > 0 && len(w.roots) > 1 {
		return x.GqlErrorf("mutation %s failed because %sonly one node is allowed in the filter while updating fields"+
			" with @id directive", w.name, w.debug(t))
	}
	if err = w.set(w.roots, t, set); err != nil {
		return err
	}
	w.numUids = len(w.roots) // not the nodes that set created
	return w.remove(w.roots, t, remove)
}

// find locks the nodes that match a filter, among the ones that the action do is allowed on.
func (w *writer) find(t *model.Type, filter map[string]any, do plan.Action) ([]node, error) {
	e, err := plan.Filter(t, filter)
	if err != nil {
		return nil, err
	}
	g, err := w.access.Guard(t, do)
	if err != nil {
		return nil, err
	}
	e = plan.And{orTrue(g.Expr), orTrue(e)}
	var out []node
	for _, mt := range t.Members {
		b := &builder{l: w.l}
		b.w("SELECT uid FROM ", quote(mt.Name), " a WHERE ")
		b.filter(e, mt, "a")
		b.w(" ORDER BY uid FOR UPDATE")
		if b.err != nil {
			return nil, b.err
		}
		uids, err := w.uidsOf(b)
		if err != nil {
			return nil, err
		}
		for _, uid := range uids {
			out = append(out, node{uid, mt})
		}
	}
	return out, nil
}

// uidsOf runs a statement that gives uids.
func (w *writer) uidsOf(b *builder) (uids []int64, err error) {
	var one pgx.Batch
	one.Queue(b.sql.String(), b.args...).Query(func(rows pgx.Rows) (err error) {
		uids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
		return err
	})
	return uids, w.tx.send(w.ctx, &one)
}

// delete removes the roots and their relations. A column that still holds the uid of a deleted node is
// harmless: the reads join the node itself, and a uid is never given twice.
func (w *writer) delete() {
	byType := map[*model.Type][]int64{}
	for _, n := range w.roots {
		byType[n.t] = append(byType[n.t], n.uid)
	}
	for t, uids := range byType {
		for _, f := range t.Fields {
			if k := w.l.links[f]; f.Kind == model.Link && k.kind == linkTable {
				w.last.Queue("DELETE FROM "+quote(short(k.table))+" WHERE "+k.src+" = ANY($1)", uids)
			}
		}
		w.last.Queue("DELETE FROM "+quote(t.Name)+" WHERE uid = ANY($1)", uids)
	}
}

func sortedKeys(obj map[string]any) []string {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// refs returns the names that obj gives to its node.
func (w *writer) refs(t *model.Type, obj map[string]any) []ref {
	var out []ref
	for _, f := range t.Fields {
		if v := obj[f.Name]; f.XID && v != nil {
			out = append(out, ref{t, f.Name, fmt.Sprint(v)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].field < out[j].field }) // the order of the errors in Dgraph
	return out
}

// uidRef returns the name that obj gives by its ID! field, if any.
func (w *writer) uidRef(t *model.Type, obj map[string]any) (ref, bool) {
	for _, f := range t.Fields {
		if v := obj[f.Name]; f.Kind == model.UID && v != nil {
			return ref{t, "", fmt.Sprint(v)}, true
		}
	}
	return ref{}, false
}

// scan is the first pass on an object. from is the relation that leads to it, nil for an input.
func (w *writer) scan(t *model.Type, obj map[string]any, from *model.Field) error {
	w.objects++
	single := from != nil && from.Inverse != nil && !from.Inverse.List
	if single {
		delete(obj, from.Inverse.Name) // it is the parent, whatever the object says
	}
	if r, ok := w.uidRef(t, obj); ok {
		id, err := strconv.ParseInt(r.value, 0, 64)
		if err != nil {
			return w.refuse("ID argument (%s) was not able to be parsed", r.value)
		}
		w.args[r] = id
		return nil
	}
	for _, r := range w.refs(t, obj) {
		if r.value == "" {
			return w.refuse("encountered an empty value for @id field `%s.%s`", t.Name, r.field)
		}
		old, seen := w.defs[r]
		if !seen {
			v, err := value(t.Field(r.field), obj[r.field])
			if err != nil {
				return w.refuse("%s.%s: %v", t.Name, r.field, err)
			}
			w.defs[r], w.top[r], w.args[r] = obj, from == nil, v
			continue
		}
		// a node is defined once, and can be named anywhere else
		if from == nil && w.top[r] || single || len(obj) > 1 && len(old) > 1 && !reflect.DeepEqual(old, obj) {
			return w.refuse("duplicate XID found: %s", r.value)
		}
		w.top[r] = w.top[r] || from == nil
		if len(old) > 1 || len(obj) == 1 {
			return nil
		}
		w.defs[r] = obj
	}
	for _, name := range sortedKeys(obj) {
		f := t.Field(name)
		if f == nil {
			return w.refuse("%s has no field %s", t.Name, name)
		}
		if f.Kind != model.Link {
			continue
		}
		children, err := w.children(f, obj[name])
		if err != nil {
			return err
		}
		for _, c := range children {
			if err := w.scan(c.t, c.obj, f); err != nil {
				return err
			}
		}
	}
	return nil
}

type insert struct {
	t    *model.Type
	cols []string
	args []any
}

func (i *insert) set(col string, v any) {
	if at := slices.Index(i.cols, col); at >= 0 {
		i.args[at] = v
		return
	}
	i.cols, i.args = append(i.cols, col), append(i.args, v)
}

type pairs struct{ src, dst []int64 }

type child struct {
	t   *model.Type
	obj map[string]any
}

// children returns the objects of the relation f. One of a union says its type: {dogRef: {...}}.
func (w *writer) children(f *model.Field, v any) ([]child, error) {
	var out []child
	_, isList := v.([]any)
	for i, obj := range objects(v) {
		if !f.Target.Union {
			out = append(out, child{f.Target, obj})
			continue
		}
		if len(obj) != 1 {
			at := ""
			if isList {
				at = fmt.Sprintf(" index `%d`", i)
			}
			return nil, w.refuse("value for field `%s` in type `%s`%s must have exactly one child, found %d children",
				f.Name, f.Parent.Name, at, len(obj))
		}
		for _, mt := range f.Target.Members {
			if o, ok := obj[strings.ToLower(mt.Name[:1])+mt.Name[1:]+"Ref"].(map[string]any); ok {
				out = append(out, child{mt, o})
			}
		}
	}
	return out, nil
}

// objects returns the objects of the value of a relation.
func objects(v any) []map[string]any {
	l, ok := v.([]any)
	if !ok {
		l = []any{v}
	}
	var out []map[string]any
	for _, o := range l {
		if obj, ok := o.(map[string]any); ok {
			out = append(out, obj)
		}
	}
	return out
}

// resolve finds the named nodes that exist, with one statement per table and @id field.
func (w *writer) resolve() error {
	type group struct {
		t     *model.Type
		field string
	}
	groups := map[group][]any{}
	var locks []string
	for r, arg := range w.args {
		g := group{r.t, r.field}
		groups[g] = append(groups[g], arg)
		if f := r.t.Field(r.field); f != nil && f.Unique != nil {
			locks = append(locks, f.Unique.Name+"."+f.Name+"="+r.value)
			groups[group{f.Unique, f.Name}] = append(groups[group{f.Unique, f.Name}], arg)
		}
	}
	var b pgx.Batch     // one exchange for all of them
	if len(locks) > 0 { // no index can cover several tables, so the writers of a value take turns
		b.Queue("SELECT pg_advisory_xact_lock(h) FROM (SELECT DISTINCT hashtextextended(v, 0) AS h FROM unnest($1::text[]) AS u(v) ORDER BY h) s", locks)
	}
	for g, args := range groups {
		f, col, list := g.t.Field(g.field), "uid", any(nil)
		if f == nil {
			list = convert[int64](args)
		} else {
			col, list = quote(g.field), typed(f, args)
		}
		for _, mt := range g.t.Members {
			b.Queue("SELECT uid, "+col+"::text FROM "+quote(mt.Name)+" WHERE "+col+" = ANY($1)", list).Query(func(rows pgx.Rows) error {
				var uid int64
				var v string
				_, err := pgx.ForEachRow(rows, []any{&uid, &v}, func() error {
					w.exist[ref{g.t, g.field, v}] = node{uid, mt}
					w.unique[ref{g.t, g.field, v}] = true
					return nil
				})
				return err
			})
		}
	}
	if w.objects > 0 {
		b.Queue("SELECT nextval('uid_seq') FROM generate_series(1, $1)", w.objects).Query(func(rows pgx.Rows) (err error) {
			w.uids, err = pgx.CollectRows(rows, pgx.RowTo[int64])
			return err
		})
	}
	if b.Len() == 0 {
		return nil
	}
	return w.tx.send(w.ctx, &b)
}

// existing returns the node that obj names, if there is one, and by which name. The names of two nodes are an
// error, unless any existing node is one.
func (w *writer) existing(t *model.Type, obj map[string]any, anyIsError bool) (node, ref, error) {
	if r, ok := w.uidRef(t, obj); ok {
		n, ok := w.exist[ref{t, "", fmt.Sprint(w.args[r])}]
		if !ok {
			return node{}, r, w.refuse("ID %q isn't a %s", r.value, t.Name)
		}
		return n, r, nil
	}
	var found node
	var by ref
	for _, r := range w.refs(t, obj) {
		if n, ok := w.exist[r]; ok && found.uid == 0 {
			found, by = n, r
		} else if ok && n != found && !anyIsError {
			return node{}, r, w.refuse("%smultiple nodes found for given xid values, updation not possible", w.debug(t))
		}
	}
	if found.uid != 0 {
		return found, by, nil
	}
	for _, r := range w.refs(t, obj) {
		if u := t.Field(r.field).Unique; u != nil && w.unique[ref{u, r.field, r.value}] {
			return node{}, r, w.refuse("%sid %s already exists for field %s in some other implementing type of interface %s",
				w.debug(t), r.value, r.field, u.Name)
		}
	}
	return node{}, ref{}, nil
}

// create makes a new node. from is the relation that leads to it, nil for an input.
func (w *writer) create(t *model.Type, obj map[string]any, from *model.Field) (node, error) {
	refs := w.refs(t, obj)
	if len(refs) > 0 {
		obj = w.defs[refs[0]]
	}
	for _, f := range t.Fields {
		if len(refs) == 0 && f.XID && f.NonNull {
			return node{}, w.refuse("field %s cannot be empty", f.Name)
		}
	}
	if err := w.complete(t, obj, from); err != nil {
		return node{}, err
	}
	if t.Interface {
		return node{}, w.refuse("no %s has this id, and an interface cannot be created", t.Name)
	}
	if len(w.uids) == 0 {
		return node{}, errors.New("internal error: no uid left")
	}
	n := node{w.uids[0], t}
	w.uids = w.uids[1:]
	w.numUids++
	for _, r := range refs {
		w.exist[r] = n // before the relations, that may name it
		if u := t.Field(r.field).Unique; u != nil {
			w.unique[ref{u, r.field, r.value}] = true
		}
	}
	in := &insert{t: t, cols: []string{"uid"}, args: []any{n.uid}}
	err := w.scalars(t, obj, func(f *model.Field, v any) {
		in.set(quote(f.Name), v)
		for _, kind := range textIndexes(f) {
			in.set(quote(textColumn(f, kind)), wordsOf(kind, v))
		}
	})
	if err != nil {
		return n, err
	}
	w.news[n.uid], w.newUIDs = in, append(w.newUIDs, n.uid)
	return n, w.relations([]node{n}, t, obj)
}

// complete refuses an object without a value that its type requires.
func (w *writer) complete(t *model.Type, obj map[string]any, from *model.Field) error {
	for _, f := range t.Fields {
		back := from != nil && from.Inverse != nil && from.Inverse.Name == f.Name
		if f.NonNull && f.Kind != model.UID && !back && obj[f.Name] == nil {
			return w.refuse("type %s requires a value for field %s, but no value present", t.Name, f.Name)
		}
	}
	return nil
}

// scalars gives the scalar values of obj. A null is ignored, and a list is a set.
func (w *writer) scalars(t *model.Type, obj map[string]any, each func(f *model.Field, v any)) error {
	long := func(f *model.Field, v any) {
		if text, ok := v.(string); ok && len(text) > maxIndexed {
			for _, m := range t.Members {
				w.long[[2]string{m.Name, f.Name}] = true
			}
		}
	}
	for _, name := range sortedKeys(obj) {
		f, v := t.Field(name), obj[name]
		if f.Kind != model.Scalar || v == nil || f.Coalesce != nil {
			continue
		}
		l, isList := v.([]any)
		if !f.List {
			arg, err := value(f, v)
			if err != nil && f.Scalar == model.Password {
				return x.GqlErrorf("mutation %s failed because Dgraph execution failed because %v", w.name, err)
			}
			if err != nil {
				return w.refuse("%s: %v", f, err)
			}
			long(f, arg)
			each(f, arg)
			continue
		}
		if !isList {
			l = []any{v}
		}
		vals, seen := make([]any, 0, len(l)), map[any]bool{}
		for _, e := range l {
			if e == nil {
				continue
			}
			arg, err := value(f, e)
			if err != nil {
				return w.refuse("%s: %v", f, err)
			}
			long(f, arg)
			if f.Embedding || !seen[arg] { // a vector is not a set
				seen[arg] = true
				vals = append(vals, arg)
			}
		}
		each(f, typed(f, vals))
	}
	return nil
}

// set writes the values of obj on nodes that exist. t is the type of obj, maybe an interface.
func (w *writer) set(nodes []node, t *model.Type, obj map[string]any) error {
	var sets []assignment
	args := []any{nil}
	err := w.scalars(t, obj, func(f *model.Field, v any) {
		assign := func(col, typ string, v any) {
			args = append(args, v)
			mark := "$" + strconv.Itoa(len(args))
			if f.List && !f.Embedding { // like Dgraph: the values are added to the ones that are there
				mark = fmt.Sprintf("coalesce(%[1]s, '{}') || ARRAY(SELECT v FROM unnest(%[2]s::%[3]s) AS u(v) WHERE v <> ALL(coalesce(%[1]s, '{}')))",
					col, mark, typ)
			}
			sets = append(sets, assignment{col, mark})
		}
		assign(quote(f.Name), arrayType(f), v)
		for _, kind := range textIndexes(f) {
			assign(quote(textColumn(f, kind)), "text[]", wordsOf(kind, v))
		}
	})
	if err != nil {
		return err
	}
	w.assign(nodes, sets, args)
	return w.relations(nodes, t, obj)
}

type assignment struct{ col, expr string }

// assign queues the assignments of columns, the same for all the nodes. args[0] is left for their uids.
//
// A node that has the values already is left alone: a scan that writes again what it wrote before costs a read, not a
// new version of the row in the table and in its indexes.
func (w *writer) assign(nodes []node, sets []assignment, args []any) {
	if len(sets) == 0 {
		return
	}
	set, changed := make([]string, len(sets)), make([]string, len(sets))
	for i, a := range sets {
		set[i], changed[i] = a.col+" = "+a.expr, a.col+" IS DISTINCT FROM "+a.expr
	}
	byType := map[*model.Type][]int64{}
	for _, n := range nodes {
		byType[n.t] = append(byType[n.t], n.uid)
	}
	for t, uids := range byType {
		where, first := "uid = ANY($1)", any(uids)
		if len(uids) == 1 { // PostgreSQL keeps the plan of this one, instead of making it again for each node of an upsert
			where, first = "uid = $1", uids[0]
		}
		w.nodes.Queue("UPDATE "+quote(t.Name)+" SET "+strings.Join(set, ", ")+" WHERE "+where+" AND ("+strings.Join(changed, " OR ")+")",
			append([]any{first}, args[1:]...)...)
	}
}

// remove takes the values of obj away from nodes, after set. A value that a node does not have changes
// nothing, and a null takes all the values away.
func (w *writer) remove(nodes []node, t *model.Type, obj map[string]any) error {
	var sets []assignment
	args := []any{nil}
	err := w.scalars(t, obj, func(f *model.Field, v any) {
		args = append(args, v)
		col, mark := quote(f.Name), "$"+strconv.Itoa(len(args))
		expr := "nullif(" + col + ", " + mark + ")"
		if f.List && !f.Embedding {
			expr = fmt.Sprintf("nullif(ARRAY(SELECT v FROM unnest(%s) WITH ORDINALITY AS u(v, i) WHERE v <> ALL(%s::%s) ORDER BY i), '{}')",
				col, mark, arrayType(f))
		}
		sets = append(sets, assignment{col, expr})
		for _, kind := range textIndexes(f) {
			if f.List {
				w.recut = append(w.recut, f)
				break
			}
			words := quote(textColumn(f, kind))
			sets = append(sets, assignment{words, fmt.Sprintf("CASE WHEN %s = %s THEN NULL ELSE %s END", col, mark, words)})
		}
	})
	if err != nil {
		return err
	}
	for _, name := range sortedKeys(obj) {
		f := t.Field(name)
		if l, ok := obj[name].([]any); ok && f.List && slices.Contains(l, nil) {
			// a null written in the query arrives as [null], and one in a variable as null
			return fmt.Errorf("mutation %s failed because Dgraph execution failed because got unsupported type for list: %s",
				w.name, f)
		}
		if obj[name] == nil {
			if f.Kind == model.Scalar {
				sets = append(sets, assignment{quote(name), "NULL"})
				for _, kind := range textIndexes(f) {
					sets = append(sets, assignment{quote(textColumn(f, kind)), "NULL"})
				}
			}
			if f.Kind == model.Link {
				for _, n := range nodes {
					w.unlink(n.t.Field(name), n.uid, node{})
				}
			}
			continue
		}
		if f.Kind != model.Link {
			continue
		}
		children, err := w.children(f, obj[name])
		if err != nil {
			return err
		}
		for _, c := range children {
			child := c.obj
			target, _, err := w.existing(c.t, child, false)
			if err != nil {
				return err
			}
			if target.uid == 0 {
				for _, id := range c.t.Fields {
					if id.XID && id.NonNull && child[id.Name] == nil {
						return w.refuse("field %s cannot be empty", id.Name)
					}
				}
				if len(w.refs(c.t, child)) > 0 {
					if err := w.complete(c.t, child, f); err != nil {
						return err
					}
				}
				return w.refuse("id is not provided")
			}
			for _, n := range nodes {
				w.unlink(n.t.Field(name), n.uid, target)
			}
		}
	}
	w.assign(nodes, sets, args)
	return nil
}

// unlink separates two nodes, in both directions like link. Without target it separates src from all its targets.
func (w *writer) unlink(f *model.Field, src int64, target node) {
	w.queueLinks() // the links made before
	k, dst := w.l.links[f], target.uid
	if k.kind == linkTable {
		del := fmt.Sprintf("DELETE FROM %s WHERE %s = $1 AND ($2::bigint = 0 OR %s = $2)", quote(short(k.table)), k.src, k.dst)
		w.links.Queue(del, src, dst)
		if k.symmetric {
			w.links.Queue(fmt.Sprintf("DELETE FROM %s WHERE %s = $1 AND ($2::bigint = 0 OR %s = $2)", quote(short(k.table)), k.dst, k.src), src, dst)
		}
		return
	}
	tables, here, there := []*model.Type{f.Parent}, "uid", quote(k.column)
	if k.kind == targetColumn {
		here, there = there, here
		if tables = f.Target.Members; target.t != nil {
			tables = []*model.Type{target.t}
		}
	}
	for _, t := range tables {
		w.links.Queue("UPDATE "+quote(t.Name)+" SET "+quote(k.column)+" = NULL WHERE "+here+" = $1 AND ($2::bigint = 0 OR "+there+" = $2) AND "+quote(k.column)+" IS NOT NULL", src, dst)
	}
}

// relations links nodes to the targets that obj gives, and creates the targets that do not exist. A target
// that exists is only linked: the other values that obj gives for it are ignored, like in Dgraph.
func (w *writer) relations(nodes []node, t *model.Type, obj map[string]any) error {
	for _, name := range sortedKeys(obj) {
		f := t.Field(name)
		if f.Kind != model.Link {
			continue
		}
		children, err := w.children(f, obj[name])
		if err != nil {
			return err
		}
		for _, c := range children {
			child := c.obj
			target, _, err := w.existing(c.t, child, false)
			if err != nil {
				return err
			}
			if target.uid == 0 {
				if target, err = w.create(c.t, child, f); err != nil {
					return err
				}
			}
			for _, n := range nodes {
				if err := w.take(n.t.Field(name), n, target); err != nil {
					return err
				}
				w.link(n.t.Field(name), n.uid, target)
			}
		}
	}
	return nil
}

// link joins two nodes. Both directions of a relation are the same data, so there is no inverse to update.
func (w *writer) link(f *model.Field, src int64, target node) {
	k, dst := w.l.links[f], target.uid
	if k.kind == linkTable {
		pair := func(src, dst int64) {
			sql := fmt.Sprintf("INSERT INTO %s (%s, %s) SELECT * FROM unnest($1::bigint[], $2::bigint[]) ON CONFLICT DO NOTHING",
				quote(short(k.table)), k.src, k.dst)
			p := w.pairs[sql]
			if p == nil {
				p = &pairs{}
				w.pairs[sql] = p
			}
			p.src, p.dst = append(p.src, src), append(p.dst, dst)
		}
		pair(src, dst)
		if k.symmetric {
			pair(dst, src)
		}
		return
	}
	table, col, uid, v := quote(f.Parent.Name), quote(k.column), src, dst
	if k.kind == targetColumn {
		table, uid, v = quote(target.t.Name), dst, src
	}
	if k.exclusive { // the order counts here
		w.links.Queue("UPDATE "+table+" SET "+col+" = NULL WHERE "+col+" = $1 AND uid <> $2", v, uid)
		w.links.Queue("UPDATE "+table+" SET "+col+" = $1 WHERE uid = $2 AND "+col+" IS DISTINCT FROM $1", v, uid)
		return
	}
	if n := w.news[uid]; n != nil {
		n.set(col, v)
		return
	}
	sql := "UPDATE " + table + " a SET " + col + " = b.v FROM unnest($1::bigint[], $2::bigint[]) AS b(uid, v)" +
		" WHERE a.uid = b.uid AND a." + col + " IS DISTINCT FROM b.v"
	if w.moves[sql] == nil {
		w.moves[sql] = map[int64]int64{}
	}
	w.moves[sql][uid] = v // the last one wins
}

// queueLinks queues the links that were gathered, always in the same order: two mutations that take the same rows then
// wait for each other instead of blocking each other.
func (w *writer) queueLinks() {
	for _, sql := range slices.Sorted(maps.Keys(w.pairs)) {
		p := w.pairs[sql]
		w.links.Queue(sql, p.src, p.dst)
	}
	for _, sql := range slices.Sorted(maps.Keys(w.moves)) {
		uids := slices.Sorted(maps.Keys(w.moves[sql]))
		to := make([]int64, len(uids))
		for i, uid := range uids {
			to[i] = w.moves[sql][uid]
		}
		w.links.Queue(sql, uids, to)
	}
	clear(w.pairs)
	clear(w.moves)
}
