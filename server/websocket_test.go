package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"

	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

// The tests of Dgraph on the subscriptions are in compat/subscription. Here is what they do not cover.

const watched = `type A @withSubscription { n: String! @id v: Int }`

type client struct {
	*testing.T
	conn *websocket.Conn
}

func serve(t *testing.T, input string, change func(*Server)) (*Server, string) {
	t.Helper()
	s := open(t, input)
	s.PollInterval = 20 * time.Millisecond
	if change != nil {
		change(s)
	}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	t.Cleanup(s.Close)
	return s, ts.URL
}

func dial(t *testing.T, url, protocol string) *client {
	t.Helper()
	conn, _, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{Subprotocols: []string{protocol}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	return &client{t, conn}
}

func (c *client) say(text string) {
	c.Helper()
	if err := c.conn.Write(c.Context(), websocket.MessageText, []byte(text)); err != nil {
		c.Fatal(err)
	}
}

func (c *client) hear(want string) {
	c.Helper()
	ctx, stop := context.WithTimeout(c.Context(), 10*time.Second)
	defer stop()
	var m struct {
		Type    string          `json:"type"`
		ID      string          `json:"id"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := wsjson.Read(ctx, c.conn, &m); err != nil {
		c.Fatalf("%v, want %s", err, want)
	}
	if got := strings.TrimSpace(m.Type + " " + m.ID + " " + string(m.Payload)); got != want {
		c.Fatalf("%s\nwant %s", got, want)
	}
}

func (c *client) closed(want websocket.StatusCode) {
	c.Helper()
	ctx, stop := context.WithTimeout(c.Context(), 10*time.Second)
	defer stop()
	_, b, err := c.conn.Read(ctx)
	if got := websocket.CloseStatus(err); got != want {
		c.Fatalf("%s %v, want %d", b, err, want)
	}
}

func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !f(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

func (s *Server) counts() (open, feeds, conns int) {
	s.subscriptions.mu.Lock()
	defer s.subscriptions.mu.Unlock()
	return s.open, len(s.feeds), s.conns
}

const ask1 = `{"id":"1","type":"subscribe","payload":{"query":"subscription($n: String!) { getA(n: $n) { v } }","variables":{"n":"x"}}}`

func TestNewProtocol(t *testing.T) {
	s, url := serve(t, watched, nil)
	c := dial(t, url, newProtocol)
	c.say(`{"type":"connection_init"}`)
	c.hear("connection_ack")
	c.say(`{"type":"ping","payload":{"a":1}}`)
	c.hear(`pong  {"a":1}`)
	c.say(ask1)
	c.hear(`next 1 {"data":{"getA":null}}`)
	must(t, s, `mutation { addA(input: [{n: "x", v: 1}]) { numUids } }`)
	c.hear(`next 1 {"data":{"getA":{"v":1}}}`)
	must(t, s, `mutation { addA(input: [{n: "y", v: 1}]) { numUids } }`) // it changes nothing for this query
	c.say(`{"id":"2","type":"subscribe","payload":{"query":"subscription { queryB { v } }"}}`)
	c.hear(`error 2 [{"message":"Cannot query field \"queryB\" on type \"Subscription\". Did you mean \"queryA\"?","locations":[{"line":1,"column":16}]}]`)
	c.say(`{"id":"2","type":"subscribe","payload":{"query":"mutation { deleteA(filter: {}) { numUids } }"}}`)
	c.hear(`error 2 [{"message":"given GraphQL operation is not a subscription"}]`)
	c.say(`{"id":"2","type":"subscribe","payload":{"query":"subscription { aggregateA { count } }"}}`)
	c.hear(`next 2 {"data":{"aggregateA":{"count":2}}}`)
	c.say(`{"id":"1","type":"complete"}`)
	until(t, "the first one goes on", func() bool { open, feeds, _ := s.counts(); return open == 1 && feeds == 1 })
	must(t, s, `mutation { updateA(input: {filter: {n: {eq: "x"}}, set: {v: 2}}) { numUids } }`)
	c.say(ask1) // the name is free again
	c.hear(`next 1 {"data":{"getA":{"v":2}}}`)
	if err := s.Update(t.Context(), watched+` type B { v: Int }`); err != nil {
		t.Fatal(err)
	}
	ends := map[string]bool{}
	for range 2 {
		var m message
		if err := wsjson.Read(t.Context(), c.conn, &m); err != nil || m.Type != "complete" {
			t.Fatal(m, err)
		}
		ends[m.ID] = true
	}
	if !ends["1"] || !ends["2"] {
		t.Error(ends)
	}
	c.say(ask1)
	c.hear(`next 1 {"data":{"getA":{"v":2}}}`)
	_ = c.conn.CloseNow()
	until(t, "the subscription of a client that left stays", func() bool { open, feeds, conns := s.counts(); return open+feeds+conns == 0 })
}

func TestNewProtocolCloses(t *testing.T) {
	_, url := serve(t, watched, nil)
	const begin = `{"type":"connection_init"}`
	for name, tc := range map[string]struct {
		say  []string
		want websocket.StatusCode
	}{
		"before init":  {[]string{ask1}, unauthorized},
		"twice":        {[]string{begin, begin}, tooManyInits},
		"not JSON":     {[]string{"{"}, badMessage},
		"unknown":      {[]string{begin, `{"type":"start"}`}, badMessage},
		"no id":        {[]string{begin, `{"type":"subscribe","payload":{"query":"subscription { queryA { v } }"}}`}, badMessage},
		"no query":     {[]string{begin, `{"type":"subscribe","id":"1"}`}, badMessage},
		"bad payload":  {[]string{`{"type":"connection_init","payload":[]}`}, badMessage},
		"the same id":  {[]string{begin, ask1, ask1}, sameID},
		"long message": {[]string{begin, `{"type":"ping","payload":"` + strings.Repeat("x", maxMessage) + `"}`}, websocket.StatusMessageTooBig},
	} {
		t.Run(name, func(t *testing.T) {
			c := dial(t, url, newProtocol)
			for _, text := range tc.say {
				c.say(text)
			}
			for {
				ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
				_, _, err := c.conn.Read(ctx) // the answers before the end
				stop()
				if err == nil {
					continue
				}
				if got := websocket.CloseStatus(err); got != tc.want {
					t.Errorf("%v, want %d", err, tc.want)
				}
				return
			}
		})
	}
	dial(t, url, "mqtt").closed(noProtocol)
}

func TestOldProtocol(t *testing.T) {
	s, url := serve(t, watched, nil)
	c := dial(t, url, oldProtocol)
	c.say(`{"type":"connection_init","payload":{}}`)
	c.hear("connection_ack")
	c.say(`{"type":"ka"}`)
	c.hear("ka")
	c.say(`{"type":"what","id":"9"}`)
	c.hear(`error 9 {"message":"unknown operation message of type: what"}`)
	c.say(`{"type":"start","payload":{"query":"subscription { queryA { v } }"}}`)
	c.hear(`connection_error  {"message":"missing ID for start operation"}`)
	c.say(`{"type":"start","id":"1","payload":{"query":"{ queryA { v } }"}}`)
	c.hear(`error 1 {"message":"given GraphQL operation is not a subscription"}`)
	c.hear("complete 1")
	c.say(strings.Replace(ask1, "subscribe", "start", 1))
	c.hear(`data 1 {"data":{"getA":null}}`)
	c.say(`{"type":"start","id":"1","payload":{"query":"subscription { aggregateA { count } }"}}`)
	c.hear(`data 1 {"data":{"aggregateA":{"count":0}}}`)
	if open, feeds, _ := s.counts(); open != 1 || feeds != 1 {
		t.Errorf("%d subscriptions and %d queries after a replacement", open, feeds)
	}
	c.say(`{"type":"stop","id":"1"}`)
	c.hear("complete 1")
	c.say(`{"type":"connection_terminate"}`)
	c.closed(websocket.StatusNormalClosure)
}

// The same query with the same rights is asked once for all the clients, and another token does not share it.
func TestSharedSubscription(t *testing.T) {
	s, url := serve(t, `type T @withSubscription @auth(query: { rule: "query($USER: String!) { queryT(filter: {owner: {eq: $USER}}) { __typename } }" }) { owner: String! @search(by: [hash]) }`+"\n"+authLine, nil)
	must(t, s, `mutation { addT(input: [{owner: "ann"}, {owner: "bob"}]) { numUids } }`)
	begin := func(user string) *client {
		c := dial(t, url, newProtocol)
		c.say(`{"type":"connection_init","payload":{"x-auth":"` + sign(t, map[string]any{"ns": map[string]any{"USER": user}}) + `"}}`)
		c.hear("connection_ack")
		c.say(`{"id":"1","type":"subscribe","payload":{"query":"subscription { queryT { owner } }"}}`)
		c.hear(`next 1 {"data":{"queryT":[{"owner":"` + user + `"}]}}`)
		return c
	}
	ann, again, bob := begin("ann"), begin("ann"), begin("bob")
	if open, feeds, _ := s.counts(); open != 3 || feeds != 2 {
		t.Fatalf("%d subscriptions, %d queries", open, feeds)
	}
	must(t, s, `mutation { addT(input: [{owner: "ann"}]) { numUids } }`)
	for _, c := range []*client{ann, again} {
		c.hear(`next 1 {"data":{"queryT":[{"owner":"ann"},{"owner":"ann"}]}}`)
	}
	must(t, s, `mutation { addT(input: [{owner: "bob"}]) { numUids } }`)
	bob.hear(`next 1 {"data":{"queryT":[{"owner":"bob"},{"owner":"bob"}]}}`) // and not the one of ann before
	c := dial(t, url, newProtocol)
	c.say(`{"type":"connection_init","payload":{"X-Auth":"nonsense"}}`)
	c.hear("connection_ack")
	c.say(`{"id":"1","type":"subscribe","payload":{"query":"subscription { queryT { owner } }"}}`)
	c.hear(`error 1 [{"message":"unable to parse jwt token:token is malformed: token contains an invalid number of segments"}]`)
}

// A client is told of what any server of the database writes, and not only of the writes of the one that it is connected to.
func TestSubscriptionOfAnotherServer(t *testing.T) {
	s, url := serve(t, watched, nil)
	other, err := New(watched)
	if err != nil {
		t.Fatal(err)
	}
	if other.Store.Pool, err = postgres.Open(t.Context(), s.Store.Pool.Config().ConnString()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Store.Pool.Close)
	if err := other.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	must(t, other, `mutation { addA(input: [{n: "x", v: 1}]) { numUids } }`)
	c := dial(t, url, newProtocol)
	c.say(`{"type":"connection_init"}`)
	c.hear("connection_ack")
	c.say(ask1)
	c.hear(`next 1 {"data":{"getA":{"v":1}}}`)
	must(t, other, `mutation { updateA(input: {filter: {n: {eq: "x"}}, set: {v: 2}}) { numUids } }`)
	c.hear(`next 1 {"data":{"getA":{"v":2}}}`)
}

// The query is asked again when something was written, when a client comes, and when nobody knows. Otherwise it is not.
func TestQuietSubscription(t *testing.T) {
	var state atomic.Value // instead of the one of PostgreSQL, that the other tests change
	state.Store("1")
	var checks atomic.Int64
	s, url := serve(t, watched, func(s *Server) {
		s.writes = func(context.Context) (string, error) {
			checks.Add(1)
			if v := state.Load().(string); v != "" {
				return v, nil
			}
			return "", errors.New("gone")
		}
	})
	asked := func() string { // the queries of the subscriptions, whatever their result
		all, err := s.metrics.registry.Gather()
		if err != nil {
			t.Error(err)
		}
		for _, one := range all {
			if one.GetName() == "kumigraph_requests_total" {
				return one.String()
			}
		}
		return ""
	}
	begin := func(want string) *client {
		c := dial(t, url, newProtocol)
		c.say(`{"type":"connection_init"}`)
		c.hear("connection_ack")
		c.say(ask1)
		c.hear(want)
		return c
	}
	quiet := func() {
		t.Helper()
		checked, start := checks.Load(), time.Now()
		until(t, "the queries are asked for nothing", func() bool { // once what is in progress is over
			before := asked()
			time.Sleep(10 * s.PollInterval)
			return asked() == before
		})
		// once for all the subscriptions, whatever their number
		if n := checks.Load() - checked; n < 1 || n > int64(time.Since(start)/s.PollInterval)+1 {
			t.Fatalf("%d checks in %s", n, time.Since(start))
		}
	}
	first := begin(`next 1 {"data":{"getA":null}}`)
	many := dial(t, url, newProtocol)
	many.say(`{"type":"connection_init"}`)
	many.hear("connection_ack")
	for i := range 20 { // each one with a query of its own
		many.say(fmt.Sprintf(`{"id":"%d","type":"subscribe","payload":{"query":"subscription { getA(n: \"other%[1]d\") { v } }"}}`, i))
		many.hear(fmt.Sprintf(`next %d {"data":{"getA":null}}`, i))
	}
	if _, feeds, _ := s.counts(); feeds != 21 {
		t.Fatalf("%d queries", feeds)
	}
	quiet()
	must(t, s, `mutation { addA(input: [{n: "x", v: 1}]) { numUids } }`)
	quiet() // the state decides alone
	// the one that comes has the new data, and the feed asks once more for everybody
	second := begin(`next 1 {"data":{"getA":{"v":1}}}`)
	first.hear(`next 1 {"data":{"getA":{"v":1}}}`)
	quiet()
	must(t, s, `mutation { updateA(input: {filter: {n: {eq: "x"}}, set: {v: 2}}) { numUids } }`)
	state.Store("2")
	first.hear(`next 1 {"data":{"getA":{"v":2}}}`)
	second.hear(`next 1 {"data":{"getA":{"v":2}}}`)
	quiet()
	state.Store("")
	must(t, s, `mutation { updateA(input: {filter: {n: {eq: "x"}}, set: {v: 3}}) { numUids } }`)
	first.hear(`next 1 {"data":{"getA":{"v":3}}}`)
	for range 3 {
		before := asked()
		until(t, "the query is not asked without the state", func() bool { return asked() != before })
	}
	state.Store("3")
	for _, c := range []*client{first, second, many} {
		_ = c.conn.CloseNow()
	}
	until(t, "the feeds stay", func() bool { _, feeds, _ := s.counts(); return feeds == 0 })
	time.Sleep(3 * s.PollInterval)
	checked := checks.Load()
	time.Sleep(5 * s.PollInterval)
	if checks.Load() != checked {
		t.Error("the writes are checked without subscriptions")
	}
	begin(`next 1 {"data":{"getA":{"v":3}}}`)
	quiet()
	// a new schema ends the subscriptions, even if this server learns it after it saw the last write
	third := begin(`next 1 {"data":{"getA":{"v":3}}}`)
	quiet()
	if err := s.Update(t.Context(), watched+` type B { n: String! @id }`); err != nil {
		t.Fatal(err)
	}
	third.hear("complete 1")
}

// A transaction that ends after a later one is a write too.
func TestWrites(t *testing.T) {
	s, ctx := open(t, watched), t.Context()
	state := func() string {
		t.Helper()
		text, err := s.Store.Writes(ctx)
		if err != nil || text == "" {
			t.Fatal(text, err)
		}
		return text
	}
	begin := func(n string) pgx.Tx {
		t.Helper()
		tx, err := s.Store.Pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // it says that it is over
		if _, err := tx.Exec(ctx, `INSERT INTO "A" (n) VALUES ($1)`, n); err != nil {
			t.Fatal(err)
		}
		return tx
	}
	early, late := begin("a"), begin("b")
	for _, tx := range []pgx.Tx{late, early} {
		before := state()
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if after := state(); after == before {
			t.Errorf("still %s", after)
		}
	}
}

func TestSubscriptionLimit(t *testing.T) {
	s, url := serve(t, watched, func(s *Server) { s.MaxSubscriptions = 1 })
	c := dial(t, url, newProtocol)
	c.say(`{"type":"connection_init"}`)
	c.hear("connection_ack")
	c.say(ask1)
	c.hear(`next 1 {"data":{"getA":null}}`)
	c.say(strings.Replace(ask1, `"id":"1"`, `"id":"2"`, 1))
	c.hear(`error 2 [{"message":"the server already has 1 subscriptions: try again later"}]`)
	_, resp, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{Subprotocols: []string{newProtocol}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Error(err)
	}
	_ = c.conn.CloseNow()
	until(t, "the room is not given back", func() bool { open, _, conns := s.counts(); return open+conns == 0 })
}

// A client must connect again after a stop, so it is not told that its subscription is complete.
func TestStopWithSubscriptions(t *testing.T) {
	s, url := serve(t, watched, nil)
	c := dial(t, url, newProtocol)
	c.say(`{"type":"connection_init"}`)
	c.hear("connection_ack")
	c.say(ask1)
	c.hear(`next 1 {"data":{"getA":null}}`)
	ended := make(chan struct{})
	go func() { s.Close(); close(ended) }()
	c.closed(websocket.StatusGoingAway)
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Error("the server does not stop")
	}
}

// While PostgreSQL is away the clients get one error, and the data once it is back.
func TestSubscriptionFailure(t *testing.T) {
	s, url := serve(t, watched, func(s *Server) { s.Timeout = 5 * time.Second })
	c := dial(t, url, newProtocol)
	c.say(`{"type":"connection_init"}`)
	c.hear("connection_ack")
	c.say(ask1)
	c.hear(`next 1 {"data":{"getA":null}}`)
	must(t, s, `mutation { addA(input: [{n: "x", v: 1}]) { numUids } }`)
	c.hear(`next 1 {"data":{"getA":{"v":1}}}`)
	if _, err := s.Store.Pool.Exec(t.Context(), `ALTER TABLE "A" RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	var m message
	if err := wsjson.Read(t.Context(), c.conn, &m); err != nil || !strings.Contains(string(m.Payload), `"errors"`) || !strings.Contains(string(m.Payload), `"getA":null`) {
		t.Fatal(m, err)
	}
	if _, err := s.Store.Pool.Exec(t.Context(), `ALTER TABLE away RENAME TO "A"`); err != nil {
		t.Fatal(err)
	}
	c.hear(`next 1 {"data":{"getA":{"v":1}}}`)
}

// CORS does not protect a WebSocket: the server has to look at the origin.
func TestWebSocketOrigin(t *testing.T) {
	_, url := serve(t, watched+"\n# Dgraph.Allow-Origin \"https://a.example\"", nil)
	for origin, allowed := range map[string]bool{"https://a.example": true, "https://b.example": false, url: true, "": true} {
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		conn, resp, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{Subprotocols: []string{newProtocol}, HTTPHeader: h})
		if err == nil {
			_ = conn.CloseNow()
		}
		if (err == nil) != allowed || !allowed && resp.StatusCode != http.StatusForbidden {
			t.Errorf("%q: %v", origin, err)
		}
	}
}

// A client that does not read must not hold the others, and gets the last state only.
func TestSlowSubscriber(t *testing.T) {
	s, _ := serve(t, watched, nil)
	one, err := s.subscribe(t.Context(), request(`subscription { aggregateA { count } }`))
	if err != nil {
		t.Fatal(err)
	}
	two, err := s.subscribe(t.Context(), request(`subscription { aggregateA { count } }`))
	if err != nil {
		t.Fatal(err)
	}
	<-two.updates
	for i, n := range []string{"a", "b", "c"} {
		must(t, s, `mutation { addA(input: [{n: "`+n+`"}]) { numUids } }`)
		if got, want := string(<-two.updates), `{"data":{"aggregateA":{"count":`+string(rune('1'+i))+`}}}`; got != want {
			t.Fatalf("%s, want %s", got, want)
		}
	}
	if got := string(<-one.updates); got != `{"data":{"aggregateA":{"count":3}}}` {
		t.Error(got)
	}
	s.leave(one)
	s.leave(two)
	s.leave(two) // nothing more happens
	if open, feeds, _ := s.counts(); open != 0 || feeds != 0 {
		t.Error(open, feeds)
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if _, err := s.subscribe(ctx, request(`subscription { aggregateA { count } }`)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Error(err)
	}
	if open, _, _ := s.counts(); open != 0 {
		t.Error("a subscription that failed is still counted")
	}
}

func request(query string) *schema.Request {
	return &schema.Request{Query: query, Header: http.Header{}}
}

func sign(t *testing.T, claims jwt.MapClaims) string {
	t.Helper()
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("secretkey-long-enough"))
	if err != nil {
		t.Fatal(err)
	}
	return token
}
