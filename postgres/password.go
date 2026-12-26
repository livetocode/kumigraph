package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/livetocode/kumigraph/plan"
)

const minPassword = 6

// hashPassword is the same as in Dgraph, so that an export of one can go to the other.
func hashPassword(plain string) (string, error) {
	if len(plain) < minPassword {
		return "", errors.New("Password too short, i.e. should have at least 6 chars") //nolint:staticcheck // the words of Dgraph
	}
	h, err := bcrypt.GenerateFromPassword([]byte(plain), bcrypt.DefaultCost)
	return string(h), err
}

// checkPassword narrows n to the nodes that have its password, or to nothing.
func (s *Store) checkPassword(ctx context.Context, q querier, n *plan.Node) (*plan.Node, error) {
	ids := plan.UIDs{}
	for _, t := range n.Type.Members {
		b := &builder{l: s.Layout}
		b.w("SELECT uid, ", quote(n.Password.Field.Name), " FROM ", quote(t.Name), " a WHERE ")
		b.filter(n.Filter, t, "a")
		b.w(" AND ", quote(n.Password.Field.Name), " IS NOT NULL")
		if b.err != nil {
			return nil, b.err
		}
		rows, err := q.Query(ctx, b.sql.String(), b.args...)
		if err != nil {
			return nil, err
		}
		var uid int64
		var hash string
		if _, err := pgx.ForEachRow(rows, []any{&uid, &hash}, func() error {
			if len(n.Password.Plain) >= minPassword && bcrypt.CompareHashAndPassword([]byte(hash), []byte(n.Password.Plain)) == nil {
				ids = append(ids, uint64(uid))
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	out := *n
	out.Password, out.Filter = nil, plan.And{ids, n.Filter}
	return &out, nil
}
