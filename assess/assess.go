// Package assess tells how much of a Dgraph would work on Kumigraph, and why the rest would not. It only reads.
package assess

import (
	"context"
	"io"
	"slices"
)

// Level is how much a finding matters.
type Level int

// The levels, the worst first.
const (
	Blocks Level = iota // Kumigraph does not start with this schema, or cannot replace this Dgraph
	Change              // some requests would fail
	Know                // it works, but not exactly the same
)

// Finding is one cause, with all the places that it concerns.
type Finding struct {
	Level  Level
	Title  string
	Advice string
	Where  []string
}

// Rate is a part of a whole.
type Rate struct{ Good, All int }

// Percent is rounded down: 100 means all.
func (r Rate) Percent() float64 {
	if r.All == 0 {
		return 100
	}
	return float64(r.Good*1000/r.All) / 10
}

// Report is the result.
type Report struct {
	Source   string // the address of Dgraph
	Version  string // of Dgraph
	Schema   Rate   // types and fields
	Requests *Rate  // nil without a file of requests
	Invalid  int    // requests that Dgraph refuses too, not in Requests
	Data     Data
	Findings []*Finding
	Skipped  []string // what could not be checked, and why
}

// add completes the finding that has this title, or makes it.
func (r *Report) add(level Level, title, advice string, where ...string) {
	i := slices.IndexFunc(r.Findings, func(f *Finding) bool { return f.Title == title })
	if i < 0 {
		i = len(r.Findings)
		r.Findings = append(r.Findings, &Finding{Level: level, Title: title, Advice: advice})
	}
	for _, w := range where {
		if !slices.Contains(r.Findings[i].Where, w) {
			r.Findings[i].Where = append(r.Findings[i].Where, w)
		}
	}
}

func (r *Report) skip(what string) { r.Skipped = append(r.Skipped, what) }

// Run reads d, and the samples of the program record if there are some. A schema that is given replaces the one of
// Dgraph. The error is for a Dgraph or a file that cannot be read at all.
func Run(ctx context.Context, d *Dgraph, input string, samples io.Reader) (*Report, error) {
	r := &Report{Source: d.name()}
	if err := r.engine(ctx, d); err != nil {
		return nil, err
	}
	if input == "" {
		var err error
		if input, err = d.schema(ctx); err != nil {
			return nil, err
		}
	}
	if input == "" {
		r.add(Blocks, "This Dgraph has no GraphQL schema", "It is used through DQL, that Kumigraph does not have. The application would first have to use GraphQL.")
		r.skip("**Everything else**: it needs a GraphQL schema.")
		return r, nil
	}
	c := r.schema(input)
	if samples == nil {
		r.skip("**The requests**: no file was given. The program `record` collects them, and `-requests` reads its file.")
	} else if c.server == nil {
		r.skip("**The requests**: they need a schema that loads.")
	} else if err := r.requests(c, samples); err != nil {
		return nil, err
	}
	if c.server != nil {
		r.data(ctx, d, c.server.Store.Model)
	}
	slices.SortStableFunc(r.Findings, func(a, b *Finding) int { return int(a.Level) - int(b.Level) })
	return r, nil
}
