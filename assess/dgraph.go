package assess

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/livetocode/kumigraph/model"
)

// Dgraph is the one to assess. Token is for a Dgraph that wants one for /admin.
type Dgraph struct {
	URL   *url.URL
	Token string
}

// Data is what the database holds.
type Data struct {
	Bytes  int64
	Nodes  int     // of the types of the schema
	Types  []Count // of the schema, the largest first
	Others []Count // the types that the schema does not have
	Left   []Count // the predicates that the schema does not have
}

// Count is a number of nodes.
type Count struct {
	Name  string
	Nodes int
}

func (d *Dgraph) name() string { return d.URL.Redacted() }

const maxAnswer = 256 << 20

func (d *Dgraph) call(ctx context.Context, path, contentType, body string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	method := http.MethodGet
	if body != "" {
		method = http.MethodPost
	}
	u, err := d.URL.Parse(strings.TrimSuffix(d.URL.Path, "/") + path)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentType)
	if d.Token != "" {
		req.Header.Set("X-Dgraph-AuthToken", d.Token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answers %s: %.300s", path, resp.Status, bytes.TrimSpace(b))
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("%s does not answer like Dgraph: %w", path, err)
	}
	return nil
}

type failures []struct{ Message string }

func (f failures) err(path string) error {
	if len(f) == 0 {
		return nil
	}
	return fmt.Errorf("%s: %s", path, f[0].Message)
}

func (d *Dgraph) schema(ctx context.Context) (string, error) {
	var a struct {
		Errors failures
		Data   struct{ GetGQLSchema *struct{ Schema string } }
	}
	err := d.call(ctx, "/admin", "application/json", `{"query":"{ getGQLSchema { schema } }"}`, &a)
	if err == nil {
		err = a.Errors.err("/admin")
	}
	if err != nil {
		return "", fmt.Errorf("the schema cannot be read, give it with -schema: %w", err)
	}
	if a.Data.GetGQLSchema == nil {
		return "", nil
	}
	return a.Data.GetGQLSchema.Schema, nil
}

// dql runs a query that cannot write, and may read a replica that is a little late.
func (d *Dgraph) dql(ctx context.Context, query string, out any) error {
	var a struct {
		Errors failures
		Data   json.RawMessage
	}
	if err := d.call(ctx, "/query?ro=true&be=true", "application/dql", query, &a); err != nil {
		return err
	}
	if err := a.Errors.err("/query"); err != nil {
		return err
	}
	return json.Unmarshal(a.Data, out)
}

// engine looks at what Dgraph has besides GraphQL.
func (r *Report) engine(ctx context.Context, d *Dgraph) error {
	var health []struct {
		Version  string
		Features []string `json:"ee_features"`
	}
	if err := d.call(ctx, "/health", "", "", &health); err != nil {
		return fmt.Errorf("Dgraph cannot be read: %w", err)
	}
	for _, h := range health {
		r.Version = h.Version
		for _, f := range h.Features {
			switch f {
			case "acl":
				r.add(Blocks, "The ACL of Dgraph is on", "Kumigraph has no users and groups of its own. Use `@auth` with the tokens of your identity provider, and keep the server on a private network.")
			case "audit":
				r.add(Know, "The audit log of Dgraph is on", "Kumigraph has no audit log: pgAudit, or the logs of a gateway in front, may do it.")
			}
		}
	}
	var state struct {
		MaxNsID json.Number
		Groups  map[string]struct {
			Tablets map[string]struct{ OnDiskBytes json.Number }
		}
	}
	if err := d.call(ctx, "/state", "", "", &state); err != nil {
		r.skip("**The tenants and the size**: " + err.Error())
		return nil //nolint:nilerr // it is in the report
	}
	if n, _ := state.MaxNsID.Int64(); n > 0 { // a missing number is 0
		r.add(Blocks, "There are several tenants", "Kumigraph has none: give each its own server and its own database.")
	}
	for _, g := range state.Groups {
		for _, t := range g.Tablets {
			n, _ := t.OnDiskBytes.Int64() // idem
			r.Data.Bytes += n
		}
	}
	if len(state.Groups) > 1 {
		r.add(Know, "The data is on several groups of servers", "Kumigraph puts everything in one PostgreSQL: check that one machine is enough, with a copy and your real load.")
	}
	return nil
}

// data counts the nodes, and finds what the import would leave out.
func (r *Report) data(ctx context.Context, d *Dgraph, m *model.Model) {
	fail := func(err error) { r.skip("**The data**: " + err.Error()) }
	var s struct {
		Schema []struct{ Predicate string }
		Types  []struct{ Name string }
	}
	if err := d.dql(ctx, "schema {}", &s); err != nil {
		fail(err)
		return
	}
	known, stored := map[string]bool{}, map[string]bool{}
	var types, others, left []string
	for _, name := range m.Names {
		t := m.Types[name]
		if !t.Union {
			known[t.DgraphName] = true
		}
		if !t.Interface {
			types = append(types, t.DgraphName)
		}
		for _, f := range t.Fields {
			p, _, _ := strings.Cut(strings.TrimPrefix(f.Predicate, "~"), "@")
			stored[p] = true
		}
	}
	for _, t := range s.Types {
		if !known[t.Name] && !strings.HasPrefix(t.Name, "dgraph.") {
			others = append(others, t.Name)
		}
	}
	for _, p := range s.Schema {
		if !stored[p.Predicate] && !strings.HasPrefix(p.Predicate, "dgraph.") {
			left = append(left, p.Predicate)
		}
	}
	var err error
	if r.Data.Types, err = d.count(ctx, "type", types); err != nil {
		fail(err)
		return
	}
	for _, c := range r.Data.Types {
		r.Data.Nodes += c.Nodes
	}
	if r.Data.Others, err = d.count(ctx, "type", others); err != nil {
		fail(err)
		return
	}
	if r.Data.Left, err = d.count(ctx, "has", left); err != nil {
		fail(err)
		return
	}
	const advice = "GraphQL does not show it in Dgraph either: it comes from an older schema, or from DQL. " +
		"The import leaves it out, and says so. If something still uses it, add it to the schema first."
	where := func(counts []Count) (out []string) {
		for _, c := range counts {
			out = append(out, c.Name+" ("+things(c.Nodes, "node")+")")
		}
		return out
	}
	if l := where(r.Data.Others); l != nil {
		r.add(Know, "Data of types that the GraphQL schema does not have", advice, l...)
	}
	if l := where(r.Data.Left); l != nil {
		r.add(Know, "Data of predicates that the GraphQL schema does not have", advice, l...)
	}
}

// count gives the number of nodes for each name that has some, the largest first. function is type or has.
func (d *Dgraph) count(ctx context.Context, function string, names []string) (out []Count, err error) {
	for part := range slices.Chunk(names, 25) {
		var q strings.Builder
		q.WriteString("{")
		for i, n := range part {
			fmt.Fprintf(&q, " c%d(func: %s(<%s>)) { count(uid) }", i, function, n)
		}
		q.WriteString(" }")
		var a map[string][]struct{ Count int }
		if err := d.dql(ctx, q.String(), &a); err != nil {
			return nil, err
		}
		for i, n := range part {
			if c := a["c"+strconv.Itoa(i)]; len(c) > 0 && c[0].Count > 0 {
				out = append(out, Count{n, c[0].Count})
			}
		}
	}
	slices.SortStableFunc(out, func(a, b Count) int { return cmp.Compare(b.Nodes, a.Nodes) })
	return out, nil
}
