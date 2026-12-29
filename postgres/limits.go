package postgres

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/livetocode/kumigraph/plan"
)

// Limits keep one request from taking the whole server down with it. Zero means no limit.
type Limits struct {
	Answer  int64   // bytes of one answer
	Answers int64   // bytes of all the answers that are being made or sent
	Nodes   float64 // nodes below one root object, as estimated before the query runs
}

// DefaultLimits suit a server of a few GB.
var DefaultLimits = Limits{Answer: 128 << 20, Answers: 256 << 20, Nodes: 1e6}

// usage is what the answer to one request takes. It lasts until the answer is sent.
type usage struct {
	total *atomic.Int64
	mine  atomic.Int64 // several reads of a request may run at once
}

type usageKey struct{}

// Track counts the size of the answers of the request that ctx is for. done gives the room back.
func (s *Store) Track(ctx context.Context) (_ context.Context, done func()) {
	u := &usage{total: &s.answers}
	return context.WithValue(ctx, usageKey{}, u), func() { u.total.Add(-u.mine.Load()) }
}

// Again gives back what the request of ctx took: it starts again from nothing.
func Again(ctx context.Context) {
	if u, _ := ctx.Value(usageKey{}).(*usage); u != nil {
		u.total.Add(-u.mine.Swap(0))
	}
}

func (s *Store) take(ctx context.Context, n int) error {
	u, _ := ctx.Value(usageKey{}).(*usage)
	if u == nil {
		return nil
	}
	mine := u.mine.Add(int64(n))
	total := u.total.Add(int64(n))
	if s.Limits.Answer > 0 && mine > s.Limits.Answer {
		return fmt.Errorf("the answer is larger than %d MB: ask for fewer nodes with first and offset, or for fewer fields", s.Limits.Answer>>20)
	}
	if s.Limits.Answers > 0 && total > s.Limits.Answers {
		return errors.New("the server is busy with other large answers: try again, or ask for fewer nodes")
	}
	return nil
}

// sizes are the numbers of rows of the tables, as PostgreSQL estimates them.
type sizes struct {
	sync.Mutex
	rows  map[string]float64
	bytes float64 // of the database
	at    time.Time
}

const sizesAge = 5 * time.Minute

// tableSizes returns the last sizes that were read. When they are old it has them read again on the side: the caller may
// hold a connection, and must not wait for a second one.
func (s *Store) tableSizes() map[string]float64 {
	s.sizes.Lock()
	defer s.sizes.Unlock()
	if time.Since(s.sizes.at) > sizesAge {
		s.sizes.at = time.Now()
		go func() {
			ctx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			_ = s.ReadSizes(ctx)
		}()
	}
	return s.sizes.rows
}

// ReadSizes reads the sizes of the tables, for the limit on the nodes.
func (s *Store) ReadSizes(ctx context.Context) error {
	rows, err := s.Pool.Query(ctx, "SELECT relname, greatest(reltuples, 0) FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'")
	if err != nil {
		return err
	}
	m := map[string]float64{}
	var name string
	var n float32
	if _, err := pgx.ForEachRow(rows, []any{&name, &n}, func() error { m[name] = float64(n); return nil }); err != nil {
		return err
	}
	var bytes int64
	if err := s.Pool.QueryRow(ctx, "SELECT pg_database_size(current_database())").Scan(&bytes); err != nil {
		return err
	}
	s.sizes.Lock()
	defer s.sizes.Unlock()
	s.sizes.rows, s.sizes.bytes, s.sizes.at = m, float64(bytes), time.Now()
	return nil
}

// Sizes returns the estimated number of nodes of each type, and the size of the database in bytes.
func (s *Store) Sizes() (nodes map[string]float64, bytes float64) {
	rows := s.tableSizes()
	nodes = map[string]float64{}
	for _, name := range s.Model.Names {
		if !s.Model.Types[name].Interface {
			nodes[name] = rows[name]
		}
	}
	s.sizes.Lock()
	defer s.sizes.Unlock()
	return nodes, s.sizes.bytes
}

// below estimates the nodes of the answer under one node of n, from the average size of each relation. A query that
// goes back and forth between two types multiplies them at each level.
func (s *Store) below(n *plan.Node, rows map[string]float64) float64 {
	total := 0.0
	for _, f := range n.Fields {
		if f.Child == nil || f.Child.Aggregate != nil {
			continue
		}
		each := 0.0
		for _, t := range n.Type.Members {
			if !f.For(t) {
				continue
			}
			own := t.Field(f.Def.Name)
			if own == nil {
				continue
			}
			k, fan := s.links[own], 1.0
			switch {
			case k.kind == linkTable:
				fan = rows[short(k.table)] / max(1, rows[t.Name])
			case k.kind == targetColumn && !k.exclusive:
				fan = 0
				for _, target := range own.Target.Members {
					fan += rows[target.Name] / max(1, rows[t.Name])
				}
			}
			each = max(each, fan)
		}
		if f.Child.First != nil {
			each = min(each, math.Abs(float64(*f.Child.First)))
		}
		total += each * (1 + s.below(f.Child, rows))
	}
	return total
}

func (s *Store) allowed(n *plan.Node) error {
	if s.Limits.Nodes == 0 || depth(n) < 3 {
		return nil
	}
	if e := s.below(n, s.tableSizes()); e > s.Limits.Nodes {
		return fmt.Errorf("this query would give about %.1g nodes under each %s, and the limit is %.0g: ask for fewer levels, "+
			"or use first in the nested lists", e, n.Type.Name, s.Limits.Nodes)
	}
	return nil
}

func depth(n *plan.Node) int {
	d := 0
	for _, f := range n.Fields {
		if f.Child != nil {
			d = max(d, depth(f.Child))
		}
	}
	return d + 1
}

// patience is how long a request waits for PostgreSQL to come back, after a restart for example.
const patience = 15 * time.Second

// again runs try, and runs it again while PostgreSQL cannot be reached. A connection lost in the middle gets one more
// try only: the request may be the reason. try returns safe = false when it may have changed the data.
func again(ctx context.Context, retried func(reason string), try func() (safe bool, err error)) error {
	end, losses := time.Now().Add(patience), 0
	for wait := 20 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		safe, err := try()
		if err == nil || !safe || ctx.Err() != nil || time.Now().After(end) {
			return err
		}
		var connect *pgconn.ConnectError
		var pg *pgconn.PgError
		switch {
		case errors.As(err, &connect):
		case errors.As(err, &pg) && !stops(pg):
			return err
		case pg != nil || lost(err):
			losses++
		default:
			return err
		}
		if losses > 1 {
			return err
		}
		retried("connection")
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
}
