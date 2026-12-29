// Package server answers GraphQL requests over HTTP.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/lexer"
	"github.com/dgraph-io/gqlparser/v2/parser"
	_ "github.com/dgraph-io/gqlparser/v2/validator/rules" // the standard validation of the queries

	"github.com/livetocode/kumigraph/identity"
	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

// Server is one schema on one database.
type Server struct {
	Schema schema.Schema // nil without a schema
	Store  *postgres.Store

	// MaxBody is the size of the largest request in bytes, once uncompressed, and Timeout how long one may last.
	MaxBody int64
	Timeout time.Duration
	// Slow is how long a request takes before it goes to the log, with its SQL. 0 for never.
	Slow time.Duration
	// Follow keeps the data of a field that moves between a type and its interface. Dgraph does not.
	Follow bool
	// PollInterval is how often the queries of the subscriptions are asked again, if something was written, and MaxSubscriptions how many there may be,
	// and how many connections for them, 0 for no limit.
	PollInterval     time.Duration
	MaxSubscriptions int

	// Auth wants to know who sends each request. nil for the rules of Dgraph only.
	Auth *identity.Checker

	persisted Persisted
	metrics   *metrics
	subscriptions

	mu       sync.RWMutex // held by the requests in progress; a change of schema takes it alone
	rules    map[string]*schema.AuthContainer
	input    string // the schema as it was given
	api      func() string
	updating turn // one change of schema at a time
	building building

	life context.Context // of what runs on the side
	end  context.CancelFunc
	side sync.WaitGroup
}

// turn is a mutex that a request does not wait for longer than it lasts.
type turn chan struct{}

func (t turn) take(ctx context.Context) error {
	select {
	case t <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (t turn) leave() { <-t }

// compiled is a schema that is ready to be served.
type compiled struct {
	schema schema.Schema
	layout *postgres.Layout
	rules  map[string]*schema.AuthContainer // of @auth
	input  string
	api    func() string
}

// remote refuses @custom and @lambda. The code of Dgraph asks the address of a remote schema when it checks it, and
// anybody can have a schema checked.
func remote(input string) error {
	l, last := lexer.New(&ast.Source{Input: input}), lexer.Invalid
	for {
		t, err := l.ReadToken()
		if err != nil || t.Kind == lexer.EOF {
			return nil //nolint:nilerr // the parser says it better
		}
		if last == lexer.At && t.Kind == lexer.Name && (t.Value == "custom" || t.Value == "lambda") {
			return fmt.Errorf("line %d: @%s is not supported", t.Pos.Line, t.Value)
		}
		last = t.Kind
	}
}

func compile(input string) (*compiled, error) {
	if deep(input, true) {
		return nil, errors.New("the schema has more than 500 levels")
	}
	if err := remote(input); err != nil {
		return nil, err
	}
	s, api, defs, err := schema.Load(input)
	if err != nil {
		return nil, err
	}
	m, err := model.Build(api, defs, schema.Predicates(api))
	if err != nil {
		return nil, err
	}
	l, err := postgres.NewLayout(m)
	if err != nil {
		return nil, err
	}
	return &compiled{s, l, schema.Rules(s), input, sync.OnceValue(func() string { return schema.Print(api, defs) })}, nil
}

// New loads a schema, without touching the database. With an empty text the server waits for a schema.
func New(input string) (*Server, error) {
	s := &Server{Store: &postgres.Store{Limits: postgres.DefaultLimits}, MaxBody: 64 << 20, Timeout: time.Minute, updating: make(turn, 1),
		PollInterval: time.Second, MaxSubscriptions: 1000}
	s.feeds, s.slots = map[feedKey]*feed{}, sync.OnceValue(func() chan struct{} { return make(chan struct{}, max(1, s.Store.Pool.Config().MaxConns/2)) })
	s.writes = s.Store.Writes
	s.life, s.end = context.WithCancel(context.Background())
	s.metrics = newMetrics(s)
	if input == "" {
		l, err := postgres.NewLayout(&model.Model{})
		s.use(&compiled{layout: l, api: func() string { return "" }})
		return s, err
	}
	c, err := compile(input)
	if err != nil {
		return nil, err
	}
	s.use(c)
	return s, nil
}

func (s *Server) use(c *compiled) {
	s.Schema, s.Store.Layout, s.rules, s.input, s.api = c.schema, c.layout, c.rules, c.input, c.api
}

// Do runs one request.
func (s *Server) Do(ctx context.Context, req *schema.Request) *schema.Response {
	resp, old := s.try(ctx, req)
	for n := 0; old && n < 5 && s.Refresh(ctx) == nil; n++ { // another server changed the schema, and nothing is written yet
		postgres.Again(ctx)
		resp, old = s.try(ctx, req)
	}
	return resp
}

// try says with old that the request has to be done again with the last schema.
func (s *Server) try(ctx context.Context, req *schema.Request) (_ *schema.Response, old bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.do(ctx, req)
}

func (s *Server) do(ctx context.Context, req *schema.Request) (resp *schema.Response, old bool) {
	if TooDeep(req.Query) {
		return schema.ErrorResponse(errors.New("the query has more than 500 levels")), false
	}
	if s.Schema == nil {
		return schema.ErrorResponse(noSchema(req.Query)), false
	}
	op, err := s.Schema.Operation(req)
	if err != nil {
		return schema.ErrorResponse(err), false
	}
	auth := s.Schema.Meta().AuthMeta()
	token, err := auth.Token(req.Header)
	if err != nil {
		return schema.ErrorResponse(err), false
	}
	written := false
	rec := recordOf(ctx)
	if rec.kind = "query"; op.IsMutation() {
		rec.kind = "mutation"
	}
	for _, m := range op.Mutations() {
		rec.fields = append(rec.fields, m.Name())
	}
	for _, q := range op.Queries() {
		rec.fields = append(rec.fields, q.Name())
	}
	resp = &schema.Response{Header: http.Header{}, ValidData: true} // it comes from PostgreSQL and encode
	if c := op.CacheControl(); c != "" {
		resp.Header.Set(schema.CacheControlHeader, c)
		resp.Header.Set("Vary", "Accept-Encoding")
	}
	add := func(f schema.Field, data []byte, errs x.GqlErrorList, err error) bool {
		old = old || !written && errors.Is(err, postgres.ErrOldSchema)
		var list x.GqlErrorList
		if errors.As(err, &list) {
			for _, e := range list {
				errs = append(errs, e.WithPath([]any{f.ResponseName()}))
			}
		} else if err != nil {
			var gql *x.GqlError
			if !errors.As(err, &gql) {
				gql = x.GqlErrorf("%s", err.Error()).WithLocations(f.Location())
			}
			errs = append(errs, gql.WithPath([]any{f.ResponseName()}))
		}
		if len(errs) > 0 {
			resp.WithError(errs)
		}
		key, _ := json.Marshal(f.ResponseName())
		if data != nil {
			resp.AddField(key, data)
			postgres.Release(data)
		} else if null := f.NullValue(); null != nil {
			resp.AddField(key, null)
		} else {
			resp.AddField(key, schema.JsonNull)
		}
		return err == nil
	}
	// a token that is not valid refuses everything, also what has no rule
	claims, refused := auth.Claims(ctx, token)
	access := plan.NewAccess(s.Store.Model, s.rules, claims)
	// in order, and nothing after a failure, like Dgraph
	for i, m := range op.Mutations() {
		if m.Name() == schema.Typename {
			add(m, []byte(`"Mutation"`), nil, nil)
			continue
		}
		start := time.Now()
		var data []byte
		var errs x.GqlErrorList
		err := schema.GQLWrapf(refused, "couldn't rewrite mutation %s", m.Name())
		if err == nil {
			data, errs, err = s.Store.Mutate(ctx, m, access)
		}
		s.metrics.operation(m.Name(), start, err != nil || len(errs) > 0)
		if !add(m, data, errs, err) {
			for _, left := range op.Mutations()[i+1:] {
				add(left, nil, x.GqlErrorList{x.GqlErrorf("Mutation %s was not executed because of a previous error.",
					left.ResponseName()).WithLocations(left.Location())}, nil)
			}
			break
		}
		written = true
	}
	queries := op.Queries()
	answers := s.answers(ctx, queries, access, refused)
	for i, q := range queries {
		if q.Skip() || !q.Include() {
			continue
		}
		if q.QueryType() == schema.SchemaQuery {
			data, err := schema.Introspect(q)
			if err != nil {
				add(q, nil, nil, err)
			} else {
				resp.AddData(data)
			}
			continue
		}
		a := answers[i]
		add(q, a.Data, a.Errors, a.Err)
	}
	return resp, old
}

// answers reads the queries of one request. Nothing is there for the ones that need no read. refused is why the token is.
func (s *Server) answers(ctx context.Context, queries []schema.Query, access *plan.Access, refused error) []*postgres.Answer {
	plans := make([]*plan.Node, len(queries))
	answers := make([]*postgres.Answer, len(queries))
	var counts []schema.Field // the aggregates, that are read together
	var countPlans []*plan.Node
	var places []int
	for i, q := range queries {
		if q.Skip() || !q.Include() || q.QueryType() == schema.SchemaQuery {
			continue
		}
		if refused != nil {
			answers[i] = &postgres.Answer{Err: schema.GQLWrapf(refused, "couldn't rewrite query %s", q.ResponseName())}
			continue
		}
		n, err := plan.Build(access, q)
		if err != nil {
			answers[i] = &postgres.Answer{Err: err}
			continue
		}
		plans[i] = n
		if n.Aggregate != nil {
			counts, countPlans, places = append(counts, q), append(countPlans, n), append(places, i)
		}
	}
	var reads []func()
	if len(counts) > 0 {
		reads = append(reads, func() {
			start := time.Now()
			for i, a := range s.Store.ReadAggregates(ctx, counts, countPlans) {
				answers[places[i]] = &a
				s.metrics.operation(counts[i].Name(), start, a.Err != nil || len(a.Errors) > 0)
				start = time.Now() // they ran together: the first one has the time of all
			}
		})
	}
	for i, q := range queries {
		if plans[i] == nil || plans[i].Aggregate != nil {
			continue
		}
		reads = append(reads, func() {
			a, start := &postgres.Answer{}, time.Now()
			a.Data, a.Errors, a.Err = s.Store.Read(ctx, q, plans[i])
			s.metrics.operation(q.Name(), start, a.Err != nil || len(a.Errors) > 0)
			answers[i] = a
		})
	}
	s.atOnce(reads)
	return answers
}

// atOnce runs the reads of one request, several at a time while PostgreSQL has free connections: a page often asks for a
// list and its count, or for several lists.
func (s *Server) atOnce(reads []func()) {
	var next atomic.Int64
	var failed atomic.Value
	run := func() {
		defer func() {
			if p := recover(); p != nil {
				failed.CompareAndSwap(nil, fmt.Sprintf("%v\n%s", p, debug.Stack()))
			}
		}()
		for i := next.Add(1); int(i) <= len(reads); i = next.Add(1) {
			reads[i-1]()
		}
	}
	var others sync.WaitGroup
	if len(reads) > 1 {
		for range s.Store.Idle(min(len(reads)-1, 3)) {
			others.Go(run)
		}
	}
	run()
	others.Wait()
	if p := failed.Load(); p != nil {
		panic(p) // for trap, in the goroutine of the request
	}
}

// noSchema is what Dgraph answers before its first schema.
func noSchema(query string) error {
	name := "the request"
	if doc, err := parser.ParseQuery(&ast.Source{Input: query}); err == nil && len(doc.Operations) > 0 {
		for _, sel := range doc.Operations[0].SelectionSet {
			if f, ok := sel.(*ast.Field); ok {
				name = f.Name
				break
			}
		}
	}
	//nolint:staticcheck // the words of Dgraph
	return fmt.Errorf("Not resolving %s. There's no GraphQL schema in Dgraph. Use the /admin API to add a GraphQL schema", name)
}

const maxDepth = 500

// TooDeep protects the parser, that calls itself for each level: millions of them would end the program.
func TooDeep(query string) bool { return deep(query, false) }

// deep reads the brackets like the parser does: the ones of the texts and of the comments are not levels, and could hide
// the others. The texts of a schema may hold queries, that are parsed too.
func deep(text string, schema bool) bool {
	open := 0
	for i := range len(text) {
		if c := text[i]; c == '{' || c == '[' || c == '(' {
			open++
		}
	}
	if open <= maxDepth {
		return false // nearly always
	}
	l, depth := lexer.New(&ast.Source{Input: text}), 0
	for {
		t, err := l.ReadToken()
		if err != nil {
			return false // the parser stops there too
		}
		switch t.Kind {
		case lexer.EOF:
			return false
		case lexer.BraceL, lexer.BracketL, lexer.ParenL:
			if depth++; depth > maxDepth {
				return true
			}
		case lexer.BraceR, lexer.BracketR, lexer.ParenR:
			depth = max(0, depth-1)
		case lexer.String, lexer.BlockString:
			if schema && deep(t.Value, true) {
				return true
			}
		}
	}
}
