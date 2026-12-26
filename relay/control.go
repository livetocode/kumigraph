package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dgraph-io/gqlparser/v2/ast"
	"github.com/dgraph-io/gqlparser/v2/parser"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/livetocode/kumigraph/internal/dashboard"
	"github.com/livetocode/kumigraph/schema"
	"github.com/livetocode/kumigraph/server"
)

// mutates tells whether a request runs a mutation. One that cannot be read does not run at all.
func mutates(q *schema.Request) bool {
	doc, err := parser.ParseQuery(&ast.Source{Input: q.Query})
	if err != nil {
		return false
	}
	for _, op := range doc.Operations {
		if op.Operation == ast.Mutation && (q.OperationName == "" || op.Name == q.OperationName) {
			return true
		}
	}
	return false
}

type metrics struct {
	registry *prometheus.Registry
	applied  *prometheus.CounterVec
	compared *prometheus.CounterVec
	times    *prometheus.HistogramVec
	failures *prometheus.CounterVec
	handler  http.Handler
}

func newMetrics(r *Relay) *metrics {
	name := func(s string) string { return "kumigraph_relay_" + s }
	m := &metrics{
		registry: prometheus.NewRegistry(),
		applied: prometheus.NewCounterVec(prometheus.CounterOpts{Name: name("writes_total"), Help: "Writes copied to the other database. same: its nodes were read in both and are equal; " +
			"suspect: they are not, and are read again later; different: they still are not; unchecked: they changed again meanwhile, or the write names no node; ok: not compared; refused: only the active one took it; unknown: only the other one has it for sure; twice: the other one may have it twice; retried: tries that failed."}, []string{"result"}),
		compared: prometheus.NewCounterVec(prometheus.CounterOpts{Name: name("queries_compared_total"), Help: "Queries sent to both databases. order: only the order of a list differs; page: they differ, and the query takes a page without a whole order; " +
			"skipped: the other database was late, or the relay busy."}, []string{"result"}),
		times: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: name("request_duration_seconds"), Help: "Time to answer, by database.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}}, []string{"database", "kind"}),
		failures: prometheus.NewCounterVec(prometheus.CounterOpts{Name: name("failures_total"), Help: "Requests that a database did not answer, or refused."}, []string{"database", "kind"}),
	}
	gauge := func(n, help string, v func() float64) prometheus.Collector {
		return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name(n), Help: help}, v)
	}
	m.registry.MustRegister(m.applied, m.compared, m.times, m.failures, server.BuildInfo(), collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		gauge("queue_entries", "Writes that the other database does not have yet.", func() float64 { return float64(r.status().Queue) }),
		gauge("queue_age_seconds", "Age of the oldest of them.", func() float64 { return r.status().QueueSeconds }),
		gauge("other_reachable", "1 when the other database takes the writes.", func() float64 { return one(r.status().Reachable) }),
		gauge("problems", "What /relay/problems describes, or -1 when it cannot be read.", func() float64 {
			l, err := r.queue.problems()
			if err != nil {
				return -1
			}
			return float64(len(l))
		}),
		gauge("paused", "1 when the copy is paused.", func() float64 { return one(r.status().Paused) }))
	for base := range r.Bases {
		m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name("active"), Help: "1 for the database that answers.",
			ConstLabels: prometheus.Labels{"database": base}}, func() float64 { active, _ := r.roles(); return one(active == base) }))
	}
	m.handler = promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
	return m
}

func one(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (m *metrics) answered(base, kind string, took time.Duration, ok bool) {
	m.times.WithLabelValues(base, kind).Observe(took.Seconds())
	if !ok {
		m.failures.WithLabelValues(base, kind).Inc()
	}
}

// Status is what /relay/status shows.
type Status struct {
	Active       string   `json:"active"`
	Other        string   `json:"other"`
	Paused       bool     `json:"paused"`
	Reachable    bool     `json:"otherReachable"`
	Queue        int      `json:"queue"`
	QueueSeconds float64  `json:"queueSeconds"`
	Suspects     int      `json:"suspects"` // nodes that differed, to read again
	Problems     int      `json:"problems"`
	Warnings     []string `json:"warnings,omitempty"`
}

func (r *Relay) status() Status {
	s := Status{}
	s.Active, s.Other = r.roles()
	r.mu.Lock()
	s.Paused, s.Reachable, s.Queue, s.Suspects = r.paused, r.reachable, r.waiting, len(r.suspects)
	compiled := r.compiled
	r.mu.Unlock()
	if s.Queue > 0 {
		if first, err := r.queue.next(1, func(uint64) bool { return false }); err == nil && len(first) == 1 {
			s.QueueSeconds = time.Since(first[0].Time).Seconds()
		}
	}
	if compiled == nil {
		s.Warnings = append(s.Warnings, "the schema is not known: the writes go one by one and are not checked")
	} else if l := uids(compiled.Store.Model); len(l) > 0 {
		s.Warnings = append(s.Warnings, "each database gives its own values to the fields of type ID: "+strings.Join(l, ", "))
	}
	return s
}

// control answers /metrics and /relay/...
func (r *Relay) control(w http.ResponseWriter, req *http.Request) {
	action := strings.TrimPrefix(req.URL.Path, "/relay/")
	show := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		e := json.NewEncoder(w)
		e.SetIndent("", "  ")
		_ = e.Encode(v) // the client is gone
	}
	switch req.URL.Path {
	case "/metrics":
		r.metrics.handler.ServeHTTP(w, req)
		return
	case "/dashboard":
		dashboard.ServeHTTP(w, req)
		return
	case "/relay/health":
		show(map[string]string{"status": "up"})
		return
	}
	if err := r.Guard.Refuses(req); err != nil {
		refuse(w, http.StatusForbidden, err.Error())
		return
	}
	all := func() (Status, error) {
		s := r.status()
		problems, err := r.queue.problems()
		s.Problems = len(problems)
		return s, err
	}
	if req.Method == http.MethodGet {
		var v any
		var err error
		switch action {
		case "status":
			v, err = all()
		case "problems":
			v, err = r.queue.problems()
		default:
			refuse(w, http.StatusNotFound, "ask for /relay/status or /relay/problems")
			return
		}
		if err != nil {
			refuse(w, http.StatusInternalServerError, err.Error())
			return
		}
		show(v)
		return
	}
	var err error
	switch action {
	case "pause", "resume":
		err = r.pause(action == "pause")
	case "switch":
		err = r.change(req.Context(), req.URL.Query().Get("to"), req.URL.Query().Get("force") == "true")
	case "clear-queue":
		err = r.clear()
	case "clear-problems":
		err = r.queue.empty(problemBucket)
	default:
		err = fmt.Errorf("%q is not one of pause, resume, switch, clear-queue, clear-problems", action)
	}
	if err != nil {
		refuse(w, http.StatusConflict, err.Error())
		return
	}
	slog.InfoContext(req.Context(), "administration", "action", strings.TrimSpace(action+" "+req.URL.Query().Get("to")), "client", req.RemoteAddr)
	s, err := all()
	if err != nil {
		refuse(w, http.StatusInternalServerError, err.Error())
		return
	}
	show(s)
}

// pause stops the copy, or starts it again. The writes gather in the queue meanwhile.
func (r *Relay) pause(yes bool) error {
	v := "no"
	if yes {
		v = "yes"
	}
	if err := r.queue.setState("paused", v); err != nil {
		return err
	}
	r.mu.Lock()
	r.paused = yes
	if yes {
		r.pauses++
	}
	r.mu.Unlock()
	r.wake()
	return nil
}

const patience = 30 * time.Second

// alone runs f while nothing is written to the active database.
func (r *Relay) alone(f func() error) error {
	wait, release := r.incoming.take(nil, true)
	defer release()
	wait()
	return f()
}

// clear forgets the queue. It is for the start of an import in the other database: what is written before the export
// is in it. The copy must be paused, and resumes after the import.
func (r *Relay) clear() error {
	r.mu.Lock()
	paused := r.paused
	r.mu.Unlock()
	if !paused {
		return fmt.Errorf("pause the copy first")
	}
	return r.alone(func() error {
		wait, release := r.outgoing.take(nil, true) // the copies in progress
		defer release()
		wait()
		if err := r.queue.empty(queueBucket); err != nil {
			return err
		}
		r.mu.Lock()
		r.pending, r.waiting, r.sinceAll = map[string]int{}, 0, 0
		r.mu.Unlock()
		return nil
	})
}

// change makes the other database the active one, once it has all the writes. The new writes wait meanwhile.
func (r *Relay) change(ctx context.Context, to string, force bool) error {
	active, other := r.roles()
	if to == active {
		return nil
	}
	if to != other {
		return fmt.Errorf("to is %s or %s", active, other)
	}
	check := func() error {
		if problems, err := r.queue.problems(); err != nil {
			return err
		} else if len(problems) > 0 && !force {
			return fmt.Errorf("there are %d problems: read /relay/problems, then clear them or add force=true", len(problems))
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	return r.alone(func() error {
		for end := time.Now().Add(patience); ; time.Sleep(20 * time.Millisecond) {
			r.mu.Lock()
			waiting, paused, reachable := r.waiting, r.paused, r.reachable
			r.mu.Unlock()
			if waiting == 0 && !paused {
				break
			}
			if paused || !reachable || time.Now().After(end) {
				return fmt.Errorf("%s does not have the last %d writes yet: %s stays active", to, waiting, active)
			}
		}
		r.judging.Lock() // nothing is written now: what differs is different
		defer r.judging.Unlock()
		if left := r.judge(ctx); left > 0 && !force {
			return fmt.Errorf("%d nodes that differed could not be read again: %s stays active", left, active)
		}
		if err := check(); err != nil {
			return err
		}
		if err := r.queue.setState("active", to); err != nil {
			return err
		}
		r.mu.Lock()
		r.active, r.reachable = to, true
		hangUp := r.hangUp
		r.sockets, r.hangUp = context.WithCancel(r.life)
		r.mu.Unlock()
		hangUp()
		return nil
	})
}
