package postgres

import (
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/plan"
)

// The rules of @auth on the mutations, as in Dgraph:
//   - an update, an upsert and a delete leave alone, in silence, the nodes that they are not allowed on (find, locked);
//   - a node that is created and does not meet the rule of its type undoes the whole mutation (checkNew);
//   - so does a link taken from a node that may not be updated (checkTaken).

// denied makes a new error each time: the server adds the path of the request to it.
func denied(what string) error { return x.GqlErrorf("%s because authorization failed", what) }

// debug hides, from those who may not see all the nodes of t, an error that would tell that one exists: only a server in
// debug mode sends it.
func (w *writer) debug(t *model.Type) string {
	if w.access.Hides(t) {
		return "GraphQL debug: "
	}
	return ""
}

// locked locks the nodes that may be updated, and returns them.
func (w *writer) locked(t *model.Type, uids []int64) ([]int64, error) {
	g, err := w.access.Guard(t, plan.Update)
	if err != nil {
		return nil, err
	}
	b := &builder{l: w.l}
	b.w("SELECT uid FROM ", quote(t.Name), " a WHERE uid = ANY(", b.arg(uids), ") AND ")
	b.filter(g.Expr, t, "a")
	b.w(" ORDER BY uid FOR NO KEY UPDATE")
	if b.err != nil {
		return nil, b.err
	}
	rows, err := w.tx.Query(w.ctx, b.sql.String(), b.args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// checkNew verifies the nodes that the mutation created, once they have their values and their links.
func (w *writer) checkNew() error {
	byType := map[*model.Type][]int64{}
	var types []*model.Type
	for _, uid := range w.newUIDs {
		t := w.news[uid].t
		if byType[t] == nil {
			types = append(types, t)
		}
		byType[t] = append(byType[t], uid)
	}
	for _, t := range types {
		g, err := w.access.Guard(t, plan.Add)
		if err != nil {
			return err
		}
		if g.Expr == nil {
			continue
		}
		if g.Denied {
			return denied("mutation failed")
		}
		b := &builder{l: w.l}
		b.w("SELECT count(*) FROM ", quote(t.Name), " a WHERE uid = ANY(", b.arg(byType[t]), ") AND ")
		b.filter(g.Expr, t, "a")
		if b.err != nil {
			return b.err
		}
		var allowed int
		if err := w.tx.QueryRow(w.ctx, b.sql.String(), b.args...).Scan(&allowed); err != nil {
			return err
		}
		if allowed != len(byType[t]) {
			return denied("mutation failed")
		}
	}
	return nil
}

// take notes that a link from n to target by f may replace others, when one of the directions has a single target: the
// node that loses it is changed too.
func (w *writer) take(f *model.Field, n, target node) error {
	if f.Inverse == nil {
		return nil
	}
	note := func(f *model.Field, from, to node) error {
		if f.List || from.uid == 0 || w.news[from.uid] != nil {
			return nil
		}
		g, err := w.access.Guard(f.Target, plan.Update)
		if err != nil || g.Expr == nil {
			return err
		}
		p := w.taken[f]
		if p == nil {
			p = &pairs{}
			w.taken[f] = p
		}
		p.src, p.dst = append(p.src, from.uid), append(p.dst, to.uid)
		return nil
	}
	if err := note(f, n, target); err != nil {
		return err
	}
	return note(target.t.Field(f.Inverse.Name), target, n)
}

// checkTaken verifies that the nodes that lose a link may be updated. Like Dgraph, it leaves out the types whose rule
// refuses everybody with these claims, without looking at the nodes.
func (w *writer) checkTaken() error {
	fields := make([]*model.Field, 0, len(w.taken))
	for f := range w.taken {
		fields = append(fields, f)
	}
	slices.SortFunc(fields, func(a, b *model.Field) int { return strings.Compare(a.String(), b.String()) })
	for _, f := range fields {
		for _, loser := range f.Target.Members {
			g, err := w.access.Guard(loser, plan.Update)
			if err != nil {
				return err
			}
			if g.Expr == nil || g.Denied {
				continue
			}
			p, b := w.taken[f], &builder{l: w.l}
			b.w("SELECT EXISTS (SELECT 1 FROM unnest(", b.arg(p.src), "::bigint[], ", b.arg(p.dst), "::bigint[]) AS v(uid, kept) JOIN ",
				quote(f.Parent.Name), " s ON s.uid = v.uid WHERE EXISTS (SELECT 1", b.targets(f, "s", loser, "l"), " AND l.uid <> v.kept AND (")
			b.filter(g.Expr, loser, "l")
			b.w(") IS NOT TRUE))")
			if b.err != nil {
				return b.err
			}
			var refused bool
			if err := w.tx.QueryRow(w.ctx, b.sql.String(), b.args...).Scan(&refused); err != nil {
				return err
			}
			if refused {
				return denied("couldn't rewrite query for mutation " + w.name)
			}
		}
	}
	return nil
}
