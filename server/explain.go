package server

import (
	"context"
	"time"
)

// explainHeader asks for the SQL of a request in the extensions of its answer: "plan" adds how PostgreSQL runs it, and
// "analyze" runs the reads a second time to measure each step. Only for those who may administer.
const explainHeader = "X-Kumigraph-Explain"

type explainKey struct{}

func explains(ctx context.Context) string {
	mode, _ := ctx.Value(explainKey{}).(string)
	return mode
}

type explained struct {
	Seconds    float64              `json:"seconds"`
	SQLSeconds float64              `json:"sqlSeconds"`
	Count      int                  `json:"statementCount"`
	Statements []explainedStatement `json:"statements"` // the first ones
}

type explainedStatement struct {
	SQL     string  `json:"sql"`
	Args    []any   `json:"args,omitempty"`
	Seconds float64 `json:"seconds"`
	Plan    string  `json:"plan,omitempty"`
	Error   string  `json:"error,omitempty"`
}

func (s *Server) explain(ctx context.Context, r *record, took time.Duration, analyze bool) explained {
	statements, count, sqlTime := r.trace.Statements()
	out := explained{Seconds: took.Seconds(), SQLSeconds: sqlTime.Seconds(), Count: count}
	for _, st := range statements {
		e := explainedStatement{SQL: st.SQL, Args: st.Args, Seconds: st.Time.Seconds()}
		if st.Err != nil {
			e.Error = st.Err.Error()
		}
		if r.kind == "query" {
			plan, err := s.Store.Explain(ctx, st, analyze)
			if e.Plan = plan; err != nil {
				e.Plan = err.Error()
			}
		}
		out.Statements = append(out.Statements, e)
	}
	return out
}
