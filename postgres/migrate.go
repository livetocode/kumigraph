package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/livetocode/kumigraph/model"
)

// The schema is kept in the database, one row per version, away from the tables of the types.
const schemaTable = `CREATE SCHEMA IF NOT EXISTS kumigraph;
CREATE TABLE IF NOT EXISTS kumigraph.schema (version bigint PRIMARY KEY, input text NOT NULL, at timestamptz NOT NULL DEFAULT now())`

// schemaLock is an advisory lock: the mutations share it, and a change of schema has it alone.
const schemaLock = 7236918440

// ErrOldSchema says that another server changed the schema: this one must read it again.
var ErrOldSchema = errors.New("the schema has just changed, please retry")

// Saved returns the schema that the database keeps, or version 0 without one.
func (s *Store) Saved(ctx context.Context) (version int64, input string, err error) {
	err = s.Pool.QueryRow(ctx, "SELECT version, input FROM kumigraph.schema ORDER BY version DESC LIMIT 1").Scan(&version, &input)
	var pg *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &pg) && (pg.Code == "42P01" || pg.Code == "3F000") { // no table, no schema
		return 0, "", nil
	}
	return version, input, err
}

// Empty tells whether the database has no table yet.
func (s *Store) Empty(ctx context.Context) (empty bool, err error) {
	err = s.Pool.QueryRow(ctx, "SELECT NOT EXISTS (SELECT FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r')").Scan(&empty)
	return empty, err
}

// Adopt keeps input as the schema of tables that already exist, after it checked that they are the ones of the layout.
func (s *Store) Adopt(ctx context.Context, input string) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		g := &migration{ctx: ctx, tx: tx}
		if err := g.lock(0); err != nil {
			return err
		}
		if err := g.catalog(); err != nil {
			return err
		}
		for _, t := range s.Tables() {
			cols := g.tables[t.Name]
			if cols == nil {
				return fmt.Errorf("the database was made for another schema: it has no table %s", t.Name)
			}
			for _, c := range t.Columns {
				if cols[c.Name] != plain(c.Type) {
					return fmt.Errorf("the database was made for another schema: %s.%s is not a %s", t.Name, c.Name, plain(c.Type))
				}
			}
		}
		return g.save(0, input)
	})
}

// Migrate changes the tables from the schema old, of the given version, to the layout next, and keeps input as the new
// version. All of it is done, or nothing. As in Dgraph, the data belongs to the predicates: a field that is renamed keeps
// its data, and the data of a field or a type that is removed is set aside, and found again when it comes back.
// It returns what was set aside. The indexes that only make the requests faster are left to Tune.
func (s *Store) Migrate(ctx context.Context, old *Layout, version int64, next *Layout, input string) (aside []string, err error) {
	if old == nil {
		old = &Layout{Model: &model.Model{}}
	}
	for try := 1; ; try++ {
		err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
			g := &migration{ctx: ctx, tx: tx, old: old, next: next}
			if err := g.run(version, input); err != nil {
				return err
			}
			aside = g.aside
			return nil
		})
		var pg *pgconn.PgError
		if try == maxTries || !errors.As(err, &pg) || pg.Code != "40P01" { // a deadlock with a mutation
			return aside, err
		}
	}
}

type migration struct {
	ctx       context.Context
	tx        pgx.Tx
	old, next *Layout
	tables    map[string]map[string]string // the types of the columns, by table; it follows the changes
	aside     []string
}

func (g *migration) exec(format string, args ...any) error {
	sql := fmt.Sprintf(format, args...)
	if _, err := g.tx.Exec(g.ctx, sql); err != nil {
		return fmt.Errorf("%w, in %s", err, sql)
	}
	return nil
}

func (g *migration) exists(format string, args ...any) (found bool, err error) {
	err = g.tx.QueryRow(g.ctx, "SELECT EXISTS ("+fmt.Sprintf(format, args...)+")").Scan(&found)
	return found, err
}

func (g *migration) catalog() error {
	g.tables = map[string]map[string]string{}
	rows, err := g.tx.Query(g.ctx, `SELECT c.relname, coalesce(a.attname, ''), coalesce(format_type(a.atttypid, a.atttypmod), '')
FROM pg_class c LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r'`)
	if err != nil {
		return err
	}
	var table, col, typ string
	_, err = pgx.ForEachRow(rows, []any{&table, &col, &typ}, func() error {
		if g.tables[table] == nil {
			g.tables[table] = map[string]string{}
		}
		g.tables[table][col] = typ
		return nil
	})
	return err
}

// plain is a type as the catalog writes it.
func plain(typ string) string {
	return strings.Replace(strings.TrimSuffix(typ, ` COLLATE "C"`), "timestamptz", "timestamp with time zone", 1)
}

func (g *migration) save(version int64, input string) error {
	_, err := g.tx.Exec(g.ctx, "INSERT INTO kumigraph.schema (version, input) VALUES ($1, $2)", version+1, input)
	return err
}

// The names of what is set aside start with a character that GraphQL refuses, so they never meet another name.
func asideType(t *model.Type) string { return short("-" + t.DgraphName) }
func asideTable(f *model.Field) string {
	return short("-" + f.Parent.DgraphName + "-" + f.Predicate)
}
func asideColumn(f *model.Field) string {
	if f.Kind == model.Link {
		return short("->" + f.Predicate)
	}
	return short("-" + f.Predicate)
}

// lock waits for the change of schema of another server, and refuses to go on when version is not the last one any more.
func (g *migration) lock(version int64) error {
	if err := g.exec("SELECT pg_advisory_xact_lock(%d)", schemaLock); err != nil {
		return err
	}
	if err := g.exec(schemaTable); err != nil {
		return err
	}
	var current int64
	if err := g.tx.QueryRow(g.ctx, "SELECT coalesce(max(version), 0) FROM kumigraph.schema").Scan(&current); err != nil {
		return err
	}
	if current != version {
		return ErrOldSchema
	}
	return nil
}

func (g *migration) run(version int64, input string) error {
	if err := g.lock(version); err != nil {
		return err
	}
	if err := g.catalog(); err != nil {
		return err
	}
	if err := g.checkFollowed(); err != nil {
		return err
	}
	for _, sql := range g.next.common() {
		if err := g.exec("%s", sql); err != nil {
			return err
		}
	}
	if err := g.dropIndexes(); err != nil {
		return err
	}
	moves, dropped, err := g.planMoves()
	if err != nil {
		return err
	}
	if err := g.setAside(dropped); err != nil {
		return err
	}
	if err := g.dropAsideIndexes(); err != nil {
		return err
	}
	cut, err := g.bringIn()
	if err != nil {
		return err
	}
	for _, m := range moves {
		if err := g.fill(m); err != nil {
			return err
		}
	}
	for _, c := range cut {
		if _, err := recut(g.ctx, g.tx, c.table, c.Column); err != nil {
			return err
		}
	}
	for _, i := range g.next.Indexes() {
		if !i.Unique {
			continue
		}
		var pg *pgconn.PgError
		err := g.exec("%s", strings.Replace(i.SQL, "INDEX ", "INDEX IF NOT EXISTS ", 1))
		if errors.As(err, &pg) && pg.Code == "23505" {
			return fmt.Errorf("%s.%s cannot have @id: several nodes have the same value. %s", i.Table, i.Column, pg.Detail)
		}
		if err != nil {
			return err
		}
	}
	return g.save(version, input)
}

// dropIndexes drops the indexes that the next schema does not have, or has in another way.
func (g *migration) dropIndexes() error {
	keep := map[string]string{}
	for _, i := range g.next.Indexes() {
		keep[i.Name] = i.SQL
	}
	for _, i := range g.old.Indexes() {
		if keep[i.Name] == i.SQL {
			continue
		}
		if err := g.exec("DROP INDEX IF EXISTS %s", quote(i.Name)); err != nil {
			return err
		}
	}
	return nil
}

// dropAsideIndexes drops the indexes that went aside with their column or their table. They keep their names there, so
// a new field of the same name would be taken for indexed: two nodes could then have the same @id.
func (g *migration) dropAsideIndexes() error {
	rows, err := g.tx.Query(g.ctx, `SELECT DISTINCT i.relname FROM pg_index x JOIN pg_class i ON i.oid = x.indexrelid JOIN pg_class t ON t.oid = x.indrelid
JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = ANY (x.indkey)
WHERE t.relnamespace = 'public'::regnamespace AND NOT x.indisprimary AND (t.relname LIKE '-%' OR a.attname LIKE '-%')`)
	if err != nil {
		return err
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := g.exec("DROP INDEX %s", quote(name)); err != nil {
			return err
		}
	}
	return nil
}

// typeOf finds the type of l that has the same nodes as t.
func typeOf(l *Layout, t *model.Type) *model.Type {
	for _, name := range l.Model.Names {
		if o := l.Model.Types[name]; !o.Interface && o.DgraphName == t.DgraphName {
			return o
		}
	}
	return nil
}

// fieldOf finds the field of l that has the same data as f.
func fieldOf(l *Layout, f *model.Field) *model.Field {
	t := typeOf(l, f.Parent)
	if t == nil {
		return nil
	}
	for _, o := range t.Fields {
		if o.Kind != model.UID && o.Coalesce == nil && o.Predicate == f.Predicate {
			return o
		}
	}
	return nil
}

// spot is where a relation is stored: a table and its columns, in the direction of the owner. owner is the field that
// gives its name to the place, and flipped says that f is the other side.
type spot struct {
	table, src, dst string
	owner           *model.Field
	flipped         bool
}

// places are several when the targets of f have the column, and are the types of an interface.
func (l *Layout) places(f *model.Field) (out []spot) {
	k := l.links[f]
	switch k.kind {
	case ownColumn:
		return []spot{{f.Parent.Name, "uid", k.column, f, false}}
	case targetColumn:
		for _, t := range f.Target.Members {
			out = append(out, spot{t.Name, "uid", k.column, t.Field(k.column), true})
		}
		return out
	}
	t, name, _ := strings.Cut(k.table, ".")
	return []spot{{short(k.table), "src", "dst", l.Model.Types[t].Field(name), k.src == "dst"}}
}

// place is the only place of f, a field that has its table or its column.
func (l *Layout) place(f *model.Field) spot { return l.places(f)[0] }

// id is the same for two schemas when the place is.
func (p spot) id() string {
	return p.owner.Parent.DgraphName + " " + p.owner.Predicate + " " + p.src
}

// pairs selects the pairs of f, as src and dst in the direction of f.
func (l *Layout) pairs(f *model.Field) string {
	var parts []string
	for _, p := range l.places(f) {
		src, dst := quote(p.src), quote(p.dst)
		if p.flipped {
			src, dst = dst, src
		}
		// the other side may be an interface, and the place have the nodes of its other types too
		parts = append(parts, fmt.Sprintf("SELECT %s AS src, %s AS dst FROM %s WHERE %s IS NOT NULL AND %s IN (SELECT uid FROM %s)",
			src, dst, quote(p.table), quote(p.dst), src, quote(f.Parent.Name)))
	}
	if len(parts) == 0 { // an interface that no type implements
		return "SELECT 0::bigint AS src, 0::bigint AS dst WHERE false"
	}
	return strings.Join(parts, " UNION ALL ")
}

// move is a relation whose pairs go to another place. They wait in a temporary table.
type move struct {
	to   spot
	temp string
}

// planMoves reads the relations that change of place: one that gets or loses an inverse, or becomes a list. It returns
// the old places that nothing uses any more.
func (g *migration) planMoves() (moves []move, dropped map[string]bool, err error) {
	type target struct {
		spot
		link
		sources []string
		needed  bool
	}
	targets, ids := map[string]*target{}, []string{}
	left := map[string]bool{}
	for _, name := range g.next.Model.Names {
		t := g.next.Model.Types[name]
		if t.Interface {
			continue
		}
		for _, f := range t.Fields {
			if f.Kind != model.Link {
				continue
			}
			o, was := fieldOf(g.old, f), map[string]bool{}
			if o != nil && o.Kind != model.Link {
				o = nil
			}
			if o != nil {
				for _, from := range g.old.places(o) {
					was[from.id()], left[from.id()] = true, true
				}
			}
			for _, to := range g.next.places(f) {
				k := g.next.links[f]
				d := targets[to.id()]
				if d == nil {
					d = &target{spot: to, link: k}
					targets[to.id()] = d
					ids = append(ids, to.id())
				}
				if o == nil {
					continue
				}
				before := g.old.links[o]
				if !was[to.id()] || k.exclusive && !before.exclusive || k.symmetric && !before.symmetric {
					d.needed = true
				}
				pairs := g.old.pairs(o)
				if to.flipped {
					pairs = "SELECT dst AS src, src AS dst FROM (" + pairs + ") p"
				}
				d.sources = append(d.sources, pairs)
				if k.symmetric {
					d.sources = append(d.sources, "SELECT dst AS src, src AS dst FROM ("+pairs+") p")
				}
			}
		}
	}
	for id := range left {
		if targets[id] != nil {
			delete(left, id)
		}
	}
	for i, id := range ids {
		d := targets[id]
		if !d.needed {
			continue
		}
		m := move{d.spot, fmt.Sprintf("move%d", i)}
		if err := g.exec("CREATE TEMP TABLE %s ON COMMIT DROP AS %s", m.temp, strings.Join(d.sources, " UNION ")); err != nil {
			return nil, nil, err
		}
		for _, side := range []struct {
			col   string
			check bool
		}{{"src", d.spot.src == "uid"}, {"dst", d.exclusive}} {
			if !side.check {
				continue
			}
			var uid int64
			err := g.tx.QueryRow(g.ctx, fmt.Sprintf("SELECT %s FROM %s GROUP BY 1 HAVING count(*) > 1 LIMIT 1", side.col, m.temp)).Scan(&uid)
			if err == nil {
				//nolint:staticcheck // the words of Dgraph
				return nil, nil, fmt.Errorf("Schema change not allowed: %s can only keep one node, and %#x has several. "+
					"Remove them first, or delete the predicate", d.owner, uid)
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return nil, nil, err
			}
		}
		moves = append(moves, m)
	}
	return moves, left, nil
}

func (g *migration) fill(m move) error {
	table := quote(m.to.table)
	if m.to.src == "src" {
		if err := g.exec("DELETE FROM %s", table); err != nil {
			return err
		}
		return g.exec("INSERT INTO %s (src, dst) SELECT src, dst FROM %s", table, m.temp)
	}
	col := quote(m.to.dst)
	if err := g.exec("UPDATE %s SET %s = NULL WHERE %s IS NOT NULL", table, col, col); err != nil {
		return err
	}
	return g.exec("UPDATE %s a SET %s = m.dst FROM %s m WHERE a.uid = m.src", table, col, m.temp)
}

func (g *migration) renameTable(from, to string) error {
	if g.tables[to] != nil {
		return fmt.Errorf("the database already has the table %s", to)
	}
	g.tables[to] = g.tables[from]
	delete(g.tables, from)
	return g.exec("ALTER TABLE %s RENAME TO %s", quote(from), quote(to))
}

func (g *migration) renameColumn(table, from, to string) error {
	cols := g.tables[table]
	if cols[to] != "" {
		return fmt.Errorf("the table %s already has the column %s", table, to)
	}
	cols[to] = cols[from]
	delete(cols, from)
	return g.exec("ALTER TABLE %s RENAME COLUMN %s TO %s", quote(table), quote(from), quote(to))
}

func (g *migration) dropColumn(table, col string) error {
	delete(g.tables[table], col)
	return g.exec("ALTER TABLE %s DROP COLUMN %s", quote(table), quote(col))
}

func (g *migration) hasValue(table, col string) (bool, error) {
	return g.exists("SELECT FROM %s WHERE %s IS NOT NULL", quote(table), quote(col))
}

// setAside gives another name to everything that the next schema does not have under the same name, even for the time of
// a change of name: two fields may exchange theirs.
func (g *migration) setAside(dropped map[string]bool) error {
	next := map[string]Table{}
	for _, t := range g.next.Tables() {
		next[t.Name] = t
	}
	for _, t := range g.old.Tables() {
		if g.tables[t.Name] == nil {
			return fmt.Errorf("the table %s is missing", t.Name)
		}
		if t.Link != nil {
			now := next[t.Name].Link
			switch id := g.old.place(t.Link).id(); {
			case now != nil && g.next.place(now).id() == id:
			case dropped[id]:
				delete(g.tables, t.Name)
				if err := g.exec("DROP TABLE %s", quote(t.Name)); err != nil {
					return err
				}
			default:
				if err := g.refuseOtherKind(t.Link, t.Name, "src"); err != nil {
					return err
				}
				if err := g.renameTable(t.Name, asideTable(t.Link)); err != nil {
					return err
				}
				g.report(t.Link)
			}
			continue
		}
		now := typeOf(g.next, t.Type)
		for _, c := range t.Columns {
			var f *model.Field
			if now != nil {
				if f = now.Field(c.Field.Name); f != nil && (f.Predicate != c.Field.Predicate || f.Kind != c.Field.Kind || f.Coalesce != nil) {
					f = nil
				}
			}
			var err error
			switch {
			case c.Words != "":
				if f == nil || f.List != c.Field.List || !slices.Contains(textIndexes(f), c.Words) {
					err = g.dropColumn(t.Name, c.Name)
				}
			case f != nil && (f.Kind == model.Scalar || g.next.links[f].kind == ownColumn):
			case f == nil && c.Field.Kind == model.Scalar || !dropped[g.placeID(c.Field)]:
				if err = g.refuseOtherKind(c.Field, t.Name, c.Name); err == nil {
					err = g.renameColumn(t.Name, c.Name, asideColumn(c.Field))
				}
				g.report(c.Field)
			default:
				err = g.dropColumn(t.Name, c.Name)
			}
			if err != nil {
				return err
			}
		}
		if now == nil || now.Name != t.Name {
			if err := g.renameTable(t.Name, asideType(t.Type)); err != nil {
				return err
			}
		}
	}
	sort.Strings(g.aside)
	return nil
}

func (g *migration) placeID(f *model.Field) string {
	if f.Kind != model.Link {
		return ""
	}
	return g.old.place(f).id()
}

// report notes what the next schema does not have at all.
func (g *migration) report(f *model.Field) {
	if fieldOf(g.next, f) == nil {
		g.aside = append(g.aside, f.String())
	}
}

// refuseOtherKind stops a value from becoming a relation, or the opposite, while there is data.
func (g *migration) refuseOtherKind(f *model.Field, table, col string) error {
	now := fieldOf(g.next, f)
	if now == nil || now.Kind == f.Kind {
		return nil
	}
	if found, err := g.hasValue(table, col); err != nil || !found {
		return err
	}
	//nolint:staticcheck // the words of Dgraph
	return fmt.Errorf("Schema change not allowed from scalar to uid or vice versa while there is data for pred: %s", f.Predicate)
}

type cutting struct {
	table string
	Column
}

// bringIn makes the tables and the columns of the next schema, from what was set aside when there is something. It
// returns the columns of words to fill.
func (g *migration) bringIn() (cut []cutting, err error) {
	for _, t := range g.next.Tables() {
		aside := ""
		if t.Link != nil {
			aside = asideTable(t.Link)
		} else {
			aside = asideType(t.Type)
		}
		switch {
		case g.tables[t.Name] != nil:
		case g.tables[aside] != nil:
			if err := g.renameTable(aside, t.Name); err != nil {
				return nil, err
			}
		default:
			g.tables[t.Name] = map[string]string{}
			if err := g.exec("%s", t.SQL()); err != nil {
				return nil, err
			}
			continue
		}
		for _, c := range t.Columns {
			if g.tables[t.Name][c.Name] != "" {
				if err := g.retype(t.Name, c); err != nil {
					return nil, err
				}
				continue
			}
			if old := asideColumn(c.Field); c.Words == "" && g.tables[t.Name][old] != "" {
				if err := g.renameColumn(t.Name, old, c.Name); err != nil {
					return nil, err
				}
				if err := g.retype(t.Name, c); err != nil {
					return nil, err
				}
				continue
			}
			if err := g.addColumn(t.Name, c); err != nil {
				return nil, err
			}
			if c.Words != "" {
				cut = append(cut, cutting{t.Name, c})
			}
		}
	}
	return cut, nil
}

func (g *migration) addColumn(table string, c Column) error {
	g.tables[table][c.Name] = plain(c.Type)
	return g.exec("ALTER TABLE %s ADD COLUMN %s %s", quote(table), quote(c.Name), c.Type)
}

// casts are the changes of type that lose nothing and never fail.
var casts = map[[2]string]bool{
	{"integer", "bigint"}: true, {"integer", "double precision"}: true, {"integer", "text"}: true, {"bigint", "text"}: true,
	{"double precision", "text"}: true, {"boolean", "text"}: true,
}

func (g *migration) retype(table string, c Column) error {
	from, to := g.tables[table][c.Name], plain(c.Type)
	if from == to {
		return nil
	}
	name := quote(c.Name)
	using := ""
	one, wasList := strings.CutSuffix(from, "[]")
	item, isList := strings.CutSuffix(to, "[]")
	if (one == item || casts[[2]string{one, item}]) && (isList || !wasList) && !c.Field.Embedding {
		using = name + "::" + to
		if isList && !wasList {
			using = fmt.Sprintf("CASE WHEN %s IS NOT NULL THEN ARRAY[%s]::%s END", name, name, to)
		}
	} else if found, err := g.hasValue(table, c.Name); err != nil {
		return err
	} else if found {
		//nolint:staticcheck // the words of Dgraph
		return fmt.Errorf("Schema change not allowed from %s to %s without deleting pred: %s", from, to, c.Field.Predicate)
	} else {
		using = "NULL::" + to
	}
	g.tables[table][c.Name] = to
	return g.exec("ALTER TABLE %s ALTER COLUMN %s TYPE %s USING %s", quote(table), name, c.Type, using)
}

// DropPredicate deletes the values of a predicate, whether the schema has it or not. A relation goes in both directions:
// they are one thing here.
func (s *Store) DropPredicate(ctx context.Context, pred string) error {
	found := false
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		g := &migration{ctx: ctx, tx: tx, next: s.Layout}
		if err := g.exec("SELECT pg_advisory_xact_lock(%d)", schemaLock); err != nil {
			return err
		}
		if err := g.catalog(); err != nil {
			return err
		}
		clearColumn := func(table, col string) error {
			return g.exec("UPDATE %s SET %s = NULL WHERE %s IS NOT NULL", quote(table), quote(col), quote(col))
		}
		for _, t := range s.Tables() {
			if t.Link != nil {
				if t.Link.Predicate == pred || t.Link.Inverse != nil && t.Link.Inverse.Predicate == pred {
					found = true
					if err := g.exec("DELETE FROM %s", quote(t.Name)); err != nil {
						return err
					}
				}
				continue
			}
			for _, c := range t.Columns {
				if c.Field.Predicate == pred || c.Field.Inverse != nil && c.Field.Inverse.Predicate == pred {
					found = true
					if err := clearColumn(t.Name, c.Name); err != nil {
						return err
					}
				}
			}
		}
		for table, cols := range g.tables {
			if strings.HasPrefix(table, "-") && strings.HasSuffix(table, "-"+pred) {
				found = true
				if err := g.exec("DROP TABLE %s", quote(table)); err != nil {
					return err
				}
				continue
			}
			for col := range cols {
				if col == short("-"+pred) || col == short("->"+pred) {
					found = true
					if err := g.dropColumn(table, col); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
	if err == nil && !found {
		return fmt.Errorf("there is no predicate %s", pred)
	}
	return err
}
