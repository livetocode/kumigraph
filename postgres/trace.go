package postgres

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Trace gathers the SQL statements that a request runs.
type Trace struct {
	// KeepArgs keeps the values too, for Explain. They may be large.
	KeepArgs bool

	mu         sync.Mutex
	statements []Statement
	count      int
	time       time.Duration
	running    int       // statements, of several connections
	since      time.Time // when the first of them started
}

// Statement is one statement that ran. The ones of a batch have the time of the whole batch.
type Statement struct {
	SQL  string
	Args []any
	Time time.Duration
	Err  error
}

const maxStatements = 20 // that a trace keeps; a mutation may run thousands of them

type traceKey struct{}

// WithTrace has t gather the statements that run with the context.
func WithTrace(ctx context.Context, t *Trace) context.Context {
	return context.WithValue(ctx, traceKey{}, t)
}

// Statements returns the first statements, how many there were in all, and the time that they took.
func (t *Trace) Statements() (first []Statement, count int, took time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.statements, t.count, t.time
}

func (t *Trace) add(s Statement) {
	t.count++
	if len(t.statements) < maxStatements {
		if !t.KeepArgs {
			s.Args = nil
		}
		t.statements = append(t.statements, s)
	}
}

// tracer connects pgx to the trace of the context.
type tracer struct{}

type running struct {
	trace      *Trace
	start      time.Time
	statements []Statement // the first ones
	more       int
}

type runningKey struct{}

func start(ctx context.Context, first ...Statement) context.Context {
	t, _ := ctx.Value(traceKey{}).(*Trace)
	if t == nil {
		return ctx
	}
	now := time.Now()
	t.mu.Lock()
	if t.running++; t.running == 1 {
		t.since = now
	}
	t.mu.Unlock()
	return context.WithValue(ctx, runningKey{}, &running{trace: t, start: now, statements: first})
}

func end(ctx context.Context, err error) {
	r, _ := ctx.Value(runningKey{}).(*running)
	if r == nil {
		return
	}
	took := time.Since(r.start)
	r.trace.mu.Lock()
	defer r.trace.mu.Unlock()
	if r.trace.running--; r.trace.running == 0 { // what runs at the same time counts once
		r.trace.time += time.Since(r.trace.since)
	}
	r.trace.count += r.more
	for _, s := range r.statements {
		s.Time = took
		if s.Err == nil {
			s.Err = err
		}
		r.trace.add(s)
	}
}

func (tracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	return start(ctx, Statement{SQL: d.SQL, Args: d.Args})
}

func (tracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	end(ctx, d.Err)
}

func (tracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return start(ctx)
}

func (tracer) TraceBatchQuery(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchQueryData) {
	r, _ := ctx.Value(runningKey{}).(*running)
	switch {
	case r == nil:
	case len(r.statements) == maxStatements:
		r.more++
	default:
		r.statements = append(r.statements, Statement{SQL: d.SQL, Args: d.Args, Err: d.Err})
	}
}

func (tracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceBatchEndData) {
	end(ctx, d.Err)
}

// Explain asks PostgreSQL how it runs a statement that only reads. With analyze it runs it again, to measure each step.
func (s *Store) Explain(ctx context.Context, st Statement, analyze bool) (string, error) {
	if !strings.HasPrefix(st.SQL, "SELECT") && !strings.HasPrefix(st.SQL, "WITH") {
		return "", fmt.Errorf("only the reads can be explained")
	}
	option := ""
	if analyze {
		option = "(ANALYZE, BUFFERS) "
	}
	rows, err := s.Pool.Query(ctx, "EXPLAIN "+option+st.SQL, st.Args...)
	if err != nil {
		return "", err
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return strings.Join(lines, "\n"), err
}
