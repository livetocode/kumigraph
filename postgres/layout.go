// Package postgres stores the model in PostgreSQL: one table per object type, a column for a scalar or
// for the single side of a relation, and a link table for the lists that have no single side.
package postgres

import (
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/livetocode/kumigraph/model"
)

type linkKind int

const (
	// ownColumn: the uid of the target is in a column of the table of the source.
	ownColumn linkKind = iota
	// targetColumn: the uid of the source is in a column of the table of the target, or of each member of an interface.
	targetColumn
	// linkTable: the pairs are in a table of their own.
	linkTable
)

// link says where a relation is stored, seen from one of its sides.
type link struct {
	kind   linkKind
	column string // ownColumn, targetColumn
	// exclusive: one to one, so setting the column takes the target from its previous source.
	exclusive bool
	table     string // linkTable
	src, dst  string // columns of the link table, in the direction of this side
	symmetric bool   // a field that is its own inverse
}

// layoutOf decides the storage of f, a relation of an object type. Both sides of a relation get the
// same storage.
func layoutOf(f *model.Field) (link, error) {
	inv := f.Inverse
	if inv != nil && (f.Reverse || inv.Reverse) {
		// The side that is not reverse decides alone: a node can have several sources, even when the reverse
		// field shows only one.
		owner := f
		if f.Reverse {
			owner = inv
		}
		switch {
		case owner.List && owner == f:
			return link{kind: linkTable, table: f.String(), src: "src", dst: "dst"}, nil
		case owner.List:
			return link{kind: linkTable, table: inv.String(), src: "dst", dst: "src"}, nil
		case owner == f:
			return link{kind: ownColumn, column: f.Name}, nil
		case f.Target.Interface:
			return link{}, f.Refuse("the reverse of a field of an interface is not supported yet")
		}
		return link{kind: targetColumn, column: inv.Name}, nil
	}
	if inv == nil {
		if f.List {
			return link{kind: linkTable, table: f.String(), src: "src", dst: "dst"}, nil
		}
		return link{kind: ownColumn, column: f.Name}, nil
	}
	self := inv.Parent == f.Parent && inv.Name == f.Name
	switch {
	case self && f.List:
		return link{kind: linkTable, table: f.String(), src: "src", dst: "dst", symmetric: true}, nil
	case self:
		return link{}, f.Refuse("a single field that is its own inverse is not supported yet")
	case !f.List && inv.List:
		return link{kind: ownColumn, column: f.Name}, nil
	case f.List && !inv.List:
		return link{kind: targetColumn, column: inv.Name}, nil // for an interface, in the table of each member
	}
	// Same cardinality on both sides: the side that sees an interface owns the relation (the other one is
	// in several tables), otherwise the first by name.
	owner := f.String() < inv.String()
	if f.Target.Interface != inv.Target.Interface {
		owner = f.Target.Interface
	} else if f.Target.Interface {
		return link{}, f.Refuse("a relation between two interfaces is not supported yet")
	}
	switch {
	case f.List && owner:
		return link{kind: linkTable, table: f.String(), src: "src", dst: "dst"}, nil
	case f.List:
		return link{kind: linkTable, table: inv.String(), src: "dst", dst: "src"}, nil
	case owner:
		return link{kind: ownColumn, column: f.Name, exclusive: true}, nil
	}
	return link{kind: targetColumn, column: inv.Name, exclusive: true}, nil
}

// maxName is the longest identifier of PostgreSQL, which cuts the longer ones silently.
const maxName = 63

func quote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func short(name string) string {
	if len(name) <= maxName {
		return name
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(name))
	return fmt.Sprintf("%s_%08x", name[:maxName-9], h.Sum32())
}

var columnTypes = map[string]string{
	"String": `text COLLATE "C"`, "Int": "integer", "Int64": "bigint", "Float": "double precision",
	"Boolean": "boolean", "DateTime": "timestamptz", "Geo": "jsonb",
	model.Password: "text",
}

func arrayType(f *model.Field) string {
	if f.Embedding {
		return "real[]"
	}
	return strings.TrimSuffix(columnTypes[f.Scalar], ` COLLATE "C"`) + "[]"
}

// Layout is the storage of a model.
type Layout struct {
	Model *model.Model
	// Trigram adds the indexes of the regexp filters. They need the extension pg_trgm, the only one that is
	// used; without them these filters give the same answers, by reading the whole table.
	Trigram bool

	followed []followed // see Follow
	links    map[*model.Field]link
}

// NewLayout refuses what the backend cannot store.
func NewLayout(m *model.Model) (*Layout, error) {
	l := &Layout{Model: m, Trigram: true, links: map[*model.Field]link{}}
	for _, name := range m.Names {
		t := m.Types[name]
		if len(name) > maxName {
			return nil, &model.Refused{Type: name, Reason: fmt.Sprintf("the name is longer than %d characters", maxName)}
		}
		if t.Interface {
			continue
		}
		if name == "uid_seq" || strings.HasPrefix(name, "pg_") {
			return nil, &model.Refused{Type: name, Reason: "this name is taken: `uid_seq` by Kumigraph, and the ones that start with `pg_` by PostgreSQL"}
		}
		for _, f := range t.Fields {
			if len(f.Name) > maxName || f.Name == "uid" && f.Kind != model.UID {
				return nil, f.Refuse("this name cannot be a column")
			}
			if _, lang, ok := strings.Cut(f.Predicate, "@"); ok && len(textIndexes(f)) > 0 && lang != "en" {
				return nil, f.Refuse("a search by words in the language %q is not supported yet", lang)
			}
			if f.Kind == model.Link {
				k, err := layoutOf(f)
				if err != nil {
					return nil, err
				}
				l.links[f] = k
			}
		}
	}
	return l, nil
}

// Column is one column of a table, uid excepted.
type Column struct {
	Name, Type string
	Field      *model.Field
	Words      string // the kind of search that the column holds the words of; it can be made again from the field
}

// Table is a table of the layout: the nodes of a type, or the pairs of a relation.
type Table struct {
	Name    string
	Type    *model.Type
	Columns []Column
	Link    *model.Field // the side that names the table
}

// SQL is the statement that creates the table.
func (t Table) SQL() string {
	if t.Link != nil {
		return fmt.Sprintf("CREATE TABLE %s (src bigint NOT NULL, dst bigint NOT NULL, PRIMARY KEY (src, dst))", quote(t.Name))
	}
	cols := []string{"uid bigint PRIMARY KEY DEFAULT nextval('uid_seq')"}
	for _, c := range t.Columns {
		cols = append(cols, quote(c.Name)+" "+c.Type)
	}
	return fmt.Sprintf("CREATE TABLE %s (\n  %s\n)", quote(t.Name), strings.Join(cols, ",\n  "))
}

// Tables lists the tables, always in the same order.
func (l *Layout) Tables() (tables []Table) {
	for _, name := range l.Model.Names {
		t := l.Model.Types[name]
		if t.Interface {
			continue
		}
		table := Table{Name: name, Type: t}
		for _, f := range t.Fields {
			if f.Coalesce != nil {
				continue
			}
			switch f.Kind {
			case model.Scalar:
				typ := columnTypes[f.Scalar]
				if f.List {
					typ = arrayType(f)
					if f.Scalar == "String" {
						typ += ` COLLATE "C"`
					}
				}
				table.Columns = append(table.Columns, Column{Name: f.Name, Type: typ, Field: f})
				for _, kind := range textIndexes(f) {
					table.Columns = append(table.Columns, Column{Name: textColumn(f, kind), Type: `text[] COLLATE "C"`, Field: f, Words: kind})
				}
			case model.Link:
				switch k := l.links[f]; {
				case k.kind == ownColumn:
					table.Columns = append(table.Columns, Column{Name: f.Name, Type: "bigint", Field: f})
				case k.kind == linkTable && k.src == "src":
					tables = append(tables, Table{Name: short(k.table), Link: f})
				}
			}
		}
		tables = append(tables, table)
	}
	return tables
}

// Index is one index of the layout.
type Index struct {
	Name, Table, Column, SQL string
	// Optional: it comes from @search and only makes a filter or an order faster. The others hold the @id fields and
	// the relations. Dgraph refuses a filter without an index, so a schema asks for many that PostgreSQL can do without.
	Optional bool
	Unique   bool
}

// Indexes lists the indexes, those of the primary keys excepted.
func (l *Layout) Indexes() (indexes []Index) {
	index := func(unique, table, using, column string) {
		kind := "btree"
		if strings.HasPrefix(using, "USING ") {
			kind = strings.Fields(using)[1]
		}
		i := Index{Name: short(table + "." + column + "." + kind), Table: table, Column: column,
			Optional: unique == "" && !strings.Contains(using, "uid"), Unique: unique != ""}
		i.SQL = fmt.Sprintf("CREATE %sINDEX %s ON %s %s", unique, quote(i.Name), quote(table), fmt.Sprintf(using, quote(column)))
		indexes = append(indexes, i)
	}
	for _, t := range l.Tables() {
		if t.Link != nil {
			i := Index{Name: short(t.Link.String() + ".dst"), Table: t.Name, Column: "dst"}
			i.SQL = fmt.Sprintf("CREATE INDEX %s ON %s (dst, src)", quote(i.Name), quote(t.Name))
			indexes = append(indexes, i)
		}
		for _, c := range t.Columns {
			f := c.Field
			switch {
			case c.Words != "":
				index("", t.Name, "USING gin (%s)", c.Name)
				continue
			case f.Kind == model.Link:
				index("", t.Name, "(%s, uid)", c.Name) // a list is sorted by uid
				continue
			case f.XID:
				index("UNIQUE ", t.Name, "(%s)", c.Name)
			}
			if l.Trigram && f.HasSearch("regexp", "trigram") && !f.List {
				index("", t.Name, "USING gin (%s gin_trgm_ops)", c.Name)
			}
			switch {
			case f.XID || len(f.Search) == 0 || f.Geo != "":
			case f.List:
				index("", t.Name, "USING gin (%s)", c.Name)
			case ordered(f):
				index("", t.Name, "(%s)", c.Name)
			case f.HasSearch("hash", "default"):
				index("", t.Name, "USING hash (%s)", c.Name)
			}
		}
	}
	return indexes
}

// ordered says that an index holds the values of f in their order.
func ordered(f *model.Field) bool {
	return f.XID || len(f.Search) > 0 && f.Kind == model.Scalar && !f.List && f.Geo == "" && f.Coalesce == nil && (f.Scalar != "String" || f.HasSearch("exact"))
}

// DDL returns the statements that create the tables, then the indexes: a big load is faster with the indexes made at
// the end.
func (l *Layout) DDL() (tables []string, indexes []Index) {
	tables = l.common()
	for _, t := range l.Tables() {
		tables = append(tables, t.SQL())
	}
	return tables, l.Indexes()
}

// common is what every database needs, whatever the types.
func (l *Layout) common() (sql []string) {
	if l.Trigram {
		sql = append(sql, "CREATE EXTENSION IF NOT EXISTS pg_trgm")
	}
	return append(sql, "CREATE SEQUENCE IF NOT EXISTS uid_seq")
}
