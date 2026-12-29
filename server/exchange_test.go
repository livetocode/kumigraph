package server

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/livetocode/kumigraph/schema"
)

// line counts the exchanges with PostgreSQL, and can lose the connection in one of them.
type line struct {
	exchanges atomic.Int32
	cut       atomic.Int32 // the exchange whose answer is lost, once
}

type lineConn struct {
	net.Conn
	l       *line
	reading atomic.Bool
	dead    atomic.Bool
}

func (c *lineConn) Write(b []byte) (int, error) {
	if c.reading.Swap(false) {
		if n := c.l.exchanges.Add(1); c.l.cut.CompareAndSwap(n, 0) {
			c.dead.Store(true)
		}
	}
	return c.Conn.Write(b)
}

func (c *lineConn) Read(b []byte) (int, error) {
	if c.dead.Load() {
		_ = c.Close()
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Read(b)
	c.reading.Store(true)
	return n, err
}

// through has s talk to PostgreSQL by a line, on one connection.
func through(t *testing.T, s *Server) *line {
	t.Helper()
	s.Wait() // the indexes are made on the side, with the pool that goes away
	l, config := &line{}, s.Store.Pool.Config()
	dial := config.ConnConfig.DialFunc
	config.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &lineConn{Conn: c, l: l}, nil
	}
	config.MaxConns, config.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	s.Store.Pool.Close()
	s.Store.Pool = pool
	t.Cleanup(pool.Close)
	return l
}

// Most of the time of a small mutation is spent on the way to PostgreSQL and back.
func TestExchanges(t *testing.T) {
	s := open(t, `type A { code: String! @id  n: Int  bs: [B] @hasInverse(field: a) } type B { code: String! @id  a: A }`)
	l := through(t, s)
	for _, c := range []struct {
		most int32
		q    string
	}{
		{2, `mutation { addA(input: [{code: "%d", bs: [{code: "%[1]d"}]}]) { numUids a { code bs { code } } } }`},
		{3, `mutation { addA(input: [{code: "1", n: %d}], upsert: true) { a { n } } }`}, // the lock is one more
		{2, `mutation { updateA(input: {filter: {code: {eq: "1"}}, set: {n: %d}}) { numUids a { n } } }`},
		{2, `mutation { deleteA(filter: {code: {eq: "%d"}}) { msg a { code } } }`},
		{1, `{ queryA(first: %d) { code } }`},
	} {
		must(t, s, fmt.Sprintf(c.q, 1)) // the first time also prepares the statements
		must(t, s, fmt.Sprintf(c.q, 2))
		before := l.exchanges.Load()
		must(t, s, fmt.Sprintf(c.q, 3))
		if n := l.exchanges.Load() - before; n > c.most {
			t.Errorf("%d exchanges instead of %d: %s", n, c.most, c.q)
		}
	}
}

// A connection that is lost at any moment never gives a node twice, nor a false promise.
func TestLostAtAnyMoment(t *testing.T) {
	s := open(t, `type A { n: Int @search }`)
	l := through(t, s)
	add := `mutation { addA(input: [{n: %d}]) { numUids } }`
	must(t, s, fmt.Sprintf(add, 0))
	unsure := 0
	for at := int32(1); at <= 3; at++ {
		l.cut.Store(l.exchanges.Load() + at)
		out := ask(s, fmt.Sprintf(add, at))
		l.cut.Store(0)
		found := strings.Count(ask(s, fmt.Sprintf(`{ queryA(filter: {n: {eq: %d}}) { n } }`, at)), `"n":`)
		switch {
		case strings.Contains(out, "may be done or not"):
			unsure++
			if found > 1 {
				t.Errorf("lost at %d: %d nodes", at, found)
			}
		case out != `{"data":{"addA":{"numUids":1}}}` || found != 1:
			t.Errorf("lost at %d: %d nodes, %s", at, found, out)
		}
	}
	if unsure != 1 { // the exchange that commits
		t.Errorf("%d answers say that nobody knows", unsure)
	}
}

// As in Dgraph, a mutation is done even if its answer cannot be given, and it says so.
func TestAnswerTooLargeAfterMutation(t *testing.T) {
	s := open(t, `type A { n: String! @id }`)
	s.Store.Limits.Answer = 1500
	long := strings.Repeat("x", 2000)
	check := func(q, data, left string) {
		t.Helper()
		ctx, done := s.Store.Track(t.Context())
		defer done()
		var b bytes.Buffer
		_, _ = s.Do(ctx, &schema.Request{Query: q}).WriteTo(&b)
		out := b.String()
		// "try again" would have the relay do it twice
		if !strings.Contains(out, "the mutation is done, but its answer") || !strings.Contains(out, data) || strings.Contains(out, "try again") {
			t.Error(out)
		}
		if got := ask(s, `{ aggregateA { count } }`); got != `{"data":{"aggregateA":{"count":`+left+`}}}` {
			t.Error(got)
		}
	}
	check(`mutation { addA(input: [{n: "`+long+`"}]) { numUids a { n } } }`, `"data":{"addA":{"numUids":1,"a":[]}}`, "1")
	check(`mutation { deleteA(filter: {}) { a { n } msg } }`, `"data":{"deleteA":{"a":[],"msg":"Deleted"}}`, "0")
}

// The room of an answer serves again for others: they must not mix.
func TestAnswersDoNotMix(t *testing.T) {
	s := open(t, `type A { id: ID!  n: Int @search  text: String }`)
	for i := range 8 {
		text := strings.Repeat(fmt.Sprint(i), 10_000)
		must(t, s, fmt.Sprintf(`mutation { addA(input: [{n: %d, text: "%s"}]) { numUids } }`, i, text))
	}
	squeeze := func(out string) string { // the long texts, to read a failure
		for i := range 8 {
			out = strings.ReplaceAll(out, strings.Repeat(fmt.Sprint(i), 10_000), fmt.Sprintf("<%d>", i))
		}
		return out
	}
	var all sync.WaitGroup
	for i := range 8 {
		all.Go(func() {
			for range 30 {
				for q, want := range map[string]string{
					fmt.Sprintf(`{ x: queryA(filter: {n: {eq: %d}}) { text } no: getA(id: "0xffff") { n } y: queryA(filter: {n: {eq: %d}}) { text } }`, i, 7-i): fmt.Sprintf(
						`{"data":{"x":[{"text":"<%d>"}],"no":null,"y":[{"text":"<%d>"}]}}`, i, 7-i),
					fmt.Sprintf(`mutation { updateA(input: {filter: {n: {eq: %d}}, set: {n: %[1]d}}) { a { text } } }`, i): fmt.Sprintf(
						`{"data":{"updateA":{"a":[{"text":"<%d>"}]}}}`, i),
				} {
					if out := squeeze(ask(s, q)); out != want {
						t.Errorf("got %.300s\nwant %s", out, want)
						return
					}
				}
			}
		})
	}
	all.Wait()
}
