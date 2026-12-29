package postgres

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// transaction is the one of a mutation. Going to PostgreSQL and back takes longer than most of its statements, so they go
// together as much as they can: the ones that begin it with the first question, and the commit with the last writes.
type transaction struct {
	conn  *pgxpool.Conn
	first pgx.Batch // what begins it, and is not sent yet
}

// transact runs do in a transaction, that do has to commit: without it, nothing is written.
func (s *Store) transact(ctx context.Context, do func(*transaction) error) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release() // it closes a connection that is still in a transaction, and PostgreSQL then undoes it
	t := &transaction{conn: conn}
	t.first.Queue("BEGIN")
	if s.Version > 0 {
		// The schema is the one of this server until the end: with another one, a mutation could forget a column that it
		// does not know.
		t.first.Queue("SELECT pg_advisory_xact_lock_shared($1)", schemaLock)
		t.first.Queue("SELECT 1 / (max(version) = $1)::int FROM kumigraph.schema", s.Version)
	}
	err = do(t)
	if conn.Conn().PgConn().TxStatus() != 'I' {
		_, _ = conn.Exec(ctx, "ROLLBACK") // if it fails, Release does it
	}
	return err
}

// send runs the statements of b, in one exchange.
func (t *transaction) send(ctx context.Context, b *pgx.Batch) error {
	all := &pgx.Batch{QueuedQueries: append(t.first.QueuedQueries, b.QueuedQueries...)}
	t.first = pgx.Batch{}
	if all.Len() == 0 {
		return nil
	}
	return t.conn.SendBatch(ctx, all).Close()
}

// commit runs the statements of b and commits, in one exchange. PostgreSQL leaves out what follows a statement that
// fails, the commit too. safe says that nothing is written for sure.
func (t *transaction) commit(ctx context.Context, b *pgx.Batch) (safe bool, err error) {
	reached := false
	b.Queue("COMMIT").Fn = func(r pgx.BatchResults) error {
		reached = true
		tag, err := r.Exec()
		if err == nil && tag.String() != "COMMIT" {
			err = pgx.ErrTxCommitRollback
		}
		return err
	}
	err = t.send(ctx, b)
	var refused *pgconn.PgError
	var early pgx.ErrPreprocessingBatch
	return err != nil && (errors.As(err, &early) || !reached && errors.As(err, &refused)), err
}

func (t *transaction) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := t.send(ctx, &pgx.Batch{}); err != nil {
		return nil, err
	}
	return t.conn.Query(ctx, sql, args...)
}

func (t *transaction) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := t.send(ctx, &pgx.Batch{}); err != nil {
		return noRow{err}
	}
	return t.conn.QueryRow(ctx, sql, args...)
}

type noRow struct{ err error }

func (r noRow) Scan(...any) error { return r.err }
