package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/livetocode/kumigraph/server"
)

// maxBody is the size after which a request is passed on without being recorded.
const maxBody = 8 << 20

// Sample is one line of the file.
type Sample struct {
	Time          time.Time      `json:"time"`
	Status        int            `json:"status"`
	Ms            int64          `json:"ms"`
	Path          string         `json:"path,omitempty"` // of a request in DQL, that has nothing else
	Query         string         `json:"query,omitempty"`
	OperationName string         `json:"operationName,omitempty"`
	Variables     map[string]any `json:"variables,omitempty"`
}

type shape [32]byte

func (s *Sample) shape() shape {
	if s.Path != "" {
		return sha256.Sum256([]byte("path " + s.Path))
	}
	return shapeOf(s.Query, s.Variables)
}

// recorder writes the samples from its own goroutine. When it cannot follow, it drops samples: it never slows the relay.
type recorder struct {
	queue chan captured
	done  chan struct{}
	file  *os.File
	most  int
	limit int64

	mu                                               sync.Mutex
	closed                                           bool
	kept                                             map[shape]int
	size                                             int64
	seen, written, dropped, tooLarge, unread, failed int
}

type captured struct {
	dql     string        // the path, for a request in DQL: nothing else is kept
	request *http.Request // its method, URL and content headers only
	body    []byte
	start   time.Time
	ms      int64
	status  int
}

func newRecorder(name string, most int, limit int64) (*recorder, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600) // the variables may be private
	if err != nil {
		return nil, err
	}
	r := &recorder{queue: make(chan captured, 1000), done: make(chan struct{}), file: f, most: most, limit: limit, kept: map[shape]int{}}
	in := bufio.NewReader(f)
	for {
		line, err := in.ReadBytes('\n')
		if len(line) > 0 {
			var s Sample
			if e := json.Unmarshal(line, &s); e != nil || s.Query == "" && s.Path == "" || err == io.EOF {
				f.Close()
				return nil, fmt.Errorf("%s is not a whole file of samples: choose another name", name)
			}
			r.kept[s.shape()]++
			r.size += int64(len(line))
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			f.Close()
			return nil, err
		}
	}
	go r.run()
	return r, nil
}

func (r *recorder) add(c captured) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen++
	if r.closed {
		r.dropped++
		return
	}
	select {
	case r.queue <- c:
	default:
		r.dropped++
	}
}

func (r *recorder) count(n *int) {
	r.mu.Lock()
	*n++
	r.mu.Unlock()
}

func (r *recorder) run() {
	defer close(r.done)
	for c := range r.queue {
		s := Sample{Time: c.start, Status: c.status, Ms: c.ms, Path: c.dql}
		if c.dql == "" {
			c.request.Body = io.NopCloser(bytes.NewReader(c.body))
			req, err := server.ReadRequest(c.request, 0)
			if err != nil || req.Query == "" {
				r.count(&r.unread)
				continue
			}
			s.Query, s.OperationName, s.Variables = req.Query, req.OperationName, req.Variables
		}
		key := s.shape()
		r.mu.Lock()
		full := r.kept[key] >= r.most || r.size >= r.limit
		r.mu.Unlock()
		if full {
			continue
		}
		line, err := json.Marshal(s)
		if err == nil {
			_, err = r.file.Write(append(line, '\n'))
		}
		if err != nil {
			log.Printf("this request is not recorded: %v", err)
			r.count(&r.failed)
			continue
		}
		r.mu.Lock()
		r.kept[key]++
		r.written++
		r.size += int64(len(line)) + 1
		r.mu.Unlock()
	}
}

func (r *recorder) close() error {
	r.mu.Lock()
	r.closed = true // a request may still end after the wait of the stop
	close(r.queue)
	r.mu.Unlock()
	<-r.done
	return r.file.Close()
}

func (r *recorder) summary() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := fmt.Sprintf("%d requests, %d recorded now, %d shapes in the file, %.1f MB", r.seen, r.written, len(r.kept), float64(r.size)/(1<<20))
	for _, c := range []struct {
		n    int
		what string
	}{{r.dropped, "dropped, too many at once"}, {r.tooLarge, "too large"}, {r.unread, "not readable"}, {r.failed, "not written"}} {
		if c.n > 0 {
			s += fmt.Sprintf(", %d %s", c.n, c.what)
		}
	}
	if r.size >= r.limit {
		s += ", FILE FULL: nothing more is recorded"
	}
	return s
}

var (
	literals = regexp.MustCompile(`"""(?s:.*?)"""|"(?:\\.|[^"\\\n])*"|-?\b\d+(?:\.\d+)?\b`)
	digits   = regexp.MustCompile(`\d+`)
	comments = regexp.MustCompile(`(?m)^\s*#.*$`)
)

// shapeOf is the same for the requests that differ only by their values. The names of the variables that are given
// count, and the fields of their objects too: they change what a mutation does.
func shapeOf(query string, variables map[string]any) shape {
	q := literals.ReplaceAllString(comments.ReplaceAllString(query, ""), "0")
	q = strings.Join(strings.Fields(digits.ReplaceAllString(q, "0")), " ")
	v, _ := json.Marshal(form(variables)) // sorted keys
	return sha256.Sum256([]byte(q + "\n" + string(v)))
}

func form(v any) any {
	switch v := v.(type) {
	case nil:
		return nil
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = form(e)
		}
		return out
	case []any:
		if len(v) == 0 {
			return "empty"
		}
		return []any{form(v[0])}
	}
	return 0
}

// tee keeps a copy of the body while the relay sends it.
type tee struct {
	io.ReadCloser
	mu    sync.Mutex
	copy  bytes.Buffer
	large bool
}

func (t *tee) Read(p []byte) (int, error) {
	n, err := t.ReadCloser.Read(p)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.copy.Len()+n > maxBody {
		t.large = true
		t.copy = bytes.Buffer{}
	} else if !t.large {
		t.copy.Write(p[:n])
	}
	return n, err
}

type status struct {
	http.ResponseWriter
	code int
}

func (s *status) WriteHeader(code int) {
	if s.code < 200 {
		s.code = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *status) Write(b []byte) (int, error) {
	if s.code < 200 {
		s.code = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (s *status) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func newRelay(target *url.URL, rec *recorder) http.Handler {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 100
	transport.DisableCompression = true // the encoding is between the application and Dgraph
	proxy := &httputil.ReverseProxy{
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
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if !errors.Is(err, r.Context().Err()) {
				log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/query" || r.URL.Path == "/mutate" || r.URL.Path == "/commit" {
			start, s := time.Now(), &status{ResponseWriter: w}
			defer func() {
				rec.add(captured{dql: r.URL.Path, start: start, ms: time.Since(start).Milliseconds(), status: s.code})
			}()
			proxy.ServeHTTP(s, r)
			return
		}
		if r.URL.Path != "/graphql" || r.Method != http.MethodPost && r.Method != http.MethodGet || r.Header.Get("Upgrade") != "" {
			proxy.ServeHTTP(w, r)
			return
		}
		c := captured{start: time.Now(), request: &http.Request{Method: r.Method, URL: r.URL, Header: http.Header{
			"Content-Type": r.Header.Values("Content-Type"), "Content-Encoding": r.Header.Values("Content-Encoding")}}}
		body := &tee{ReadCloser: r.Body}
		if r.ContentLength != 0 {
			r.Body = body
		}
		s := &status{ResponseWriter: w}
		defer func() { // also when the application leaves before the end
			c.ms, c.status = time.Since(c.start).Milliseconds(), s.code
			body.mu.Lock()
			c.body = bytes.Clone(body.copy.Bytes())
			large := body.large
			body.mu.Unlock()
			if large {
				rec.count(&rec.tooLarge)
				return
			}
			rec.add(c)
		}()
		proxy.ServeHTTP(s, r)
	})
}
