package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

// The subscriptions work like the ones of Dgraph (graphql/subscription/poller.go): the server asks the query again at an
// interval, and sends the answer when its data changed. The clients that ask the same thing with the same rights share a feed.

type subscriptions struct {
	mu    sync.Mutex
	feeds map[feedKey]*feed
	open  int // subscriptions, also the ones that wait for their first answer
	conns int // WebSocket connections

	slots func() chan struct{} // the queries at once, so that the requests keep connections to PostgreSQL
}

type sum = [sha256.Size]byte

// feedKey is what makes two subscriptions the same.
type feedKey struct {
	request sum   // the query, its variables, and what the token says
	version int64 // of the schema
	expiry  int64
}

type feed struct {
	key         feedKey
	req         *schema.Request
	expiry      time.Time // of the token, zero for never
	subscribers map[*subscriber]struct{}
	stop        context.CancelFunc
}

type subscriber struct {
	feed    *feed
	updates chan []byte // the last answer: it replaces the one that a slow client did not take yet. Closed at the end
	last    sum
	joined  time.Time
}

func (f *feed) expired() bool { return !f.expiry.IsZero() && !time.Now().Before(f.expiry) }

func (s *Server) version() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Store.Version
}

// identify checks a subscription before anything runs, and gives the feed that it needs.
func (s *Server) identify(ctx context.Context, req *schema.Request) (f *feed, err error) {
	if TooDeep(req.Query) {
		return nil, errors.New("the query has more than 500 levels")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.Schema == nil {
		return nil, noSchema(req.Query)
	}
	op, err := s.Schema.Operation(req)
	if err != nil {
		return nil, err
	}
	if !op.IsSubscription() {
		return nil, errors.New("given GraphQL operation is not a subscription")
	}
	auth := s.Schema.Meta().AuthMeta()
	token, err := auth.Token(req.Header)
	if err != nil {
		return nil, err
	}
	claims, expiry, err := auth.Verify(ctx, token)
	if err != nil {
		return nil, err
	}
	text, err := json.Marshal([]any{req.Query, req.OperationName, req.Variables, claims}) // the keys are sorted
	if err != nil {
		return nil, err
	}
	f = &feed{req: req, expiry: expiry, subscribers: map[*subscriber]struct{}{}}
	f.key = feedKey{request: sha256.Sum256(text), version: s.Store.Version, expiry: expiry.Unix()}
	return f, nil
}

// subscribe gives the first answer in updates, then each new one. leave must be called at the end.
func (s *Server) subscribe(ctx context.Context, req *schema.Request) (*subscriber, error) {
	var failed *schema.Response
	var f *feed
	var err error
	func() {
		defer trap(&failed)
		f, err = s.identify(ctx, req)
	}()
	if failed != nil {
		err = failed.Errors
	}
	if err != nil {
		return nil, err
	}
	l := &s.subscriptions
	l.mu.Lock()
	full := s.MaxSubscriptions > 0 && l.open >= s.MaxSubscriptions
	if !full {
		l.open++
	}
	l.mu.Unlock()
	if full {
		return nil, fmt.Errorf("the server already has %d subscriptions: try again later", s.MaxSubscriptions)
	}
	first, data, errs := s.poll(ctx, req)
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(errs) > 0 {
		l.open--
		return nil, errs
	}
	if known := l.feeds[f.key]; known != nil {
		f = known
	} else {
		var life context.Context
		life, f.stop = context.WithCancel(s.life)
		l.feeds[f.key] = f
		s.side.Go(func() { s.follow(life, f) }) // it goes on when the first subscriber leaves
	}
	one := &subscriber{feed: f, updates: make(chan []byte, 1), last: data, joined: time.Now()}
	one.updates <- first
	f.subscribers[one] = struct{}{}
	return one, nil
}

func (s *Server) leave(one *subscriber) {
	l := &s.subscriptions
	l.mu.Lock()
	defer l.mu.Unlock()
	f := one.feed
	if _, ok := f.subscribers[one]; !ok {
		return // the feed ended before
	}
	delete(f.subscribers, one)
	l.open--
	if len(f.subscribers) == 0 {
		delete(l.feeds, f.key)
		f.stop()
	}
}

// follow asks the query of f again and again, until nobody listens, the token expires, or the schema changes. Then the
// clients have to subscribe again, like with Dgraph.
func (s *Server) follow(ctx context.Context, f *feed) {
	l := &s.subscriptions
	defer func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		f.stop()
		if l.feeds[f.key] == f {
			delete(l.feeds, f.key)
		}
		for one := range f.subscribers {
			close(one.updates)
			delete(f.subscribers, one)
			l.open--
		}
	}()
	over := func() bool { return ctx.Err() != nil || f.expired() || s.version() != f.key.version }
	slots := l.slots()
	for {
		wait := s.PollInterval
		if !f.expiry.IsZero() {
			wait = min(wait, time.Until(f.expiry))
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		select {
		case <-ctx.Done():
			return
		case slots <- struct{}{}:
		}
		if over() {
			<-slots
			return
		}
		start := time.Now()
		answer, data, _ := s.poll(ctx, f.req) // the errors are in the answer
		<-slots
		if over() {
			return
		}
		l.mu.Lock()
		for one := range f.subscribers {
			if one.last == data || start.Before(one.joined) { // its first answer may be newer than this one
				continue
			}
			one.last = data
			select {
			case <-one.updates:
			default:
			}
			one.updates <- answer // there is room: nobody else sends
		}
		l.mu.Unlock()
	}
}

// poll runs the query of a subscription once. data is the sum of its data, without the errors, whose text may vary.
func (s *Server) poll(ctx context.Context, req *schema.Request) (answer []byte, data sum, errs x.GqlErrorList) {
	ctx, done := s.Store.Track(ctx)
	defer done()
	if s.Timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, s.Timeout)
		defer stop()
	}
	rec := &record{query: req.Query}
	start := time.Now()
	var resp *schema.Response
	func() {
		defer trap(&resp)
		resp = s.Do(postgres.WithTrace(context.WithValue(ctx, recordKey{}, rec), &rec.trace), req)
	}()
	rec.kind = "subscription"
	if !errors.Is(ctx.Err(), context.Canceled) { // the client left
		s.metrics.finish(rec, time.Since(start), int64(resp.Data.Len()), len(resp.Errors) > 0, s.Slow)
	}
	data = sha256.Sum256(resp.Data.Bytes())
	var out bytes.Buffer
	_, _ = resp.WriteTo(&out) // in memory
	return out.Bytes(), data, resp.Errors
}
