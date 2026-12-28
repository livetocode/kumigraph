package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/livetocode/kumigraph/identity"
	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/schema"
)

// The two protocols of the subscriptions. Dgraph only has the first one, whose name is misleading: it is the one of the
// old library subscriptions-transport-ws, and the library graphql-ws speaks the second one.
const (
	oldProtocol = "graphql-ws"           // https://github.com/apollographql/subscriptions-transport-ws/blob/master/PROTOCOL.md
	newProtocol = "graphql-transport-ws" // https://github.com/enisdenjo/graphql-ws/blob/master/PROTOCOL.md
)

// What the new protocol says when it closes a connection.
const (
	badMessage   websocket.StatusCode = 4400
	unauthorized websocket.StatusCode = 4401
	forbidden    websocket.StatusCode = 4403 // the library graphql-ws connects again after it, and may take a new token first
	noProtocol   websocket.StatusCode = 4406
	tooLate      websocket.StatusCode = 4408
	sameID       websocket.StatusCode = 4409
	tooManyInits websocket.StatusCode = 4429
)

const (
	maxMessage  = 1 << 20 // bytes, of a client
	firstWait   = 10 * time.Second
	writeWait   = 30 * time.Second
	pingEvery   = 30 * time.Second // the proxies close the connections that are silent
	pongWait    = 15 * time.Second
	closeReason = 120 // bytes: what fits in a close frame
)

// IsWebSocket recognizes the request that opens a WebSocket.
func IsWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

type message struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// socket is one connection, that may have several subscriptions.
type socket struct {
	server *Server
	conn   *websocket.Conn
	ctx    context.Context
	old    bool // it speaks oldProtocol
	header http.Header
	begun  atomic.Bool // the client said something
	ready  bool        // it sent connection_init

	known  atomic.Bool // the server knows who it is, or does not ask
	expiry *time.Timer // of the identity, if it has one
	user   string      // its ID
	client string      // the address

	mu      sync.Mutex
	running map[string]*operation
	all     sync.WaitGroup
}

type operation struct {
	stop context.CancelFunc
	done chan struct{}
}

// mayConnect applies Dgraph.Allow-Origin: CORS does not protect a WebSocket.
func (s *Server) mayConnect(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	s.mu.RLock()
	defer s.mu.RUnlock()
	if origin == "" || s.Schema == nil {
		return true
	}
	allowed := s.Schema.Meta().AllowedCorsOrigins()
	if len(allowed) == 0 || allowed[origin] {
		return true
	}
	u, err := url.Parse(origin)
	return err == nil && strings.EqualFold(u.Host, r.Host)
}

func (s *Server) socket(w http.ResponseWriter, r *http.Request) {
	if !s.mayConnect(r) {
		http.Error(w, "this origin is not in Dgraph.Allow-Origin", http.StatusForbidden)
		return
	}
	l := &s.subscriptions
	l.mu.Lock()
	full := s.MaxSubscriptions > 0 && l.conns >= s.MaxSubscriptions
	if !full {
		l.conns++
	}
	l.mu.Unlock()
	if full {
		http.Error(w, "the server has too many connections for subscriptions: try again later", http.StatusServiceUnavailable)
		return
	}
	defer func() {
		l.mu.Lock()
		l.conns--
		l.mu.Unlock()
	}()
	s.side.Add(1) // http.Server does not wait for these connections
	defer s.side.Done()
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{newProtocol, oldProtocol}, InsecureSkipVerify: true}) // mayConnect checked
	if err != nil {
		return // it answered
	}
	defer func() { _ = conn.CloseNow() }()
	if conn.Subprotocol() == "" {
		_ = conn.Close(noProtocol, "Subprotocol not acceptable: use "+newProtocol+" or "+oldProtocol)
		return
	}
	conn.SetReadLimit(maxMessage)
	ctx, cancel := context.WithCancel(r.Context())
	k := &socket{server: s, conn: conn, ctx: ctx, old: conn.Subprotocol() == oldProtocol, header: r.Header.Clone(), client: r.RemoteAddr, running: map[string]*operation{}}
	k.known.Store(!s.closed())
	defer k.all.Wait()
	defer cancel()
	defer func() {
		if k.expiry != nil {
			k.expiry.Stop()
		}
	}()
	// a client connects again after this code, maybe to another server
	defer context.AfterFunc(s.life, func() { _ = conn.Close(websocket.StatusGoingAway, "the server stops") })()
	defer time.AfterFunc(firstWait, func() {
		if !k.begun.Load() || !k.known.Load() {
			_ = conn.Close(tooLate, "Connection initialisation timeout")
		}
	}).Stop()
	k.all.Go(k.ping)
	k.read()
}

// ping finds the clients that left without a word.
func (k *socket) ping() {
	for {
		select {
		case <-k.ctx.Done():
			return
		case <-time.After(pingEvery):
		}
		ctx, stop := context.WithTimeout(k.ctx, pongWait)
		err := k.conn.Ping(ctx)
		stop()
		if err != nil {
			_ = k.conn.CloseNow()
			return
		}
	}
}

// send ignores the errors: a connection that fails is closed, and read sees it.
func (k *socket) send(id, kind string, payload []byte) {
	var b bytes.Buffer
	b.WriteString(`{"type":"` + kind + `"`)
	if id != "" {
		text, _ := json.Marshal(id) // a string
		b.WriteString(`,"id":`)
		b.Write(text)
	}
	if payload != nil {
		b.WriteString(`,"payload":`)
		b.Write(payload)
	}
	b.WriteByte('}')
	ctx, stop := context.WithTimeout(k.ctx, writeWait)
	defer stop()
	_ = k.conn.Write(ctx, websocket.MessageText, b.Bytes())
}

// close ends the connection of a client that does not follow its protocol.
func (k *socket) close(code websocket.StatusCode, reason string) {
	_ = k.conn.Close(code, strings.ToValidUTF8(reason[:min(len(reason), closeReason)], ""))
}

func said(err error) []byte {
	b, _ := json.Marshal(map[string]string{"message": err.Error()}) // strings
	return b
}

// read answers what the client says, until the connection ends.
func (k *socket) read() {
	for {
		_, b, err := k.conn.Read(k.ctx)
		if err != nil {
			return
		}
		k.begun.Store(true)
		var m message
		if err := json.Unmarshal(b, &m); err != nil {
			k.close(badMessage, "Invalid message received")
			return
		}
		answer := k.answerNew
		if k.old {
			answer = k.answerOld
		}
		if code, reason := answer(&m); code != 0 {
			k.close(code, reason)
			return
		}
	}
}

// answerNew gives the code and the reason to close the connection, or 0.
func (k *socket) answerNew(m *message) (websocket.StatusCode, string) {
	switch m.Type {
	case "connection_init":
		if k.ready {
			return tooManyInits, "Too many initialisation requests"
		}
		if err := k.init(m.Payload); err != nil {
			return badMessage, err.Error()
		}
		if err := k.identify(); err != nil {
			return forbidden, err.Error()
		}
		k.send("", "connection_ack", nil)
	case "ping":
		k.send("", "pong", m.Payload)
	case "pong":
	case "subscribe":
		if !k.ready {
			return unauthorized, "Unauthorized"
		}
		if m.ID == "" {
			return badMessage, "missing ID for subscribe operation"
		}
		req, err := k.request(m)
		if err != nil {
			return badMessage, err.Error()
		}
		k.mu.Lock()
		taken := k.running[m.ID] != nil
		k.mu.Unlock()
		if taken {
			return sameID, "Subscriber for " + m.ID + " already exists"
		}
		k.start(m.ID, req)
	case "complete":
		k.stop(m.ID)
	default:
		return badMessage, "unknown operation message of type: " + m.Type
	}
	return 0, ""
}

// answerOld has the words of the library that Dgraph uses, github.com/dgraph-io/graphql-transport-ws.
func (k *socket) answerOld(m *message) (websocket.StatusCode, string) {
	switch m.Type {
	case "connection_init":
		if err := k.init(m.Payload); err != nil {
			k.send("", "connection_error", said(err))
			break
		}
		if err := k.identify(); err != nil {
			k.send("", "connection_error", said(err))
			return forbidden, err.Error()
		}
		k.send("", "connection_ack", nil)
	case "start":
		if m.ID == "" {
			k.send("", "connection_error", said(errors.New("missing ID for start operation")))
			break
		}
		if !k.known.Load() { // this protocol may start without connection_init
			if err := k.identify(); err != nil {
				k.send("", "connection_error", said(err))
				return forbidden, err.Error()
			}
		}
		req, err := k.request(m)
		if err != nil {
			k.send(m.ID, "connection_error", said(err))
			break
		}
		k.stop(m.ID) // the same name again replaces it, like in the library of Apollo
		k.start(m.ID, req)
	case "stop":
		k.stop(m.ID)
		k.send(m.ID, "complete", nil)
	case "connection_terminate":
		return websocket.StatusNormalClosure, ""
	case "ka":
		k.send("", "ka", nil)
	default:
		k.send(m.ID, "error", said(fmt.Errorf("unknown operation message of type: %s", m.Type)))
	}
	return 0, ""
}

// init takes the headers of the payload, such as the token: a browser cannot send them with a WebSocket.
func (k *socket) init(payload json.RawMessage) error {
	values := map[string]any{}
	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &values); err != nil {
			return errors.New("invalid payload for type: connection_init")
		}
	}
	h := k.header.Clone() // the requests in progress read the other one
	for name, v := range values {
		if text, ok := v.(string); ok {
			h.Set(name, text)
		}
	}
	k.header, k.ready = h, true
	return nil
}

// identify finds who the client is, from the headers that it has now. The connection ends with its token.
func (k *socket) identify() error {
	if !k.server.closed() {
		return nil
	}
	who, err := k.server.Auth.Identify(k.ctx, k.header)
	if err != nil {
		slog.WarnContext(k.ctx, "refused", "path", "/graphql", "client", k.client, "error", err)
		var refusal *identity.Refusal
		if errors.As(err, &refusal) {
			err = errors.New(refusal.Reason)
		}
		return err
	}
	if k.expiry != nil {
		k.expiry.Stop()
	}
	if !who.Expiry.IsZero() {
		k.expiry = time.AfterFunc(time.Until(who.Expiry), func() { k.close(forbidden, "the token expired") })
	}
	k.user = who.ID
	k.known.Store(true)
	return nil
}

func (k *socket) request(m *message) (*schema.Request, error) {
	req := &schema.Request{}
	d := json.NewDecoder(bytes.NewReader(m.Payload))
	d.UseNumber()
	if err := d.Decode(req); err != nil {
		return nil, fmt.Errorf("invalid payload for type: %s", m.Type)
	}
	req.Header = k.header
	return req, nil
}

func (k *socket) start(id string, req *schema.Request) {
	ctx, stop := context.WithCancel(k.ctx)
	ctx = logs.WithUser(ctx, k.user)
	o := &operation{stop: stop, done: make(chan struct{})}
	k.mu.Lock()
	k.running[id] = o
	k.mu.Unlock()
	k.all.Go(func() {
		defer close(o.done)
		defer stop()
		k.run(ctx, id, o, req)
	})
}

// stop returns when nothing more is sent for id.
func (k *socket) stop(id string) {
	k.mu.Lock()
	o := k.running[id]
	delete(k.running, id)
	k.mu.Unlock()
	if o != nil {
		o.stop()
		<-o.done
	}
}

func (k *socket) run(ctx context.Context, id string, o *operation, req *schema.Request) {
	// the client may use id again as soon as it reads the last message
	forget := func() {
		k.mu.Lock()
		if k.running[id] == o {
			delete(k.running, id)
		}
		k.mu.Unlock()
	}
	err := k.server.persisted.Find(req)
	var one *subscriber
	if err == nil {
		one, err = k.server.subscribe(ctx, req)
	}
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		forget()
		if k.old {
			k.send(id, "error", said(err))
			k.send(id, "complete", nil)
			return
		}
		list, _ := json.Marshal(schema.AsGQLErrors(err)) // it only has texts and places
		k.send(id, "error", list)
		return
	}
	defer k.server.leave(one)
	kind := "next"
	if k.old {
		kind = "data"
	}
	for {
		select {
		case <-ctx.Done():
			return
		case answer, more := <-one.updates:
			if more {
				k.send(id, kind, answer)
				continue
			}
			if k.server.life.Err() == nil { // or the client would not subscribe again
				forget()
				k.send(id, "complete", nil)
			}
			return
		}
	}
}
