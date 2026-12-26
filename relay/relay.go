// Package relay stands between an application and two databases that speak the GraphQL of Dgraph. The active one
// answers. The other one gets the same writes, in the same order, from a queue on the disk, so that it can become the
// active one at any time. The relay compares what they say.
package relay

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/parser"

	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/schema"
	"github.com/livetocode/kumigraph/server"
)

// Config is what a relay needs.
type Config struct {
	// Bases are the addresses of both databases, by name.
	Bases map[string]*url.URL
	// Active is the one that answers the first time. The file remembers the next changes.
	Active string
	File   string // of the queue
	Guard  server.Guard
	// AdminToken is sent to the databases by the relay itself, when it reads the schema.
	AdminToken string
	MaxBody    int64
	Timeout    time.Duration // of a request to a database
	// Compare tells to send the queries to the other database too, and to read again there the nodes that are written.
	Compare bool
	Workers int // writes at once on the other database
}

// Relay is an http.Handler.
type Relay struct {
	Config
	queue     *queue
	client    *http.Client
	proxies   map[string]*httputil.ReverseProxy
	persisted server.Persisted
	metrics   *metrics

	incoming *locks // the writes on the active database
	outgoing *locks // the ones on the other database

	mu        sync.Mutex
	active    string
	paused    bool
	pauses    int            // a copy that began before the last one gives up instead of trying again
	compiled  *server.Server // the schema of the active database, nil until it is known
	input     string
	pending   map[string]int // writes that the other database does not have yet, by key
	waiting   int            // all of them
	sinceAll  int            // the ones that may touch any node
	reachable bool           // the other database answered the last time

	suspects map[Node]*suspect
	judging  sync.Mutex

	writes  atomic.Int64 // that started or ended, to see whether something changed during a comparison
	work    chan struct{}
	compare chan struct{}   // the room for the comparisons in progress
	life    context.Context // until Close
	sockets context.Context // the WebSockets with the active database, until another one is active
	hangUp  context.CancelFunc
	stop    context.CancelFunc
	asked   chan struct{} // closed once the active database was asked for its schema
	running sync.WaitGroup
}

// Open starts a relay.
func Open(c Config) (*Relay, error) {
	if len(c.Bases) != 2 || c.Bases[c.Active] == nil {
		return nil, fmt.Errorf("the relay needs two databases, and one of them active, not %q", c.Active)
	}
	q, err := openQueue(c.File)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", c.File, err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 100
	transport.DisableCompression = true // the encoding is between the application and the database
	r := &Relay{Config: c, queue: q, client: &http.Client{Transport: transport, Timeout: c.Timeout}, proxies: map[string]*httputil.ReverseProxy{},
		incoming: newLocks(), outgoing: newLocks(), active: c.Active, paused: q.state("paused") == "yes", pending: map[string]int{}, suspects: map[Node]*suspect{},
		reachable: true, work: make(chan struct{}, 1), compare: make(chan struct{}, 4), asked: make(chan struct{})}
	if last := q.state("active"); c.Bases[last] != nil {
		r.active = last
	}
	for name, u := range c.Bases {
		r.proxies[name] = proxy(name, u, transport)
	}
	if err := q.each(func(e *Entry) { r.count(e, 1) }); err != nil {
		return nil, errors.Join(err, q.db.Close())
	}
	if r.suspects, err = q.suspects(); err != nil {
		return nil, errors.Join(err, q.db.Close())
	}
	r.metrics = newMetrics(r)
	ctx, stop := context.WithCancel(context.Background())
	r.life, r.stop = ctx, stop
	r.sockets, r.hangUp = context.WithCancel(ctx)
	r.running.Go(func() { r.copyWrites(ctx) })
	r.running.Go(func() { r.watchSchema(ctx) })
	r.running.Go(func() { r.watchSuspects(ctx) })
	return r, nil
}

// Close stops the relay. What the other database does not have yet stays in the file.
func (r *Relay) Close() error {
	r.stop()
	r.running.Wait()
	return r.queue.db.Close()
}

func proxy(name string, target *url.URL, transport http.RoundTripper) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(target)
			for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := p.In.Header[h]; ok {
					p.Out.Header[h] = v
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del(logs.Header) // the relay already gave it
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, r.Context().Err()) {
				slog.ErrorContext(r.Context(), "no answer", "database", name, "method", r.Method, "path", r.URL.Path, "error", err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
}

func (r *Relay) roles() (active, other string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for name := range r.Bases {
		if name != r.active {
			other = name
		}
	}
	return r.active, other
}

// count follows the writes that the other database does not have yet.
func (r *Relay) count(e *Entry, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.waiting += n
	if e.All {
		r.sinceAll += n
	}
	for _, k := range e.Keys {
		if r.pending[k] += n; r.pending[k] == 0 {
			delete(r.pending, k)
		}
	}
}

func (r *Relay) wake() {
	select {
	case r.work <- struct{}{}:
	default:
	}
}

// ServeHTTP answers like the active database.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	if strings.HasPrefix(path, "/relay/") || path == "/metrics" || path == "/dashboard" {
		r.control(w, req)
		return
	}
	write := req.Method == http.MethodPost || req.Method == http.MethodPut
	switch {
	case path == "/graphql" && server.IsWebSocket(req):
		r.socket(w, req)
	case path == "/mutate" || strings.HasPrefix(path, "/mutate/") || path == "/commit":
		refuse(w, http.StatusNotImplemented, "the relay cannot copy the writes of DQL: use /graphql")
	case write && (path == "/graphql" || path == "/admin/schema" || path == "/alter" || path == "/admin"), path == "/graphql" && req.Method == http.MethodGet:
		r.graphql(w, req)
	default:
		active, _ := r.roles()
		r.proxies[active].ServeHTTP(w, req)
	}
}

// socket joins the application and the active database for its subscriptions. They only read, so the other database does
// not get them, and nothing is compared. After a switch the connection is cut: the application opens another one.
func (r *Relay) socket(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	active, sockets := r.active, r.sockets
	r.mu.Unlock()
	ctx, stop := context.WithCancel(req.Context())
	defer stop()
	defer context.AfterFunc(sockets, stop)() //nolint:contextcheck // a switch ends the request too
	r.proxies[active].ServeHTTP(w, req.WithContext(ctx))
}

func refuse(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": message}}}) // the client is gone
}

func (r *Relay) graphql(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	in := io.Reader(req.Body)
	if r.MaxBody > 0 {
		in = http.MaxBytesReader(w, req.Body, r.MaxBody)
	}
	body, err := io.ReadAll(in)
	if err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	e := &Entry{Time: start, Path: req.URL.Path, Header: keep(req.Header), Body: body}
	q := &schema.Request{}
	if req.URL.Path == "/graphql" || req.URL.Path == "/admin" {
		copied := req.Clone(req.Context())
		copied.Body = io.NopCloser(bytes.NewReader(body))
		if q, err = server.ReadRequest(copied, r.MaxBody); err != nil { // the database says what is wrong
			r.pass(w, req, body)
			return
		}
		if hash := q.Extensions.PersistedQuery.Sha256Hash; hash != "" {
			if err := r.persisted.Find(q); err != nil {
				refuse(w, http.StatusOK, err.Error())
				return
			}
			// the other database may not know the hash
			if e.Body, err = json.Marshal(map[string]any{"query": q.Query, "operationName": q.OperationName, "variables": q.Variables}); err != nil {
				refuse(w, http.StatusBadRequest, err.Error())
				return
			}
			e.Header.Set("Content-Type", "application/json")
			e.Header.Del("Content-Encoding")
		}
	}
	if server.TooDeep(q.Query) {
		refuse(w, http.StatusOK, "the query has more than 500 levels")
		return
	}
	switch isWrite, known := r.describe(e, q); {
	case isWrite:
		if req.Method == http.MethodGet {
			refuse(w, http.StatusBadRequest, "the relay only copies the mutations that are sent with POST")
			return
		}
		r.write(w, req, e)
	case known && e.Path == "/graphql":
		r.read(w, req, e, q) //nolint:contextcheck // the comparison goes on when the client has its answer
	default:
		r.pass(w, req, body)
	}
}

// keep drops the headers of the connection, and the cookies.
func keep(h http.Header) http.Header {
	h = h.Clone()
	for _, name := range []string{"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding",
		"Upgrade", "Content-Length", "Accept-Encoding", "Cookie"} {
		h.Del(name)
	}
	return h
}

func (r *Relay) pass(w http.ResponseWriter, req *http.Request, body []byte) {
	active, _ := r.roles()
	req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	r.proxies[active].ServeHTTP(w, req)
}

// describe tells whether a request writes, and what.
func (r *Relay) describe(e *Entry, q *schema.Request) (write, known bool) {
	switch e.Path {
	case "/admin/schema", "/alter":
		e.All = true
		return true, true
	case "/admin":
		e.All = true
		// the other mutations, like export, are for the active database alone
		return mutates(q) && strings.Contains(q.Query, "updateGQLSchema"), false
	}
	if !mutates(q) {
		return false, true
	}
	r.mu.Lock()
	s := r.compiled
	r.mu.Unlock()
	if s == nil {
		e.All = true
		return true, true
	}
	op, err := s.Schema.Operation(q)
	if err != nil { // the database refuses it, or has another schema than the relay thinks
		e.All = true
		return true, true
	}
	e.Keys, e.Nodes, e.All, e.Blind = touched(s, op)
	return true, true
}

// write sends e to the active database, then has it copied.
func (r *Relay) write(w http.ResponseWriter, req *http.Request, e *Entry) {
	wait, release := r.incoming.take(e.Keys, e.All)
	defer func() { release() }()
	wait()
	if err := r.queue.intend(e); err != nil {
		// without it, the other database could miss the write and nobody would know
		slog.ErrorContext(req.Context(), "the queue cannot be written", "error", err)
		refuse(w, http.StatusServiceUnavailable, "the relay cannot write its queue: nothing was done")
		return
	}
	r.count(e, 1)
	r.writes.Add(1)
	defer r.writes.Add(1)
	active, _ := r.roles()
	start := time.Now()
	// not the context of the client: when it leaves, the answer still says whether the write is done
	resp, err := r.send(context.WithoutCancel(req.Context()), active, e, 0)
	r.metrics.answered(active, "mutation", time.Since(start), err == nil && resp.code < 300)
	done := false
	switch {
	case notSent(err):
	case err != nil || resp.code >= 500:
		done, e.Unknown = true, true
	case e.Path == "/graphql" || e.Path == "/admin":
		a, bad := parse(resp.body)
		done = bad != nil && resp.code < 300 || bad == nil && a.written()
		e.Unknown = bad != nil
		if bad == nil && unsure(a.message()) {
			done, e.Unknown = true, true
		}
	default:
		a, bad := parse(resp.body)
		done = bad == nil && !a.failed()
	}
	if done {
		if bad := r.queue.commit(e); bad != nil {
			// the next writes on the same nodes wait, or they would be before this one in the queue
			now := release
			release = func() {}
			r.running.Go(func() {
				defer now()
				r.commitLater(r.life, e, bad)
			})
		}
		r.wake()
	} else {
		if bad := r.queue.forget(e); bad != nil {
			slog.ErrorContext(req.Context(), "the queue cannot be written", "error", bad)
		}
		r.count(e, -1)
	}
	if err != nil {
		slog.ErrorContext(req.Context(), "no answer", "database", active, "path", e.Path, "error", err)
		refuse(w, http.StatusBadGateway, active+" does not answer")
		return
	}
	for k, v := range resp.header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.code)
	_, _ = w.Write(resp.body) // the client may be gone
	if done && e.Path != "/graphql" {
		r.readSchema(req.Context())
	}
}

// notSent recognizes a database that got nothing.
func notSent(err error) bool {
	var dial *net.OpError
	return errors.As(err, &dial) && dial.Op == "dial"
}

// commitLater tries again until the disk takes e. If the relay stops, the intention in the file has it done at the next start.
func (r *Relay) commitLater(ctx context.Context, e *Entry, err error) {
	for ; err != nil; err = r.queue.commit(e) {
		slog.Error("the queue cannot be written, a write waits for it", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	r.wake()
}

// reply is what a database answers, uncompressed.
type reply struct {
	code   int
	header http.Header
	body   []byte
}

// maxCompared is the size of the largest answer that is compared, in bytes: several of them are in memory at once.
const maxCompared = 32 << 20

// send gives an error for an answer of more than most bytes, unless most is 0.
func (r *Relay) send(ctx context.Context, base string, e *Entry, most int64) (*reply, error) {
	u := *r.Bases[base]
	//nolint:gosec // the path is one of the four that ServeHTTP lets in, and the address comes from the command line
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.JoinPath(e.Path).String(), bytes.NewReader(e.Body))
	if err != nil {
		return nil, err
	}
	req.Header = e.Header.Clone()
	resp, err := r.client.Do(req) //nolint:gosec // same
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	in := io.Reader(resp.Body)
	if most > 0 {
		in = io.LimitReader(in, most+1)
	}
	body, err := io.ReadAll(in)
	if err == nil && most > 0 && int64(len(body)) > most {
		return nil, fmt.Errorf("%s answers more than %d MB", base, most>>20)
	}
	resp.Header.Del("Content-Length")
	resp.Header.Del(logs.Header) // the relay already gave it
	return &reply{resp.StatusCode, resp.Header, body}, err
}

const maxShown = 20000 // bytes of a request, in a problem

func (r *Relay) report(ctx context.Context, kind, detail string, e *Entry) {
	p := Problem{Time: time.Now(), Kind: kind, Detail: detail}
	if e != nil {
		body := e.Body
		if e.Header.Get("Content-Encoding") == "gzip" {
			if z, err := gzip.NewReader(bytes.NewReader(body)); err == nil {
				body, _ = io.ReadAll(io.LimitReader(z, 1<<20)) // a part is enough
			}
		}
		p.Query = string(body[:min(len(body), maxShown)])
	}
	if e != nil {
		p.RequestID = e.Header.Get(logs.Header)
		ctx = logs.With(ctx, p.RequestID)
	}
	// the detail may hold the values of the users
	slog.WarnContext(ctx, "a problem: see /relay/problems", "kind", kind)
	slog.DebugContext(ctx, "the problem", "kind", kind, "detail", detail)
	if err := r.queue.report(p); err != nil {
		slog.ErrorContext(ctx, "the problems cannot be written", "error", err)
	}
}

// copyWrites sends the queue to the other database.
func (r *Relay) copyWrites(ctx context.Context) {
	var mu sync.Mutex
	busy := map[uint64]bool{}
	room := make(chan struct{}, max(1, r.Workers))
	var running sync.WaitGroup
	defer running.Wait()
	seen, started := 0, false
	select { // the schema tells how to compare the nodes; without the active database, the copy goes on anyway
	case <-r.asked:
	case <-ctx.Done():
	}
	for ctx.Err() == nil {
		r.mu.Lock()
		paused, pauses := r.paused, r.pauses
		r.mu.Unlock()
		if pauses != seen { // those that gave up must come back in order, before the next ones
			running.Wait()
			seen = pauses
		}
		var entries []*Entry
		if !paused {
			var err error
			mu.Lock()
			if left := 64 - len(busy); left > 0 {
				entries, err = r.queue.next(left, func(seq uint64) bool { return busy[seq] })
			}
			for _, e := range entries {
				busy[e.Seq] = true
				e.resent = !started // it may have been in progress when the relay stopped
			}
			mu.Unlock()
			if err != nil {
				slog.Error("the queue cannot be read", "error", err)
			}
		}
		started = started || !paused
		for _, e := range entries {
			wait, release := r.outgoing.take(e.Keys, e.All) // in the order of the queue
			running.Go(func() {
				defer func() {
					release()
					mu.Lock()
					delete(busy, e.Seq)
					mu.Unlock()
					r.wake()
				}()
				wait()
				select {
				case room <- struct{}{}:
				case <-ctx.Done():
					return
				}
				defer func() { <-room }()
				r.copyOne(ctx, e, pauses)
			})
		}
		if len(entries) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
		case <-r.work:
		case <-time.After(time.Second):
		}
	}
}

// transient recognizes the refusals that go away: a conflict, a database that starts, or that did not learn the schema yet.
func transient(message string) bool {
	message = strings.ToLower(message)
	for _, part := range []string{"please retry", "has been aborted", "not ready", "no graphql schema", "server is", "try again", "deadlock", "unhealthy", "deadline exceeded"} {
		if strings.Contains(message, part) {
			return true
		}
	}
	return false
}

// unsure recognizes a write of Kumigraph that may be done, because it lost PostgreSQL during the commit.
func unsure(message string) bool { return strings.Contains(message, "may be done or not") }

// copyOne sends one write to the other database until it answers, or until the copy is paused.
func (r *Relay) copyOne(ctx context.Context, e *Entry, pauses int) {
	_, other := r.roles()
	for wait := 50 * time.Millisecond; ; wait = min(2*wait, 5*time.Second) {
		r.mu.Lock()
		late := r.pauses != pauses
		r.mu.Unlock()
		if late {
			return // it stays in the queue
		}
		start := time.Now()
		// no limit: the write is done whatever the size of its answer, and an error would send it again for ever
		resp, err := r.send(ctx, other, e, 0)
		if ctx.Err() != nil {
			return
		}
		var a *answer
		if err == nil && resp.code < 500 {
			a, err = parse(resp.body)
		} else if err == nil {
			err = fmt.Errorf("status %d", resp.code)
		}
		if err == nil && a.failed() && (transient(a.message()) || unsure(a.message())) {
			err = errors.New(a.message())
			e.resent = e.resent || unsure(a.message())
		} else if err != nil {
			e.resent = e.resent || !notSent(err)
		}
		r.setReachable(err == nil, other, err)
		if err != nil {
			r.metrics.applied.WithLabelValues("retried").Inc()
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
				continue
			}
		}
		r.metrics.answered(other, "mutation", time.Since(start), !a.failed())
		r.finish(ctx, e, a)
		return
	}
}

func (r *Relay) setReachable(ok bool, name string, err error) {
	r.mu.Lock()
	changed := r.reachable != ok
	r.reachable = ok
	r.mu.Unlock()
	if changed && !ok {
		slog.Warn("a database does not take the writes, they stay in the queue", "database", name, "error", err)
	} else if changed {
		slog.Info("a database takes the writes again", "database", name)
	}
}

// finish takes e out of the queue once the other database answered, and checks the nodes.
func (r *Relay) finish(ctx context.Context, e *Entry, a *answer) {
	result, detail := "ok", ""
	if r.Compare || a.failed() || e.Unknown {
		result = r.verify(ctx, e)
	}
	if ctx.Err() != nil {
		return // it is done again, and says then that the nodes exist
	}
	later := result == "suspect" && (e.Unknown || e.resent)
	if a.failed() && result != "same" && !later { // a write that is done twice may be refused the second time
		result, detail = "refused", a.message()
		if e.Unknown {
			result = "unknown" // the active database may have refused it too
		}
	}
	if detail == "" && !a.failed() { // and what cannot be compared is said
		active, other := r.roles()
		switch {
		case e.Unknown && (e.Blind || len(e.Nodes) == 0):
			result, detail = "unknown", fmt.Sprintf("%s has it, and nobody knows whether %s does: it names no node to compare", other, active)
		case e.resent && e.Blind:
			result, detail = "twice", other+" may have it twice: it was interrupted, and adds nodes without an @id"
		}
	}
	if detail != "" { // before the write leaves the queue: a stop in between must not hide it
		r.report(ctx, result, detail, e)
	}
	if err := r.queue.done(e); err != nil {
		slog.Error("the queue cannot be written", "error", err)
	}
	r.count(e, -1)
	r.metrics.applied.WithLabelValues(result).Inc()
}

// quiet tells whether the other database has all the writes on the keys, but the one of the caller.
func (r *Relay) quiet(e *Entry) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	mine := 0
	if e.All {
		mine = 1
	}
	if r.sinceAll > mine {
		return false
	}
	for _, k := range e.Keys {
		if r.pending[k] > 1 {
			return false
		}
	}
	return true
}

// verify reads the nodes of a write in both databases. It returns "same", "suspect", or "unchecked"
// when there is no node to read, or when it changes again meanwhile.
func (r *Relay) verify(ctx context.Context, e *Entry) (result string) {
	r.mu.Lock()
	s := r.compiled
	r.mu.Unlock()
	if len(e.Nodes) == 0 || e.Path != "/graphql" {
		return "unchecked"
	}
	for _, n := range e.Nodes {
		if !r.quiet(e) { // the next write on it has it checked, but may not say what became of this one
			if (e.Unknown || e.resent) && r.suspect(n, e) {
				result = "suspect"
				continue
			}
			return "unchecked"
		}
		kind := "" // nobody can tell, for now: a database is down, or its schema is not known yet
		if s != nil {
			q, ok := stateQuery(s.Store.Model, n)
			if !ok {
				return "unchecked"
			}
			kind, _ = r.differs(ctx, q, n, e)
		}
		if !r.quiet(e) { // the next write on it has it checked, but may not say what became of this one
			if (e.Unknown || e.resent) && r.suspect(n, e) {
				result = "suspect"
				continue
			}
			return "unchecked"
		}
		if kind != "same" {
			if !r.suspect(n, e) {
				r.report(ctx, "different", fmt.Sprintf("%s %s differs, and so do %d other nodes that wait to be read again: this one is not", n.Type, n.Value, maxSuspects), e)
				return "different"
			}
			result = "suspect"
		}
	}
	if result == "" {
		result = "same"
	}
	return result
}

// suspect is a node that was not the same in both databases. Another write may be the reason: the deletion of a node
// changes the ones that are linked to it, without naming them. So it is read again before anything is said.
type suspect struct {
	entry *Entry // the write that showed it
	where string // the last difference
	tries int
}

// maxSuspects are kept in memory. With more, the databases are not the same any more.
const maxSuspects = 5000

// suspect keeps n to read it again, unless there are too many already.
func (r *Relay) suspect(n Node, e *Entry) bool {
	r.mu.Lock()
	known, room := r.suspects[n] != nil, len(r.suspects) < maxSuspects
	// only what a problem shows, and not a body of many MB
	short := &Entry{Time: e.Time, Path: e.Path, Header: e.Header, Body: bytes.Clone(e.Body[:min(len(e.Body), maxShown)])}
	if !known && room {
		r.suspects[n] = &suspect{entry: short}
	}
	r.mu.Unlock()
	if !known && room {
		if err := r.queue.suspect(n, short); err != nil {
			slog.Error("a node to read again is forgotten if the relay stops before", "type", n.Type, "error", err)
		}
	}
	return known || room
}

const maxTries = 20 // the same difference that many times is one, even when the writes never stop

// settled tells whether both databases have the same writes, and gives a number that changes with the next one.
func (r *Relay) settled() (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.writes.Load(), r.waiting == 0 && !r.paused && r.reachable
}

// judge reads the suspects again. It returns how many are left.
func (r *Relay) judge(ctx context.Context) int {
	r.mu.Lock()
	compiled, suspects := r.compiled, maps.Clone(r.suspects)
	r.mu.Unlock()
	if compiled == nil {
		return len(suspects)
	}
	left := 0
	for n, s := range suspects {
		before, calm := r.settled()
		result, where := "", ""
		q, ok := stateQuery(compiled.Store.Model, n)
		if ok {
			result, where = r.differs(ctx, q, n, s.entry)
		}
		after, still := r.settled()
		calm = calm && still && before == after
		if s.tries++; where != s.where {
			s.where, s.tries = where, 0
		}
		switch {
		case !ok || result == "same":
		case result == "different" && (calm || s.tries >= maxTries):
			r.metrics.applied.WithLabelValues("different").Inc()
			r.report(ctx, "different", where, s.entry)
		default:
			left++
			continue
		}
		r.mu.Lock()
		delete(r.suspects, n)
		r.mu.Unlock()
		if err := r.queue.clear(n); err != nil {
			slog.Error("a node will be read again when the relay starts", "type", n.Type, "error", err)
		}
	}
	return left
}

func (r *Relay) differs(ctx context.Context, q string, n Node, e *Entry) (result, where string) {
	body, err := json.Marshal(map[string]any{"query": q, "variables": map[string]any{"id": n.Value}})
	if err != nil {
		return "", ""
	}
	active, other := r.roles()
	a, b, err := r.ask(ctx, active, other, &Entry{Path: "/graphql", Header: jsonHeader(e.Header), Body: body})
	if err != nil {
		return "", ""
	}
	if transient(a.message()) || transient(b.message()) { // it starts, and does not know yet
		return "", ""
	}
	kind, where := compare(a, b)
	if kind != "different" {
		return "same", ""
	}
	return kind, fmt.Sprintf("%s %s, in %s and in %s: %s", n.Type, n.Value, active, other, where)
}

func (r *Relay) watchSuspects(ctx context.Context) {
	for {
		wait := time.Second
		if _, calm := r.settled(); calm {
			wait = 200 * time.Millisecond
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
			r.judging.Lock()
			r.judge(ctx)
			r.judging.Unlock()
		}
	}
}

func jsonHeader(h http.Header) http.Header {
	h = h.Clone()
	h.Set("Content-Type", "application/json")
	h.Del("Content-Encoding")
	return h
}

// ask sends the same query to both databases.
func (r *Relay) ask(ctx context.Context, active, other string, e *Entry) (a, b *answer, err error) {
	var wg sync.WaitGroup
	var err2 error
	one := func(base string, to **answer, err *error) {
		resp, e2 := r.send(ctx, base, e, maxCompared)
		if e2 == nil {
			*to, e2 = parse(resp.body)
		}
		*err = e2
	}
	wg.Go(func() { one(active, &a, &err) })
	wg.Go(func() { one(other, &b, &err2) })
	wg.Wait()
	return a, b, errors.Join(err, err2)
}

// recorder keeps the status of an answer.
type recorder struct {
	http.ResponseWriter
	code int
}

func (r *recorder) WriteHeader(code int) {
	if r.code < 200 {
		r.code = code
	}
	r.ResponseWriter.WriteHeader(code)
}
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// read sends a query to the active database. When there is room, both databases are asked again on the side, to compare.
func (r *Relay) read(w http.ResponseWriter, req *http.Request, e *Entry, q *schema.Request) {
	start := time.Now()
	rec := &recorder{w, 0}
	active, _ := r.roles()
	if q.Extensions.PersistedQuery.Sha256Hash != "" {
		req.Header = e.Header.Clone()
		req.Method, req.URL.RawQuery = http.MethodPost, ""
	} else if req.Method == http.MethodGet { // the comparison sends it as POST
		b, err := json.Marshal(map[string]any{"query": q.Query, "operationName": q.OperationName, "variables": q.Variables})
		if err == nil {
			r.pass(rec, req, nil)
			r.metrics.answered(active, "query", time.Since(start), rec.code < 300)
			e.Body, e.Header = b, jsonHeader(e.Header)
			r.compareLater(e)
			return
		}
	}
	r.pass(rec, req, e.Body)
	r.metrics.answered(active, "query", time.Since(start), rec.code < 300)
	r.compareLater(e)
}

func (r *Relay) compareLater(e *Entry) {
	if !r.Compare {
		return
	}
	select {
	case r.compare <- struct{}{}:
	default:
		r.metrics.compared.WithLabelValues("skipped").Inc()
		return
	}
	r.running.Go(func() {
		defer func() { <-r.compare }()
		kind, where := r.compareOnce(e)
		if kind == "different" || kind == "order" { // a write may have come between
			time.Sleep(100 * time.Millisecond)
			kind, where = r.compareOnce(e)
		}
		if kind == "different" && !strings.HasPrefix(where, oneError) && r.freePage(e.Body) {
			kind = "page"
		}
		r.metrics.compared.WithLabelValues(kind).Inc()
		if kind == "different" {
			r.report(r.life, "answer", where, e)
		}
	})
}

// freePage tells whether a query takes a page of a list without saying the whole order: each database then has the right
// to give other nodes. The order is whole when it uses an @id.
func (r *Relay) freePage(body []byte) bool {
	q := struct {
		Query     string
		Variables map[string]any
	}{Query: string(body)} // when it is not JSON
	if json.Valid(body) && json.Unmarshal(body, &q) != nil {
		return false
	}
	doc, err := parser.ParseQuery(&ast.Source{Input: q.Query})
	if err != nil {
		return false
	}
	r.mu.Lock()
	s := r.compiled
	r.mu.Unlock()
	unique := func(name string) bool {
		if s == nil {
			return false
		}
		known := false
		for _, t := range s.Store.Model.Types {
			if f := t.Field(name); f != nil {
				if known = f.XID; !known {
					return false
				}
			}
		}
		return known
	}
	free := func(f *ast.Field) bool {
		if f.Arguments.ForName("first") == nil && f.Arguments.ForName("offset") == nil {
			return false
		}
		order := f.Arguments.ForName("order")
		if order == nil {
			return true
		}
		value, err := order.Value.Value(q.Variables)
		way, ok := value.(map[string]any)
		if err != nil || !ok {
			return false // not known: better one difference too many than one too few
		}
		for ; way != nil; way, _ = way["then"].(map[string]any) {
			for _, direction := range []string{"asc", "desc"} {
				if name, _ := way[direction].(string); unique(name) {
					return false
				}
			}
		}
		return true
	}
	var walk func(set ast.SelectionSet) bool
	walk = func(set ast.SelectionSet) bool {
		return slices.ContainsFunc(set, func(one ast.Selection) bool {
			switch one := one.(type) {
			case *ast.Field:
				return free(one) || walk(one.SelectionSet)
			case *ast.InlineFragment:
				return walk(one.SelectionSet)
			}
			return false
		})
	}
	return slices.ContainsFunc(doc.Operations, func(o *ast.OperationDefinition) bool { return walk(o.SelectionSet) }) ||
		slices.ContainsFunc(doc.Fragments, func(f *ast.FragmentDefinition) bool { return walk(f.SelectionSet) })
}

// compareOnce asks both databases, and skips when they do not have the same writes.
func (r *Relay) compareOnce(e *Entry) (kind, where string) {
	before, ok := r.settled()
	if !ok {
		return "skipped", ""
	}
	active, other := r.roles()
	ctx, stop := context.WithTimeout(r.life, r.Timeout)
	defer stop()
	a, b, err := r.ask(ctx, active, other, e)
	if after, ok := r.settled(); err != nil || !ok || after != before {
		return "skipped", ""
	}
	return compare(a, b)
}

// readSchema asks the active database for its schema, to know the nodes that the mutations name.
func (r *Relay) readSchema(ctx context.Context) {
	active, _ := r.roles()
	h := http.Header{"Content-Type": {"application/json"}}
	if r.AdminToken != "" {
		h.Set("X-Dgraph-AuthToken", r.AdminToken)
	}
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer stop()
	resp, err := r.send(ctx, active, &Entry{Path: "/admin", Header: h, Body: []byte(`{"query":"{ getGQLSchema { schema } }"}`)}, 0)
	if err != nil {
		return // it is tried again
	}
	var answer struct {
		Data struct{ GetGQLSchema *struct{ Schema string } }
	}
	if err := json.Unmarshal(resp.body, &answer); err != nil || answer.Data.GetGQLSchema == nil {
		return
	}
	input := answer.Data.GetGQLSchema.Schema
	r.mu.Lock()
	same := input == r.input
	r.mu.Unlock()
	if same {
		return
	}
	s, err := server.New(input)
	if err != nil {
		slog.WarnContext(ctx, "the relay does not understand the schema, so the writes go one by one and are not checked", "error", err)
		s = nil
	} else if l := uids(s.Store.Model); len(l) > 0 {
		slog.WarnContext(ctx, "fields of type ID: each database gives its own ids, so a client that keeps them cannot change of database", "fields", len(l), "example", l[0])
	}
	r.mu.Lock()
	r.input, r.compiled = input, s
	r.mu.Unlock()
}

func (r *Relay) watchSchema(ctx context.Context) {
	for first := true; ; first = false {
		r.readSchema(ctx)
		if first {
			close(r.asked)
		}
		r.mu.Lock()
		wait := time.Minute
		if r.input == "" {
			wait = time.Second
		}
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
