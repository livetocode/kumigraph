package server

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"

	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

// ServeHTTP accepts what the /graphql of Dgraph does (graphql/admin/http.go): GET, and POST of JSON or of a
// query alone, with or without gzip; and a WebSocket for the subscriptions.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if IsWebSocket(r) {
		s.socket(w, r)
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", x.AccessControlAllowedHeaders)
	h.Set("Access-Control-Allow-Credentials", "true")
	s.mu.RLock()
	current := s.Schema
	s.mu.RUnlock()
	if current != nil {
		h.Set("Access-Control-Allow-Headers", current.Meta().AllowedCorsHeaders())
		if allowed := current.Meta().AllowedCorsOrigins(); len(allowed) > 0 {
			h.Del("Access-Control-Allow-Origin")
			h.Add("Vary", "Origin") // a cache must not give the answer of one site to another
			if origin := r.Header.Get("Origin"); allowed[origin] {
				h.Set("Access-Control-Allow-Origin", origin)
			}
		}
	}
	s.allowCredentials(h)
	h.Set("Content-Type", "application/json")
	if r.Method == http.MethodOptions {
		return
	}
	if s.closed() {
		who, err := s.Auth.Identify(r.Context(), r.Header)
		if err != nil {
			unidentified(w, r, err)
			return
		}
		r = r.WithContext(logs.WithUser(r.Context(), who.ID))
	}
	ctx, done := s.Store.Track(r.Context())
	defer done()
	if s.Timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, s.Timeout)
		defer stop()
	}
	rec := &record{kind: "invalid"}
	explain := explains(ctx)
	rec.trace.KeepArgs = explain != ""
	s.metrics.inFlight.Inc()
	start := time.Now()
	resp := s.respond(r.WithContext(postgres.WithTrace(context.WithValue(ctx, recordKey{}, rec), &rec.trace)), s.Do)
	took := time.Since(start)
	s.metrics.inFlight.Dec()
	if explain != "" {
		resp.Extensions = &schema.Extensions{Explain: s.explain(ctx, rec, took, explain == "analyze")}
	}
	s.metrics.finish(ctx, rec, took, resp, s.Slow)
	if c := resp.Header.Get(schema.CacheControlHeader); c != "" && s.closed() {
		// a cache for everybody would answer those who have no identity
		resp.Header.Set(schema.CacheControlHeader, strings.Replace(c, "public", "private", 1))
	}
	send(w, r, resp)
}

// zippers are used again: each one takes about 1 MB.
var zippers = sync.Pool{New: func() any {
	z, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed) // the level is valid
	return z
}}

func send(w http.ResponseWriter, r *http.Request, resp *schema.Response) {
	h := w.Header()
	for k, v := range resp.Header {
		if k == "Vary" {
			v = append(h[k], v...)
		}
		h[k] = v
	}
	var out io.Writer = w
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		z := zippers.Get().(*gzip.Writer)
		z.Reset(w)
		defer func() {
			_ = z.Close()       // it fails when the client is gone
			z.Reset(io.Discard) // or it would keep w
			zippers.Put(z)
		}()
		out = z
	}
	_, _ = resp.WriteTo(out)
}

// trap is for defer: a panic becomes an answer.
func trap(ctx context.Context, resp **schema.Response) {
	if p := recover(); p != nil {
		slog.ErrorContext(ctx, "panic", "error", fmt.Sprint(p), "stack", string(debug.Stack()))
		*resp = schema.ErrorResponse(errors.New("Internal Server Error - a panic was trapped.  " +
			"This indicates a bug in the GraphQL server.  A stack trace was logged."))
	}
}

func (s *Server) respond(r *http.Request, do func(context.Context, *schema.Request) *schema.Response) (resp *schema.Response) {
	defer trap(r.Context(), &resp)
	req, err := ReadRequest(r, s.MaxBody)
	if err == nil {
		err = s.persisted.Find(req)
	}
	if err != nil {
		return schema.ErrorResponse(err)
	}
	recordOf(r.Context()).query = req.Query
	return do(r.Context(), req)
}

// limited is a reader that fails after max bytes. It counts what comes out of gzip, where a small body may hold a huge one.
type limited struct {
	io.Reader
	left, max int64
}

func (l *limited) Read(p []byte) (int, error) {
	n, err := l.Reader.Read(p)
	if l.left -= int64(n); l.left < 0 {
		return 0, fmt.Errorf("the request is larger than %d MB: send it in several parts", l.max>>20)
	}
	return n, err
}

// ReadRequest reads the GraphQL request of an HTTP request, of max bytes at most.
func ReadRequest(r *http.Request, max int64) (*schema.Request, error) {
	req := &schema.Request{Header: r.Header}
	decode := func(in io.Reader, v any) error {
		d := json.NewDecoder(in)
		d.UseNumber()
		return errors.Wrap(d.Decode(v), "Not a valid GraphQL request body")
	}
	body := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		z, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, errors.Wrap(err, "Unable to parse gzip")
		}
		defer z.Close()
		body = z
	}
	if max > 0 {
		body = &limited{body, max, max}
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		req.Query, req.OperationName = q.Get("query"), q.Get("operationName")
		for name, v := range map[string]any{"extensions": &req.Extensions, "variables": &req.Variables} {
			if text := q.Get(name); text != "" {
				if err := decode(strings.NewReader(text), v); err != nil {
					return nil, err
				}
			}
		}
		return req, nil
	case http.MethodPost:
		kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil {
			return nil, errors.Wrap(err, "unable to parse media type")
		}
		switch kind {
		case "application/json":
			return req, decode(body, req)
		case "application/graphql":
			b, err := io.ReadAll(body)
			req.Query = string(b)
			return req, errors.Wrap(err, "Could not read GraphQL request body")
		}
		return nil, errors.New("Unrecognised Content-Type.  Please use application/json or application/graphql for GraphQL requests")
	}
	return nil, errors.New("Unrecognised request method.  Please use GET or POST for GraphQL requests")
}

// Persisted keeps the queries that the clients name by their hash (the persisted queries of Apollo). Dgraph
// stores them in the database; here they are in memory: a client sends a query again when it is not found.
type Persisted struct {
	sync.Mutex
	queries map[string]string
	bytes   int
}

const (
	maxPersisted    = 32 << 20 // bytes
	maxPersistedOne = 1 << 20  // a larger query is not kept, and its client sends it each time
)

// Find gives its query to a request that only has the hash of one that came before.
func (p *Persisted) Find(req *schema.Request) error {
	hash := req.Extensions.PersistedQuery.Sha256Hash
	if hash == "" {
		return nil
	}
	p.Lock()
	defer p.Unlock()
	if req.Query == "" {
		q, ok := p.queries[hash]
		if !ok {
			return errors.New("PersistedQueryNotFound")
		}
		req.Query = q
		return nil
	}
	sum := sha256.Sum256([]byte(req.Query))
	if hex.EncodeToString(sum[:]) != hash {
		return fmt.Errorf("provided sha does not match query")
	}
	if _, ok := p.queries[hash]; ok || len(req.Query) > maxPersistedOne {
		return nil
	}
	if p.queries == nil || p.bytes > maxPersisted {
		p.queries, p.bytes = map[string]string{}, 0
	}
	p.queries[hash] = req.Query
	p.bytes += len(req.Query)
	return nil
}
