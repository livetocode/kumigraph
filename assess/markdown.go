package assess

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

const (
	mostPlaces = 20
	mostTypes  = 15
)

// Overall is the lowest of the rates.
func (r *Report) Overall() float64 {
	p := r.Schema.Percent()
	if r.Requests != nil {
		p = min(p, r.Requests.Percent())
	}
	return p
}

func (r *Report) level(l Level) (out []*Finding) {
	for _, f := range r.Findings {
		if f.Level == l {
			out = append(out, f)
		}
	}
	return out
}

func (r *Report) verdict() string {
	blocks, change := len(r.level(Blocks)), len(r.level(Change))
	switch {
	case blocks > 0:
		return fmt.Sprintf("**Not as it is.** %s to solve first.", things(blocks, "obstacle"))
	case change > 0:
		return fmt.Sprintf("**Yes, after some changes.** Kumigraph accepts the schema, but %s would make requests fail.", things(change, "cause"))
	case r.Requests == nil:
		return "**The schema fits.** The requests of the application are still to be checked."
	}
	return "**Yes.** Kumigraph accepts the schema and all the requests that were given."
}

// Markdown writes the report. version is the one of Kumigraph.
func (r *Report) Markdown(out io.Writer, version string, now time.Time) error {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	w("# Can Kumigraph replace this Dgraph?\n\n%s\n", r.verdict())
	if r.Schema.All > 0 {
		w("**Compatibility: %.1f %%**%s\n", r.Overall(), map[bool]string{true: ", the lowest of the rates below.", false: " of the schema."}[r.Requests != nil])
		w("| | Accepted | Total | Rate |\n|---|---:|---:|---:|")
		row := func(what string, c Rate) {
			w("| %s | %s | %s | %.1f %% |", what, thousands(c.Good), thousands(c.All), c.Percent())
		}
		row("Types and fields of the schema", r.Schema)
		if r.Requests != nil {
			row("Samples of requests", *r.Requests)
		}
		w("")
	}
	if r.Invalid > 0 {
		w("%s not counted: the schema does not allow them, so Dgraph refuses them too.\n", things(r.Invalid, "sample"))
	}
	w("Dgraph %s at %s, Kumigraph %s, %s. Nothing was written to Dgraph.\n", r.Version, r.Source, version, now.Format(time.DateOnly))
	for _, s := range []struct {
		level Level
		title string
	}{
		{Blocks, "What blocks"},
		{Change, "What to change"},
		{Know, "What to know"},
	} {
		found := r.level(s.level)
		if len(found) > 0 {
			w("## %s\n", s.title)
		}
		for _, f := range found {
			w("### %s\n\n%s\n", f.Title, f.Advice)
			if n := len(f.Where); n > 0 {
				more := ""
				if n > mostPlaces {
					more = fmt.Sprintf(", and %s more", thousands(n-mostPlaces))
				}
				w("%s: %s%s\n", things(n, "place"), strings.Join(f.Where[:min(n, mostPlaces)], ", "), more)
			}
		}
	}
	if len(r.Data.Types) > 0 {
		w("## The data\n")
		size := ""
		if r.Data.Bytes > 0 {
			size = fmt.Sprintf(", %s MB on the disk of Dgraph", thousands(int(r.Data.Bytes>>20)))
		}
		w("%s nodes of %s%s.\n", thousands(r.Data.Nodes), things(len(r.Data.Types), "type"), size)
		w("| Type | Nodes |\n|---|---:|")
		rest := 0
		for i, c := range r.Data.Types {
			if i < mostTypes {
				w("| %s | %s |", c.Name, thousands(c.Nodes))
			} else {
				rest += c.Nodes
			}
		}
		if rest > 0 {
			w("| %s | %s |", things(len(r.Data.Types)-mostTypes, "other type"), thousands(rest))
		}
		w("")
	}
	w("## What this report does not say\n")
	for _, s := range r.Skipped {
		w("- %s", s)
	}
	w(`- **DQL**: Dgraph does not tell who uses it. The samples of ` + "`record`" + ` show the calls over HTTP. A client that uses gRPC (port 9080) is not seen: look for it in the code.
- **The answers**: an accepted request was not run. Only a copy of the data, then the relay, compare them.
- **The quality of the data**: links that exist on one side only, or two nodes with the same ` + "`@id`" + `. The import lists them.
- **The speed**: measure it on a copy.

## Next

Follow [the migration guide](https://github.com/livetocode/kumigraph/blob/main/docs/MIGRATION.md): try a copy, then run both databases behind the relay. Each step has a way back.`)
	_, err := io.WriteString(out, b.String())
	return err
}

func things(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return thousands(n) + " " + what
}

func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
