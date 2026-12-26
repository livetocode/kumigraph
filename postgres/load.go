package postgres

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"

	"github.com/livetocode/kumigraph/model"
)

// Report counts what Load read, and everything that it could not store as it was.
type Report struct {
	Triples int
	Nodes   map[string]int // by type
	Notes   map[string]int // what was left out or changed
	Kept    int            // nodes made in the old database
	lastUID int64          // of the export
}

func (r *Report) note(format string, args ...any) { r.Notes[fmt.Sprintf(format, args...)]++ }

// table is a type during a load: one value per node and column.
type table struct {
	t    *model.Type
	uids []int64
	cols map[string][]any
}

func (t *table) column(name string) []any {
	c := t.cols[name]
	if c == nil {
		c = make([]any, len(t.uids))
		t.cols[name] = c
	}
	return c
}

type place struct {
	t   *table
	row int
}

// triples are the nodes and the values of a predicate, one after the other: an export has millions of them, and most are
// shorter than what Go needs to keep a value apart.
type triples struct{ blocks [][]byte }

const blockSize = 256 << 10

// add copies value: a JSON string, or the uid of the target.
func (t *triples) add(uid int64, value []byte) {
	const head = 2 * binary.MaxVarintLen64
	last := len(t.blocks) - 1
	if last < 0 || len(t.blocks[last]) > 0 && len(t.blocks[last])+head+len(value) > blockSize {
		t.blocks = append(t.blocks, nil) // it grows, for the predicates that have few values
		last++
	}
	b := binary.AppendVarint(t.blocks[last], uid)
	b = binary.AppendUvarint(b, uint64(len(value)))
	t.blocks[last] = append(b, value...)
}

// drain gives each triple once, and frees the memory on the way. f must not keep value.
func (t *triples) drain(f func(uid int64, value []byte) error) error { return t.read(true, f) }

// each is drain for triples that somebody needs again. t may be nil.
func (t *triples) each(f func(uid int64, value []byte) error) error {
	if t == nil {
		return nil
	}
	return t.read(false, f)
}

func (t *triples) read(free bool, f func(uid int64, value []byte) error) error {
	for i, b := range t.blocks {
		if free {
			t.blocks[i] = nil
		}
		for len(b) > 0 {
			uid, n := binary.Varint(b)
			size, m := binary.Uvarint(b[n:])
			b = b[n+m:]
			if err := f(uid, b[:size]); err != nil {
				return err
			}
			b = b[size:]
		}
	}
	return nil
}

// Load fills an empty database from the RDF export of Dgraph, and keeps the uids. The values are held in
// memory until they are copied. From old, if any, it adds the nodes that were made there since its own import.
func (s *Store) Load(ctx context.Context, in io.Reader, old *Store) (*Report, error) {
	r := &Report{Nodes: map[string]int{}, Notes: map[string]int{}}
	data, err := readTriples(in, r)
	if err != nil {
		return nil, err
	}
	if old != nil {
		if err := s.addMade(ctx, data, old, r); err != nil {
			return nil, err
		}
	}

	byName := s.typeNames()
	tables, places := map[string]*table{}, map[int64]place{}
	types := data["dgraph.type"]
	if types == nil { // an export of an empty database
		types = &triples{}
	}
	delete(data, "dgraph.type")
	var maxUID int64
	err = types.drain(func(uid int64, v []byte) error {
		maxUID = max(maxUID, uid)
		var name string
		if err := json.Unmarshal(v, &name); err != nil {
			return err
		}
		t := byName[name]
		if t == nil {
			r.note("type %s is not in the schema", name)
			return nil
		}
		if t.Interface {
			return nil
		}
		if p, ok := places[uid]; ok {
			if p.t.t != t {
				return fmt.Errorf("the node %#x has two types, %s and %s", uid, p.t.t.Name, name)
			}
			return nil
		}
		tb := tables[t.Name]
		if tb == nil {
			tb = &table{t: t, cols: map[string][]any{}}
			tables[t.Name] = tb
		}
		places[uid] = place{tb, len(tb.uids)}
		tb.uids = append(tb.uids, uid)
		r.Nodes[t.Name]++
		return nil
	})
	if err != nil {
		return nil, err
	}

	byPred := map[string]map[*model.Type]*model.Field{}
	for _, t := range s.Model.Types {
		for _, f := range t.Fields {
			if t.Interface || f.Kind == model.UID || f.Coalesce != nil {
				continue
			}
			if byPred[f.Predicate] == nil {
				byPred[f.Predicate] = map[*model.Type]*model.Field{}
			}
			byPred[f.Predicate][t] = f
		}
	}
	names := make([]string, 0, len(data))
	for pred := range data {
		names = append(names, pred)
	}
	sort.Strings(names)
	edges := map[*model.Field][][2]int64{}
	for _, pred := range names {
		d := data[pred]
		delete(data, pred)
		err := d.drain(func(uid int64, v []byte) error {
			maxUID = max(maxUID, uid)
			p, ok := places[uid]
			if !ok {
				r.note("%s on a node without a type", pred)
				return nil
			}
			f := byPred[pred][p.t.t]
			if f == nil {
				r.note("%s on a %s, that does not have this field", pred, p.t.t.Name)
				return nil
			}
			if f.Kind == model.Link {
				dst, err := strconv.ParseInt(string(v), 0, 64)
				if err != nil {
					return fmt.Errorf("%s of %#x: %w", pred, uid, err)
				}
				if q, ok := places[dst]; !ok {
					r.note("%s to a node that does not exist anymore", f)
				} else if !member(f.Target, q.t.t) {
					r.note("%s to a %s", f, q.t.t.Name)
				} else {
					edges[f] = append(edges[f], [2]int64{uid, dst})
				}
				return nil
			}
			if err := p.scalar(f, v, r); err != nil {
				return fmt.Errorf("%s of %#x: %w", pred, uid, err)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	pairs := s.join(edges, places, r)
	for _, tb := range tables {
		tb.unique(r)
	}
	if err := s.copyAll(ctx, tables, pairs, maxUID); err != nil {
		return r, err
	}
	return r, pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, importTable); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "INSERT INTO kumigraph.import (last_uid) VALUES ($1)", r.lastUID)
		return err
	})
}

func (s *Store) typeNames() map[string]*model.Type {
	byName := map[string]*model.Type{}
	for _, t := range s.Model.Types {
		byName[t.DgraphName] = t
	}
	return byName
}

func member(t, m *model.Type) bool {
	for _, x := range t.Members {
		if x == m {
			return true
		}
	}
	return false
}

// readTriples groups the lines `<uid> <predicate> object <namespace> .` by predicate.
func readTriples(in io.Reader, r *Report) (map[string]*triples, error) {
	out := map[string]*triples{}
	b := bufio.NewReaderSize(in, 1<<20)
	var line []byte
	for {
		part, err := b.ReadSlice('\n')
		line = append(line[:0], part...) // the same memory for each line
		for errors.Is(err, bufio.ErrBufferFull) {
			part, err = b.ReadSlice('\n')
			line = append(line, part...)
		}
		if len(line) == 0 && errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		bad := func() error { return fmt.Errorf("triple %d: cannot read %.200q", r.Triples+1, line) }
		subject, rest, ok1 := bytes.Cut(line, []byte("> <"))
		pred, object, ok2 := bytes.Cut(rest, []byte("> "))
		if !ok1 || !ok2 || len(subject) == 0 || subject[0] != '<' || len(object) == 0 || !bytes.HasSuffix(bytes.TrimSpace(object), []byte(" .")) {
			return nil, bad()
		}
		uid, err := strconv.ParseInt(string(subject[1:]), 0, 64)
		if err != nil {
			return nil, bad()
		}
		var v, tail []byte
		switch object[0] {
		case '<':
			end := bytes.IndexByte(object, '>')
			if end < 0 {
				return nil, bad()
			}
			v, tail = object[1:end], object[end+1:]
		case '"': // a JSON string, so the next quote without a backslash is its end
			end := 1
			for end < len(object) && object[end] != '"' {
				if object[end] == '\\' {
					end++
				}
				end++
			}
			if end >= len(object) {
				return nil, bad()
			}
			v, tail = object[:end+1], object[end+1:]
			if len(tail) == 0 {
				return nil, bad()
			}
			if tail[0] == '@' { // a language
				pred = append(append([]byte{}, pred...), tail[:bytes.IndexByte(tail, ' ')]...)
			}
		default:
			return nil, bad()
		}
		if bytes.IndexByte(tail, '(') >= 0 {
			r.note("facets of %s", pred)
		}
		t := out[string(pred)]
		if t == nil {
			t = &triples{}
			out[string(pred)] = t
		}
		t.add(uid, v)
		r.Triples++
		r.lastUID = max(r.lastUID, uid)
	}
}

// scalar stores one value of a node.
func (p place) scalar(f *model.Field, raw []byte, r *Report) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	if strings.IndexByte(text, 0) >= 0 {
		text = strings.ReplaceAll(text, "\x00", "")
		r.note("%s: a character U+0000 was removed, PostgreSQL refuses it", f)
	}
	col := p.t.column(f.Name)
	if f.Embedding {
		var l []float32
		for _, e := range strings.FieldsFunc(text, func(c rune) bool { return strings.ContainsRune("[], ", c) }) {
			n, err := strconv.ParseFloat(e, 32)
			if err != nil {
				return err
			}
			l = append(l, float32(n))
		}
		col[p.row] = l
		return nil
	}
	if f.Geo != "" {
		v, err := geoJSON(f.Geo, text)
		col[p.row] = v
		return err
	}
	var v any = text // a password is already a hash
	if f.Scalar != model.Password {
		var err error
		if v, err = value(f, text); err != nil {
			return err
		}
	}
	if f.List {
		l, _ := col[p.row].([]any)
		col[p.row] = append(l, v)
		return nil
	}
	if col[p.row] != nil {
		r.note("%s: a second value was left out", f)
		return nil
	}
	col[p.row] = v
	return nil
}

// join stores the relations. Dgraph writes both directions of a relation, and they may disagree: they are
// one thing here, so a direction that is alone is enough, and the single side wins when they differ.
func (s *Store) join(edges map[*model.Field][][2]int64, places map[int64]place, r *Report) map[string]map[[2]int64]bool {
	fields := make([]*model.Field, 0, len(edges))
	for f := range edges {
		fields = append(fields, f)
	}
	sort.Slice(fields, func(i, j int) bool { // the columns first, from the side that has them
		a, b := s.links[fields[i]].kind, s.links[fields[j]].kind
		if a != b {
			return a < b
		}
		return fields[i].String() < fields[j].String()
	})
	has := map[*model.Field]map[[2]int64]bool{}
	for f, l := range edges {
		if f.Inverse != nil {
			set := make(map[[2]int64]bool, len(l))
			for _, e := range l {
				set[e] = true
			}
			has[f] = set
		}
	}
	back := func(f *model.Field, src, dst int64) bool {
		inv := places[dst].t.t.Field(f.Inverse.Name)
		return has[inv][[2]int64{dst, src}]
	}
	pairs := map[string]map[[2]int64]bool{}
	for _, f := range fields {
		k := s.links[f]
		if k.kind == linkTable && pairs[k.table] == nil {
			pairs[k.table] = map[[2]int64]bool{}
		}
		taken := map[int64]bool{}
		l := edges[f]
		if k.exclusive { // the pairs that both sides confirm come first
			sort.SliceStable(l, func(i, j int) bool { return back(f, l[i][0], l[i][1]) && !back(f, l[j][0], l[j][1]) })
		}
		for _, e := range l {
			src, dst := e[0], e[1]
			if f.Inverse != nil && !back(f, src, dst) {
				r.note("%s without its inverse %s", f, f.Inverse)
			}
			switch k.kind {
			case linkTable:
				if k.src == "dst" {
					src, dst = dst, src
				}
				pairs[k.table][[2]int64{src, dst}] = true
				if k.symmetric {
					pairs[k.table][[2]int64{dst, src}] = true
				}
				continue
			case targetColumn:
				src, dst = dst, src
			}
			if k.exclusive && taken[dst] {
				r.note("%s: the target already has another source, left out", f)
				continue
			}
			p := places[src]
			col := p.t.column(k.column)
			switch old := col[p.row]; {
			case old == nil:
				col[p.row] = dst
				taken[dst] = true
			case old != dst:
				r.note("%s: the inverse says something else, left out", f)
			default:
				taken[dst] = true
			}
		}
	}
	return pairs
}

// unique reports the ids that several nodes have: Dgraph does not prevent them, a unique index does.
func (t *table) unique(r *Report) {
	for _, f := range t.t.Fields {
		if !f.XID {
			continue
		}
		seen := map[any]int64{}
		for i, v := range t.cols[f.Name] {
			if v == nil {
				r.note("%s: no value", f)
				continue
			}
			if other, ok := seen[v]; ok {
				r.note("%s: %v is on %#x and %#x", f, v, other, t.uids[i])
			}
			seen[v] = t.uids[i]
		}
	}
}

func (s *Store) copyAll(ctx context.Context, tables map[string]*table, pairs map[string]map[[2]int64]bool, maxUID int64) error {
	g, copying := errgroup.WithContext(ctx) // it ends with Wait
	g.SetLimit(3)
	for _, t := range tables {
		g.Go(func() error {
			cols, names := [][]any{}, []string{"uid"}
			for _, f := range t.t.Fields {
				c := t.cols[f.Name]
				if c == nil {
					continue
				}
				if f.Kind == model.Scalar && f.List && !f.Embedding {
					for i, v := range c {
						if l, ok := v.([]any); ok {
							c[i] = typed(f, l)
						}
					}
				}
				cols, names = append(cols, c), append(names, f.Name)
				for _, kind := range textIndexes(f) {
					cut := make([]any, len(c))
					for i, v := range c {
						cut[i] = wordsOf(kind, v)
					}
					cols, names = append(cols, cut), append(names, textColumn(f, kind))
				}
			}
			row := make([]any, len(names))
			_, err := s.Pool.CopyFrom(copying, pgx.Identifier{t.t.Name}, names,
				pgx.CopyFromSlice(len(t.uids), func(i int) ([]any, error) {
					row[0] = t.uids[i]
					for j, c := range cols {
						row[j+1] = c[i]
					}
					return row, nil
				}))
			if err != nil {
				return fmt.Errorf("%s: %w", t.t.Name, err)
			}
			return nil
		})
	}
	for name, set := range pairs {
		g.Go(func() error {
			rows := make([][]any, 0, len(set))
			for p := range set {
				rows = append(rows, []any{p[0], p[1]})
			}
			sort.Slice(rows, func(i, j int) bool {
				a, b := rows[i], rows[j]
				return a[0].(int64) < b[0].(int64) || a[0] == b[0] && a[1].(int64) < b[1].(int64)
			})
			if _, err := s.Pool.CopyFrom(copying, pgx.Identifier{short(name)}, []string{"src", "dst"}, pgx.CopyFromRows(rows)); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	_, err := s.Pool.Exec(ctx, "SELECT setval('uid_seq', $1)", max(maxUID, 1))
	return err
}

// CreateIndexes makes the indexes that are worth having for the data (see Untuned), a few at a time, and goes on after
// a failure to report them all.
func (s *Store) CreateIndexes(ctx context.Context) error {
	if _, err := s.Pool.Exec(ctx, "ANALYZE"); err != nil {
		return err
	}
	t, err := s.Untuned(ctx)
	if err != nil {
		return err
	}
	indexes := t.Create
	errs := make([]error, len(indexes))
	var g errgroup.Group
	g.SetLimit(3)
	for i, index := range indexes {
		g.Go(func() error {
			if _, err := s.Pool.Exec(ctx, index.SQL); index.Optional && tooLongFor(err) {
				slog.Warn("no index: a text is too long for it", "index", index.Name, "error", err)
			} else if err != nil {
				errs[i] = fmt.Errorf("%s: %w", index.SQL, err)
			}
			return nil
		})
	}
	_ = g.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	_, err = s.Pool.Exec(ctx, "VACUUM (ANALYZE)") // without it, counting is up to 4 times slower
	return err
}

// CreateTables makes the tables without the indexes.
func (s *Store) CreateTables(ctx context.Context) error {
	tables, _ := s.DDL()
	_, err := s.Pool.Exec(ctx, strings.Join(tables, ";\n"))
	return err
}
