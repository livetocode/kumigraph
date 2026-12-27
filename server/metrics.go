package server

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

// metrics are what Prometheus reads in /metrics.
type metrics struct {
	registry   *prometheus.Registry
	requests   *prometheus.CounterVec
	durations  *prometheus.HistogramVec
	inFlight   prometheus.Gauge
	bytes      prometheus.Counter
	slow       prometheus.Counter
	operations *prometheus.CounterVec
	time       *prometheus.CounterVec
	statements prometheus.Counter
	sqlTime    prometheus.Counter
	retries    *prometheus.CounterVec
}

func newMetrics(s *Server) *metrics {
	counter := func(name, help string) prometheus.Counter {
		return prometheus.NewCounter(prometheus.CounterOpts{Name: "kumigraph_" + name, Help: help})
	}
	vec := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts{Name: "kumigraph_" + name, Help: help}, labels)
	}
	m := &metrics{
		registry: prometheus.NewRegistry(),
		requests: vec("requests_total", "HTTP requests on /graphql, by kind and result, and each time that the query of a subscription is asked again. A request with any error in its answer is an error.", "kind", "result"),
		durations: prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "kumigraph_request_duration_seconds", Help: "Time to answer a request.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30}}, []string{"kind"}),
		inFlight:   prometheus.NewGauge(prometheus.GaugeOpts{Name: "kumigraph_requests_in_flight", Help: "Requests being answered."}),
		bytes:      counter("response_bytes_total", "Bytes of the answers, before compression."),
		slow:       counter("slow_requests_total", "Requests that took longer than -slow, and are in the log."),
		operations: vec("operations_total", "Queries and mutations of the API, like queryTeam, by result. A request may have several.", "operation", "result"),
		time:       vec("operation_seconds_total", "Time of the queries and mutations of the API.", "operation"),
		statements: counter("sql_statements_total", "SQL statements that the requests ran."),
		sqlTime:    counter("sql_seconds_total", "Time that the requests waited for PostgreSQL."),
		retries:    vec("retries_total", "Transactions that ran again: a deadlock, the same @id written twice at once, a lost connection.", "reason"),
	}
	m.registry.MustRegister(m.requests, m.durations, m.inFlight, m.bytes, m.slow, m.operations, m.time, m.statements, m.sqlTime, m.retries,
		BuildInfo(), database{s}, collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	s.Store.OnRetry = func(reason string) { m.retries.WithLabelValues(reason).Inc() }
	return m
}

// BuildInfo tells which program answers: a service may have several.
func BuildInfo() prometheus.Collector {
	host, _ := os.Hostname() // empty when the system does not say it
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "kumigraph_build_info", Help: "Always 1. The version of the program, and the name of its host.",
		ConstLabels: prometheus.Labels{"version": Version, "host": host}}, func() float64 { return 1 })
}

// operation counts one field of Query or Mutation.
func (m *metrics) operation(name string, start time.Time, failed bool) {
	m.operations.WithLabelValues(name, result(failed)).Inc()
	m.time.WithLabelValues(name).Add(time.Since(start).Seconds())
}

func result(failed bool) string {
	if failed {
		return "error"
	}
	return "ok"
}

// record is what is known of one request.
type record struct {
	kind   string // query, mutation, or invalid
	query  string
	fields []string // the names in Query or Mutation
	trace  postgres.Trace
}

type recordKey struct{}

func recordOf(ctx context.Context) *record {
	if r, ok := ctx.Value(recordKey{}).(*record); ok {
		return r
	}
	return &record{} // nobody reads it
}

func (m *metrics) finish(ctx context.Context, r *record, took time.Duration, resp *schema.Response, slow time.Duration) {
	bytes, failed := resp.Data.Len(), len(resp.Errors) > 0
	statements, count, sqlTime := r.trace.Statements()
	m.requests.WithLabelValues(r.kind, result(failed)).Inc()
	m.durations.WithLabelValues(r.kind).Observe(took.Seconds())
	m.bytes.Add(float64(bytes))
	m.statements.Add(float64(count))
	m.sqlTime.Add(sqlTime.Seconds())
	if failed {
		slog.DebugContext(ctx, "request with an error", "kind", r.kind, "operations", strings.Join(r.fields, " "), "duration", logs.Seconds(took),
			"error", resp.Errors.Error())
	}
	if slow <= 0 || took < slow {
		return
	}
	m.slow.Inc()
	var longest postgres.Statement
	for _, s := range statements {
		if s.Time >= longest.Time {
			longest = s
		}
	}
	// neither the variables, nor the texts and numbers of the GraphQL, nor the values of the SQL: they are the data of the users
	slog.WarnContext(ctx, "slow request", "kind", r.kind, "operations", strings.Join(r.fields, " "), "duration", logs.Seconds(took),
		"statements", count, "sql_duration", logs.Seconds(sqlTime), "bytes", bytes, "graphql", logs.Query(r.query),
		"longest_duration", logs.Seconds(longest.Time), "longest_sql", logs.OneLine(longest.SQL))
}

// database reads the state of the server and of PostgreSQL when Prometheus asks.
type database struct{ *Server }

var (
	up          = prometheus.NewDesc("kumigraph_postgres_up", "1 when PostgreSQL answers.", nil, nil)
	version     = prometheus.NewDesc("kumigraph_schema_version", "How many times the schema changed. It must be the same on all the servers of a database.", nil, nil)
	toIndex     = prometheus.NewDesc("kumigraph_indexes_to_build", "Indexes that are being made in the background.", nil, nil)
	connections = prometheus.NewDesc("kumigraph_pool_connections", "Connections to PostgreSQL.", []string{"state"}, nil)
	subscribed  = prometheus.NewDesc("kumigraph_subscriptions", "Subscriptions that are open.", nil, nil)
	polled      = prometheus.NewDesc("kumigraph_subscription_queries", "Different queries behind them. Each server asks its own again at an interval, if something was written.", nil, nil)
	waited      = prometheus.NewDesc("kumigraph_pool_wait_seconds_total", "Time that the requests waited for a connection.", nil, nil)
	bytesUsed   = prometheus.NewDesc("kumigraph_database_bytes", "Size of the database on disk. Up to 5 minutes old.", nil, nil)
	nodes       = prometheus.NewDesc("kumigraph_nodes", "Nodes of each type, as PostgreSQL estimates them. Up to 5 minutes old.", []string{"type"}, nil)
)

func (d database) Describe(c chan<- *prometheus.Desc) {
	for _, one := range []*prometheus.Desc{up, version, toIndex, subscribed, polled, connections, waited, bytesUsed, nodes} {
		c <- one
	}
}

func (d database) Collect(c chan<- prometheus.Metric) {
	gauge := func(desc *prometheus.Desc, v float64, labels ...string) {
		c <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, v, labels...)
	}
	d.subscriptions.mu.Lock()
	open, feeds := d.open, len(d.feeds)
	d.subscriptions.mu.Unlock()
	gauge(subscribed, float64(open))
	gauge(polled, float64(feeds))
	pool := d.Store.Pool
	if pool == nil {
		return
	}
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	answers := 0.0
	if pool.Ping(ctx) == nil {
		answers = 1
	}
	gauge(up, answers)
	gauge(toIndex, float64(len(d.building.indexing())))
	st := pool.Stat()
	gauge(connections, float64(st.AcquiredConns()), "used")
	gauge(connections, float64(st.IdleConns()), "idle")
	gauge(connections, float64(st.MaxConns()), "max")
	c <- prometheus.MustNewConstMetric(waited, prometheus.CounterValue, st.EmptyAcquireWaitTime().Seconds())
	d.mu.RLock()
	defer d.mu.RUnlock()
	gauge(version, float64(d.Store.Version))
	byType, size := d.Store.Sizes()
	gauge(bytesUsed, size)
	for name, n := range byType {
		gauge(nodes, n, name)
	}
}
