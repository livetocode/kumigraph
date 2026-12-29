package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

// Store runs plans and mutations on one database.
type Store struct {
	*Layout
	Pool   *pgxpool.Pool
	Limits Limits
	// Tuned keeps only the indexes of @search that are worth it for the data, instead of all of them (see Untuned).
	Tuned bool
	// Version is the one of the schema in the database, that the mutations check. 0 when the database does not keep it.
	Version int64
	// OnRetry is called with the reason, when a request has to be done again.
	OnRetry func(reason string)

	answers  atomic.Int64
	sizes    sizes
	contents struct {
		sync.Mutex
		last   *Contents
		layout *Layout
		at     time.Time
	}
}

// Create makes the tables and the indexes in an empty database. All the indexes: Tune removes the ones that are not worth
// it once the data is there.
func (s *Store) Create(ctx context.Context) error {
	tables, indexes := s.DDL()
	for _, i := range indexes {
		tables = append(tables, i.SQL)
	}
	_, err := s.Pool.Exec(ctx, strings.Join(tables, ";\n"))
	return err
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Read runs a plan and returns the JSON value of the field f.
func (s *Store) Read(ctx context.Context, f schema.Field, n *plan.Node) ([]byte, x.GqlErrorList, error) {
	var out []byte
	var errs x.GqlErrorList
	err := again(ctx, s.retried, func() (_ bool, err error) {
		out, errs, err = s.read(ctx, s.Pool, f, n)
		return true, err
	})
	if s.Version > 0 && oldSchema(err) {
		return nil, nil, fmt.Errorf("%w (%w)", ErrOldSchema, err)
	}
	return out, errs, explained(err, true)
}

func (s *Store) read(ctx context.Context, q querier, f schema.Field, n *plan.Node) ([]byte, x.GqlErrorList, error) {
	if err := s.allowed(n); err != nil {
		return nil, nil, err
	}
	if n.Password != nil {
		var err error
		if n, err = s.checkPassword(ctx, q, n); err != nil {
			return nil, nil, err
		}
	}
	sql, args, err := s.Query(n)
	if err != nil {
		return nil, nil, err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	out, errs, err := s.answer(ctx, f, n, rows)
	if err != nil {
		stop() // else Close would read the rest of the rows
	}
	return out, errs, err
}

// answer makes the JSON value of f from the rows of its statement.
func (s *Store) answer(ctx context.Context, f schema.Field, n *plan.Node, rows pgx.Rows) ([]byte, x.GqlErrorList, error) {
	next := func() ([]byte, error) {
		if !rows.Next() {
			return nil, rows.Err()
		}
		return rows.RawValues()[0], nil
	}
	if n.Aggregate == nil && len(n.Type.Members) > 0 {
		return encodeRows(f, n, next, func(size int) error { return s.take(ctx, size) })
	}
	raw, err := next()
	if err != nil {
		return nil, nil, err
	}
	return encode(f, n, raw)
}

// Answer is what Read returns, for one field of a request.
type Answer struct {
	Data   []byte
	Errors x.GqlErrorList
	Err    error
}

const maxBatch = 200 // statements sent at once, below what the cache of prepared statements of pgx holds

// ReadAggregates runs the plans of several aggregates. They are sent together: a dashboard asks for hundreds of counts,
// and going to PostgreSQL and back takes longer than most of them.
func (s *Store) ReadAggregates(ctx context.Context, fields []schema.Field, plans []*plan.Node) []Answer {
	answers := make([]Answer, 0, len(plans))
	for from := 0; from < len(plans); from += maxBatch {
		to := min(from+maxBatch, len(plans))
		answers = append(answers, s.readBatch(ctx, fields[from:to], plans[from:to])...)
	}
	return answers
}

// Idle says how many more connections one request may use, up to most: none when others need them, so that a request that
// goes faster does not have them wait.
func (s *Store) Idle(most int) int {
	st := s.Pool.Stat()
	return max(0, min(most, int(st.MaxConns()/2-st.AcquiredConns())-1))
}

func (s *Store) readBatch(ctx context.Context, fields []schema.Field, plans []*plan.Node) []Answer {
	answers := make([]Answer, len(plans))
	raws := make([][]byte, len(plans))
	batch := &pgx.Batch{}
	failed := len(plans) == 1
	for i, n := range plans {
		sql, args, err := s.Query(n)
		if err == nil {
			err = s.allowed(n)
		}
		if err != nil {
			failed = true
			break
		}
		batch.Queue(sql, args...).QueryRow(func(row pgx.Row) error { return row.Scan(&raws[i]) })
	}
	// An error stops the whole batch: each plan then runs alone, and has its own answer or error.
	if failed || s.Pool.SendBatch(ctx, batch).Close() != nil {
		for i, n := range plans {
			a := &answers[i]
			a.Data, a.Errors, a.Err = s.Read(ctx, fields[i], n)
		}
		return answers
	}
	for i, n := range plans {
		a := &answers[i]
		a.Data, a.Errors, a.Err = encode(fields[i], n, raws[i])
	}
	return answers
}

// Mutate runs one mutation in a transaction, for somebody who has the given access, and returns the JSON value of its
// payload.
//
// Two mutations that write the same nodes may get in each other's way: a deadlock, or the same @id created
// twice. PostgreSQL then cancels one of them, and it runs again. Dgraph gives an error, "Please retry".
func (s *Store) Mutate(ctx context.Context, m schema.Mutation, access *plan.Access) ([]byte, x.GqlErrorList, error) {
	for try := 1; ; try++ {
		var out []byte
		var errs x.GqlErrorList
		var safe bool
		err := again(ctx, s.retried, func() (_ bool, err error) {
			out, errs, safe, err = s.mutate(ctx, m, access)
			return safe, err
		})
		var pg *pgconn.PgError
		var long *longText
		if try < maxTries && errors.As(err, &long) {
			if err = s.makeRoom(ctx, long); err == nil {
				continue
			}
		}
		if try == maxTries || !errors.As(err, &pg) || !retryable[pg.Code] {
			if pg != nil && s.Version > 0 && oldSchema(pg) {
				return nil, nil, ErrOldSchema
			}
			if err != nil {
				return nil, errs, explained(err, safe) // out says what would have been done
			}
			return out, errs, nil
		}
		s.retried(map[string]string{"40001": "serialization", "40P01": "deadlock", "23505": "duplicate"}[pg.Code])
		select {
		case <-ctx.Done():
			return nil, nil, explained(ctx.Err(), true)
		case <-time.After(time.Duration(rand.IntN(10*try)) * time.Millisecond):
		}
	}
}

const maxTries = 5

func (s *Store) retried(reason string) {
	if s.OnRetry != nil {
		s.OnRetry(reason)
	}
}

const maxIndexed = 2600 // bytes

// longText is the refusal of a text by an index. PostgreSQL does not always name the index.
type longText struct {
	error
	columns map[[2]string]bool // table and column
}

func (e *longText) Unwrap() error { return e.error }

// makeRoom handles a text that is too long for an index, about 2700 bytes. Dgraph has no such limit, so an index that only
// makes the requests faster goes away instead of the text. The other requests go on meanwhile.
func (s *Store) makeRoom(ctx context.Context, long *longText) error {
	dropped := false
	for _, i := range s.Indexes() {
		if !i.Optional || !long.columns[[2]string{i.Table, i.Column}] || strings.Contains(i.SQL, "hash") || strings.Contains(i.SQL, "trgm") {
			continue
		}
		slog.WarnContext(ctx, "dropping an index: a text is too long for it", "index", i.Name, "error", long)
		if _, err := s.Pool.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+quote(i.Name)); err != nil {
			return err
		}
		dropped = true
	}
	if dropped {
		return nil
	}
	return fmt.Errorf("a text is too long for an index of PostgreSQL, which takes about 2700 bytes: %w", long.error)
}

// serialization_failure, deadlock_detected and unique_violation
var retryable = map[string]bool{"40001": true, "40P01": true, "23505": true}

// Writes gives a text that changes with each write that is committed, whoever made it: the transactions that this moment
// sees. It costs nothing to the writes. But it is the one of the whole server, so the writes of its other databases, and
// some of its own work, change it too.
func (s *Store) Writes(ctx context.Context) (text string, err error) {
	err = s.Pool.QueryRow(ctx, "SELECT pg_current_snapshot()::text").Scan(&text)
	return text, err
}

// oldSchema recognizes the errors of a server that does not know the last schema: the division of transact, or a read of a
// table or of a column that does not exist any more.
func oldSchema(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && (pg.Code == "22012" || pg.Code == "42P01" || pg.Code == "42703")
}

// mutate says with safe that nothing is written for sure. After a connection lost during the commit, nobody knows.
//
// The last writes, the read of the payload and the commit are one exchange, unless a rule has to see the new nodes first.
// An answer that cannot be given is then an error of a mutation that is done, as in Dgraph.
func (s *Store) mutate(ctx context.Context, m schema.Mutation, access *plan.Access) (out []byte, errs x.GqlErrorList, safe bool, err error) {
	safe = true
	w := newWriter(ctx, s.Layout, m, access)
	err = s.transact(ctx, func(tx *transaction) error {
		m.QueryField() // it gives the @cascade of the mutation to the payload
		w.tx = tx
		if err := w.mutate(m); err != nil {
			return err
		}
		reads := &pgx.Batch{}
		answers, err := s.payload(ctx, m, access, w.roots, reads)
		if err != nil {
			return err
		}
		all := &pgx.Batch{QueuedQueries: slices.Concat(w.last.QueuedQueries, reads.QueuedQueries)}
		if m.MutationType() == schema.DeleteMutation { // the payload shows the nodes as they were
			all.QueuedQueries = slices.Concat(reads.QueuedQueries, w.last.QueuedQueries)
		}
		if safe, err = tx.commit(ctx, all); err == nil {
			out, errs = payloadJSON(m, w.numUids, answers)
		}
		return err
	})
	if tooLongFor(err) && len(w.long) > 0 {
		err = &longText{err, w.long}
	}
	return out, errs, safe, err
}

// payload adds to b the reads of the nodes in the payload of m. The answers are there once b is done.
func (s *Store) payload(ctx context.Context, m schema.Mutation, access *plan.Access, roots []node, b *pgx.Batch) ([]*Answer, error) {
	ids := make(plan.UIDs, len(roots))
	for i, n := range roots {
		ids[i] = uint64(n.uid)
	}
	fields := m.SelectionSet()
	answers := make([]*Answer, len(fields))
	for i, f := range fields {
		if name := f.Name(); name == schema.Typename || name == schema.NumUid || name == schema.Msg {
			continue
		}
		n, err := plan.Select(access, f)
		if err != nil {
			return nil, err
		}
		n.Filter = plan.And{ids, orTrue(n.Filter)}
		if err := s.allowed(n); err != nil {
			return nil, err
		}
		sql, args, err := s.Query(n)
		if err != nil {
			return nil, err
		}
		a := &Answer{}
		answers[i] = a
		b.Queue(sql, args...).Query(func(rows pgx.Rows) error {
			a.Data, a.Errors, a.Err = s.answer(ctx, f, n, rows)
			return nil // an error of PostgreSQL is the one of rows, and stops the mutation
		})
	}
	return answers, nil
}

// payloadJSON writes the payload of a mutation that is done.
func payloadJSON(m schema.Mutation, numUids int, answers []*Answer) (out []byte, errs x.GqlErrorList) {
	out = []byte{'{'}
	for i, f := range m.SelectionSet() {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, fmt.Sprintf("%q:", f.ResponseName())...)
		switch f.Name() {
		case schema.Typename:
			out = append(out, fmt.Sprintf("%q", m.Type().Name())...)
		case schema.NumUid:
			out = append(out, fmt.Sprint(numUids)...)
		case schema.Msg:
			msg := `"Deleted"`
			if numUids == 0 {
				msg = `"No nodes were deleted"`
			}
			out = append(out, msg...)
		default:
			a := answers[i]
			switch {
			case a.Err != nil:
				// Not the text of the error: the relay would read "try again" in it, and do the mutation twice.
				slog.Warn("a mutation is done without its answer", "mutation", m.Name(), "error", a.Err)
				a.Errors = x.GqlErrorList{f.GqlErrorf([]any{f.ResponseName()},
					"the mutation is done, but its answer cannot be given, it may be too large: ask for fewer nodes or fields")}
				out = append(out, schema.JsonEmptyList...) // as Dgraph
			case a.Data == nil:
				out = append(out, schema.JsonNull...)
			default:
				out = append(out, a.Data...)
				Release(a.Data)
			}
			for _, one := range a.Errors {
				one.Path = append([]any{m.ResponseName()}, one.Path...)
			}
			errs = append(errs, a.Errors...)
		}
	}
	return append(out, '}'), errs
}

func orTrue(e plan.Expr) plan.Expr {
	if e == nil {
		return plan.And{}
	}
	return e
}
