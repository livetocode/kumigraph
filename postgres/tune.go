package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// smallTable is the size, in bytes and without the long values, under which a table has no optional index: reading all of
// it takes about a millisecond, while each index costs something to each write.
const smallTable = 4 << 20

// Tuning is what Tune finds to do.
type Tuning struct{ Create, Drop []Index }

// Untuned compares the optional indexes with the ones that are worth having now. An index is worth it when the table is
// not small and the column has values. The answers are the same with or without it. All of them are, unless Tuned is set.
func (s *Store) Untuned(ctx context.Context) (t Tuning, err error) {
	return s.untuned(ctx, s.Pool, s.Layout)
}

func (s *Store) untuned(ctx context.Context, q querier, l *Layout) (t Tuning, err error) {
	type column struct{ table, name string }
	exists, big, empty := map[string]bool{}, map[string]bool{}, map[column]bool{}
	rows, err := q.Query(ctx, `SELECT 'index', relname, '' FROM pg_class JOIN pg_index ON indexrelid = oid WHERE relnamespace = 'public'::regnamespace AND indisvalid
UNION ALL SELECT 'big', relname, '' FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r' AND pg_relation_size(oid) >= $1
UNION ALL SELECT 'empty', tablename, attname FROM pg_stats WHERE schemaname = 'public' AND null_frac = 1`, int64(smallTable))
	if err != nil {
		return t, err
	}
	var kind, name, col string
	if _, err := pgx.ForEachRow(rows, []any{&kind, &name, &col}, func() error {
		switch kind {
		case "index":
			exists[name] = true
		case "big":
			big[name] = true
		case "empty":
			empty[column{name, col}] = true
		}
		return nil
	}); err != nil {
		return t, err
	}
	for _, i := range l.Indexes() {
		wanted := !i.Optional || !s.Tuned || big[i.Table] && !empty[column{i.Table, i.Column}]
		if wanted && !exists[i.Name] {
			t.Create = append(t.Create, i)
		} else if !wanted && exists[i.Name] {
			t.Drop = append(t.Drop, i)
		}
	}
	return t, nil
}

const tuneLock = schemaLock + 1

// Tune creates and drops indexes as Untuned says. The server may run meanwhile: the reads and the writes go on.
func (s *Store) Tune(ctx context.Context) (Tuning, error) { return s.TuneTo(ctx, s.Layout, nil) }

// TuneTo is Tune for a layout, that may not be the one of the store any more when it ends. It calls progress with the
// indexes that are left to make.
func (s *Store) TuneTo(ctx context.Context, l *Layout, progress func(left []Index)) (Tuning, error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return Tuning{}, err
	}
	defer conn.Release()
	// one server at a time: an index that another one is making looks like the rest of a failure
	for locked := false; ; {
		// not pg_advisory_lock: CREATE INDEX CONCURRENTLY waits for the statements in progress, and so for the ones that wait for it
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", tuneLock).Scan(&locked); err != nil {
			return Tuning{}, err
		}
		if locked {
			break
		}
		select {
		case <-ctx.Done():
			return Tuning{}, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	last := context.WithoutCancel(ctx)
	defer func() { _, _ = conn.Exec(last, "SELECT pg_advisory_unlock($1)", tuneLock) }() // a lost connection gives it back
	if s.Tuned {
		if _, err := conn.Exec(ctx, "ANALYZE"); err != nil {
			return Tuning{}, err
		}
	}
	t, err := s.untuned(ctx, conn, l)
	if err != nil {
		return t, err
	}
	drop := func(ctx context.Context, i Index) error {
		_, err := conn.Exec(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+quote(i.Name))
		return err
	}
	for _, i := range t.Drop {
		if err := drop(ctx, i); err != nil {
			return t, err
		}
	}
	for n, i := range t.Create {
		if progress != nil {
			progress(t.Create[n:])
		}
		if err := drop(ctx, i); err != nil { // one that was not finished
			return t, err
		}
		if _, err := conn.Exec(ctx, strings.Replace(i.SQL, "INDEX ", "INDEX CONCURRENTLY ", 1)); err != nil {
			_ = drop(last, i) // a failed build leaves an index that is not valid
			if i.Optional && tooLongFor(err) {
				slog.WarnContext(ctx, "no index: a text is too long for it", "index", i.Name, "error", err)
				continue
			}
			return t, fmt.Errorf("%s: %w", i.Name, err)
		}
	}
	if progress != nil {
		progress(nil)
	}
	return t, nil
}

func tooLongFor(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "54000"
}

// Recut cuts again the words of all the texts, after a change in text.go, and returns how many rows it changed.
func (s *Store) Recut(ctx context.Context) (changed int64, err error) {
	for _, t := range s.Tables() {
		for _, c := range t.Columns {
			if c.Words == "" {
				continue
			}
			n, err := recut(ctx, s.Pool, t.Name, c)
			if changed += n; err != nil {
				return changed, err
			}
		}
	}
	return changed, nil
}

type batcher interface {
	querier
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// recut fills c, a column of words, a thousand rows at a time.
func recut(ctx context.Context, q batcher, table string, c Column) (changed int64, err error) {
	from := quote(c.Field.Name)
	texts := from
	if !c.Field.List {
		texts = "ARRAY[" + from + "]"
	}
	col := quote(c.Name)
	read := fmt.Sprintf("SELECT uid, %s FROM %s WHERE uid > $1 AND %s IS NOT NULL ORDER BY uid LIMIT 1000", texts, quote(table), from)
	write := fmt.Sprintf("UPDATE %s SET %s = $1 WHERE uid = $2 AND %s IS DISTINCT FROM $1", quote(table), col, col)
	for last := int64(0); ; {
		rows, err := q.Query(ctx, read, last)
		if err != nil {
			return changed, err
		}
		var b pgx.Batch
		var texts []string
		if _, err = pgx.ForEachRow(rows, []any{&last, &texts}, func() error {
			b.Queue(write, words(c.Words, texts...), last)
			return nil
		}); err != nil {
			return changed, err
		}
		if b.Len() == 0 {
			return changed, nil
		}
		r := q.SendBatch(ctx, &b)
		for range b.Len() {
			tag, err := r.Exec()
			if err != nil {
				return changed, errors.Join(err, r.Close())
			}
			changed += tag.RowsAffected()
		}
		if err := r.Close(); err != nil {
			return changed, err
		}
	}
}
