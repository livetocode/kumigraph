package postgres

import (
	"fmt"
	"slices"

	"github.com/livetocode/kumigraph/model"
)

// followed is a field that has another predicate in the next schema, and keeps its data.
type followed struct {
	old, next *model.Field
	predicate string // the one of old
}

// Follow lets the data follow a field that moves between a type and one of its interfaces, or whose interface has
// another name. In Dgraph this gives another predicate to the field, Doc.title instead of Note.title, so the values are
// left behind. Here they are in the table of the type, in a column with the name of the field: nothing has to move.
//
// It changes the predicates of l, that must be a copy of the layout of the database, before Migrate gets it. It returns
// the old predicate and the new one of each field. A predicate that @dgraph(pred) chooses is left alone.
func (l *Layout) Follow(next *Layout) (names []string) {
	for _, name := range next.Model.Names {
		t := next.Model.Types[name]
		if t.Interface {
			continue
		}
		was := typeOf(l, t)
		if was == nil {
			continue
		}
		for _, f := range t.Fields {
			o := was.Field(f.Name)
			if o == nil || o.Predicate == f.Predicate || !ordinary(f) || !fits(o, f) || fieldOf(l, f) != nil || fieldOf(next, o) != nil {
				continue
			}
			l.followed = append(l.followed, followed{o, f, o.Predicate})
			names = append(names, fmt.Sprintf("%s (%s -> %s)", f, o.Predicate, f.Predicate))
		}
	}
	for _, m := range l.followed {
		m.old.Predicate = m.next.Predicate
	}
	return names
}

// ordinary tells whether the predicate of f is the one that Dgraph gives by itself.
func ordinary(f *model.Field) bool {
	return f.Predicate == f.Parent.DgraphName+"."+f.Name || slices.ContainsFunc(f.Parent.Interfaces, func(i *model.Type) bool {
		return i.Field(f.Name) != nil && f.Predicate == i.DgraphName+"."+f.Name
	})
}

// fits tells whether f can hold what o has. A change of scalar is for retype to accept or to refuse, as for any field.
func fits(o, f *model.Field) bool {
	if o.Kind != f.Kind || o.Kind == model.UID || o.Coalesce != nil || f.Coalesce != nil || o.Reverse || f.Reverse {
		return false
	}
	if o.Kind == model.Scalar {
		return (o.Scalar == model.Password) == (f.Scalar == model.Password)
	}
	for _, m := range o.Target.Members {
		if !slices.ContainsFunc(f.Target.Members, func(n *model.Type) bool { return n.DgraphName == m.DgraphName }) {
			return false
		}
	}
	return true
}

// checkFollowed looks for values that were set aside before under the new predicate of a field. They come back when the
// field has nothing else, and a field that would have two sets of values is refused.
func (g *migration) checkFollowed() error {
	for _, m := range g.old.followed {
		for _, p := range g.next.places(m.next) {
			if p.owner != m.next {
				continue // the other side of the relation keeps the data
			}
			table, col := asideTable(p.owner), "src"
			if p.src == "uid" {
				table, col = m.old.Parent.Name, asideColumn(p.owner)
			}
			if g.tables[table] == nil || g.tables[table][col] == "" {
				continue
			}
			if found, err := g.hasValue(table, col); err != nil {
				return err
			} else if found {
				if full, err := g.holds(m.old); err != nil {
					return err
				} else if !full {
					m.old.Predicate = m.predicate
					continue
				}
				return fmt.Errorf("%s would follow its new predicate %s, that already has values, from before it was removed from the schema: "+
					`delete them first with /alter {"drop_attr": %q}`, m.next, m.next.Predicate, m.next.Predicate)
			}
			var err error
			if p.src == "uid" {
				err = g.dropColumn(table, col)
			} else {
				delete(g.tables, table)
				err = g.exec("DROP TABLE %s", quote(table))
			}
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// holds tells whether a field of the old schema has a value somewhere.
func (g *migration) holds(f *model.Field) (bool, error) {
	if f.Kind == model.Link {
		return g.exists("SELECT FROM (%s) p", g.old.pairs(f))
	}
	return g.hasValue(f.Parent.Name, f.Name)
}
