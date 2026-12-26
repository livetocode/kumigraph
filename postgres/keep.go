package postgres

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/livetocode/kumigraph/model"
)

// A development database is filled again from an export of production, and keeps what was made in it. The import keeps the
// uids and the next nodes get larger ones, so one number tells them apart: the last uid of the import.

const importTable = `CREATE SCHEMA IF NOT EXISTS kumigraph;
CREATE TABLE IF NOT EXISTS kumigraph.import (last_uid bigint NOT NULL, at timestamptz NOT NULL DEFAULT now())`

func (s *Store) lastImport(ctx context.Context, tx pgx.Tx) (uid int64, err error) {
	err = tx.QueryRow(ctx, "SELECT last_uid FROM kumigraph.import ORDER BY at DESC LIMIT 1").Scan(&uid)
	var pg *pgconn.PgError
	if errors.Is(err, pgx.ErrNoRows) || errors.As(err, &pg) && (pg.Code == "42P01" || pg.Code == "3F000") {
		return 0, errors.New("the database to keep new nodes from does not say what its import brought: it was not made by an import, or by one of an older version")
	}
	return uid, err
}

// made writes in RDF the nodes that were added since the import, and the links that they have in both directions. Of the
// other nodes of these links, it only writes the types and the @id. It returns the last uid of the import.
func (s *Store) made(ctx context.Context, out io.Writer) (last int64, err error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // it only reads
	if last, err = s.lastImport(ctx, tx); err != nil {
		return 0, err
	}
	b := bufio.NewWriterSize(out, 1<<16)
	e := &exporter{out: b, linked: map[int64]bool{}}
	tables := s.Tables()
	for _, t := range tables {
		if t.Type == nil {
			continue
		}
		if _, err := e.nodes(ctx, tx, t, false, " WHERE uid > $1", last); err != nil {
			return 0, fmt.Errorf("%s: %w", t.Name, err)
		}
		for _, f := range t.Type.Fields {
			if f.Kind != model.Link || f.Reverse {
				continue
			}
			if err := e.pairs(ctx, tx, f, fmt.Sprintf("SELECT src, dst FROM (%s) p WHERE src > %d OR dst > %d", s.pairs(f), last, last)); err != nil {
				return 0, fmt.Errorf("%s: %w", f, err)
			}
		}
	}
	linked := slices.DeleteFunc(slices.Collect(maps.Keys(e.linked)), func(uid int64) bool { return uid > last })
	for _, t := range tables {
		if t.Type == nil {
			continue
		}
		if _, err := e.nodes(ctx, tx, t, true, " WHERE uid = ANY($1)", linked); err != nil {
			return 0, fmt.Errorf("%s: %w", t.Name, err)
		}
	}
	return last, b.Flush()
}

// identity is what makes a node the same in two databases: an @id, in its type or in the interface that wants it unique.
type identity struct {
	scope     *model.Type
	predicate string
	value     string
}

func identityOf(f *model.Field, value string) identity {
	if f.Unique != nil {
		return identity{f.Unique, f.Predicate, value}
	}
	return identity{f.Parent, f.Predicate, value}
}

// addMade adds to data, an export, the nodes that were made in old. They get new uids, since the export may use theirs.
// Where both say something, the export wins.
func (s *Store) addMade(ctx context.Context, data map[string]*triples, old *Store, r *Report) error {
	in, out := io.Pipe()
	var last int64
	go func() {
		var err error
		last, err = old.made(ctx, out)
		out.CloseWithError(err) // nil is the end
	}()
	was := &Report{Notes: map[string]int{}}
	made, err := readTriples(in, was)
	_ = in.CloseWithError(err) // for the writer, when a line is wrong
	if err != nil {
		return fmt.Errorf("the nodes to keep: %w", err)
	}

	types, err := s.typesOf(made, r)
	if err != nil {
		return err
	}
	// the nodes of the export that have the same @id
	ids, wanted, err := s.identities(made, types, nil)
	if err != nil {
		return err
	}
	exported, err := s.typesOf(data, nil)
	if err != nil {
		return err
	}
	_, same, err := s.identities(data, exported, wanted)
	if err != nil {
		return err
	}

	next, kept := r.lastUID, map[int64]bool{}
	place := map[int64]int64{} // in the new database
	for _, uid := range slices.Sorted(maps.Keys(types)) {
		t, found := types[uid], int64(0)
		for _, id := range ids[uid] {
			if found = same[id]; found != 0 {
				break
			}
		}
		if uid <= last && found == 0 && !hasXID(t) && exported[uid] == t {
			found = uid
		}
		switch {
		case found != 0:
			place[uid] = found
			if uid > last {
				r.note("%s: a node made in the old database is in the export too, which wins", t.Name)
			}
		case uid > last:
			next++
			place[uid], kept[uid] = next, true
			r.Kept++
		default:
			r.note("%s: a node that has a link with a kept one is not in the export any more", t.Name)
		}
	}
	for pred, l := range made {
		err := l.drain(func(uid int64, v []byte) error {
			if v[0] == '"' { // a value
				if kept[uid] {
					put(data, pred, place[uid], v)
				}
				return nil
			}
			dst, err := strconv.ParseInt(string(v), 0, 64)
			if err != nil {
				return err
			}
			if (kept[uid] || kept[dst]) && place[uid] != 0 && place[dst] != 0 {
				put(data, pred, place[uid], fmt.Appendf(nil, "%#x", place[dst]))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func put(data map[string]*triples, pred string, uid int64, value []byte) {
	if data[pred] == nil {
		data[pred] = &triples{}
	}
	data[pred].add(uid, value)
}

func hasXID(t *model.Type) bool {
	return slices.ContainsFunc(t.Fields, func(f *model.Field) bool { return f.XID })
}

// typesOf gives the types of the nodes, without the ones that are not in the schema: r says them, if any.
func (s *Store) typesOf(data map[string]*triples, r *Report) (map[int64]*model.Type, error) {
	byName, types := s.typeNames(), map[int64]*model.Type{}
	err := data["dgraph.type"].each(func(uid int64, v []byte) error {
		var name string
		if err := json.Unmarshal(v, &name); err != nil {
			return err
		}
		switch t := byName[name]; {
		case t == nil && r != nil:
			r.note("type %s of the old database is not in the schema", name)
		case t != nil && !t.Interface:
			types[uid] = t
		}
		return nil
	})
	return types, err
}

// identities gives the ones of each node, and the node of each one. With wanted, it only looks for these.
func (s *Store) identities(data map[string]*triples, types map[int64]*model.Type, wanted map[identity]int64) (map[int64][]identity, map[identity]int64, error) {
	of, nodes := map[int64][]identity{}, map[identity]int64{}
	seen := map[string]bool{}
	for _, t := range s.Model.Types {
		for _, f := range t.Fields {
			if !f.XID || t.Interface || seen[f.Predicate] {
				continue
			}
			seen[f.Predicate] = true
			err := data[f.Predicate].each(func(uid int64, v []byte) error {
				t := types[uid]
				if t == nil {
					return nil
				}
				i := slices.IndexFunc(t.Fields, func(g *model.Field) bool { return g.XID && g.Predicate == f.Predicate })
				if i < 0 {
					return nil
				}
				var text string
				if err := json.Unmarshal(v, &text); err != nil {
					return err
				}
				id := identityOf(t.Fields[i], text)
				if wanted != nil {
					if _, ok := wanted[id]; !ok {
						return nil
					}
				}
				of[uid], nodes[id] = append(of[uid], id), uid
				return nil
			})
			if err != nil {
				return nil, nil, err
			}
		}
	}
	return of, nodes, nil
}
