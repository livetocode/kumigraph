package server

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/pprof"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/livetocode/kumigraph/internal/dashboard"
	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

// Version is the one of this program.
var Version = "dev"

//go:embed admin.graphql
var adminSDL string

// Admin is the administration of a server, on the addresses that Dgraph has.
type Admin struct {
	*Server
	Guard

	// ExportDir is where the exports go, unless the request gives another place.
	ExportDir string
	// AnonymizeKey is the Secret of the rules of an export, if any.
	AnonymizeKey string

	schema    schema.Schema
	started   time.Time
	exporting atomic.Bool // one export at a time for each server
	beat      time.Duration
	openapi   []byte
}

// Guard says who may administer.
type Guard struct {
	// Token, when there is one, must be in the header X-Dgraph-AuthToken.
	Token string
	// Allowed are the addresses that may administer, besides the machine itself.
	Allowed []netip.Prefix
	// AnyAddress stops looking at the addresses: only for a server that asks for a token or for an identity.
	AnyAddress bool
}

// NewAdmin administers s.
func NewAdmin(s *Server) (*Admin, error) {
	api, err := schema.FromString(adminSDL, 0)
	if err != nil {
		return nil, err
	}
	doc, err := openapi()
	return &Admin{Server: s, ExportDir: "export", beat: postgres.TaskBeat, openapi: doc, schema: api, started: time.Now()}, err
}

// ParseAllowed reads a list of addresses and of networks, separated by commas.
func ParseAllowed(list string) (allowed []netip.Prefix, err error) {
	for _, one := range strings.FieldsFunc(list, func(c rune) bool { return c == ',' || c == ' ' }) {
		p, err := netip.ParsePrefix(one)
		if err != nil {
			a, err := netip.ParseAddr(one)
			if err != nil {
				return nil, fmt.Errorf("%q is not an address like 10.0.0.1, nor a network like 10.0.0.0/8", one)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		allowed = append(allowed, p)
	}
	return allowed, nil
}

// Handler serves GraphQL and the administration, and names each request.
func (a *Admin) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/graphql", func(w http.ResponseWriter, r *http.Request) {
		if mode := r.Header.Get(explainHeader); mode != "" {
			id, ok := a.administrator(w, r, http.StatusOK)
			if !ok {
				return
			}
			ctx := admitted(r.Context(), r.RemoteAddr, id)
			audit(ctx, slog.LevelInfo, "explain", nil, "mode", mode)
			r = r.WithContext(context.WithValue(ctx, explainKey{}, mode))
		}
		a.ServeHTTP(w, r)
	})
	metrics := promhttp.HandlerFor(a.metrics.registry, promhttp.HandlerOpts{})
	mux.Handle("/metrics", metrics)
	mux.Handle("/debug/prometheus_metrics", metrics) // the address that Dgraph has
	mux.Handle("/debug/pprof/", a.guarded(audited(pprof.Index)))
	mux.Handle("/debug/pprof/profile", a.guarded(audited(pprof.Profile)))
	mux.Handle("/debug/pprof/trace", a.guarded(audited(pprof.Trace)))
	mux.HandleFunc("/health", a.health)
	mux.HandleFunc("/dashboard", dashboard.ServeHTTP)
	mux.HandleFunc("/whoami", a.whoami)
	mux.HandleFunc("/openapi.json", a.describe)
	mux.HandleFunc("/state", a.state)
	mux.HandleFunc("/probe/graphql", a.probe)
	mux.Handle("/admin", a.guarded(a.graphql))
	mux.Handle("/admin/schema", a.guarded(a.postSchema))
	mux.HandleFunc("/admin/export", a.download)
	mux.HandleFunc("/admin/schema/validate", a.validate)
	mux.Handle("/alter", a.guarded(a.alter))
	for _, path := range []string{"/query", "/mutate", "/mutate/", "/commit"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			status(w, http.StatusNotImplemented, "ErrorInvalidRequest", "DQL is not supported by Kumigraph: use /graphql")
		})
	}
	return logs.Named(mux)
}

// status writes an answer that is not GraphQL, like Dgraph does.
func status(w http.ResponseWriter, code int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	write(w, map[string]any{"errors": []any{map[string]any{"message": message, "extensions": map[string]any{"code": kind}}}})
}

func success(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	write(w, map[string]any{"data": map[string]any{"code": "Success", "message": "Done"}})
}

// write ignores the errors: the client is gone.
func write(w io.Writer, v any) { _ = json.NewEncoder(w).Encode(v) }

func (a *Admin) cors(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", x.AccessControlAllowedHeaders)
	h.Set("Access-Control-Allow-Credentials", "true")
	a.allowCredentials(h)
}

// Refuses returns why a request may not administer, or nil.
func (a *Guard) Refuses(r *http.Request) error {
	if a.Token != "" && subtle.ConstantTimeCompare([]byte(a.Token), []byte(r.Header.Get("X-Dgraph-AuthToken"))) != 1 {
		//nolint:staticcheck // the words of Dgraph
		return errors.New("Invalid X-Dgraph-AuthToken")
	}
	return a.refusesAddress(r)
}

func (a *Guard) refusesAddress(r *http.Request) error {
	if a.AnyAddress {
		return nil
	}
	from, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return errors.New("unable to find source ip")
	}
	ip := from.Addr().Unmap()
	if ip.IsLoopback() || slices.ContainsFunc(a.Allowed, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		return nil
	}
	return fmt.Errorf("unauthorized ip address: %s", ip)
}

func (a *Admin) guarded(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.cors(w)
		if r.Method == http.MethodOptions {
			return
		}
		if id, ok := a.administrator(w, r, http.StatusOK); ok { // 200, like Dgraph: its clients read the errors
			next(w, r.WithContext(admitted(r.Context(), r.RemoteAddr, id)))
		}
	})
}

func (a *Admin) body(w http.ResponseWriter, r *http.Request) (string, bool) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		status(w, http.StatusBadRequest, "ErrorInvalidMethod", "Invalid method")
		return "", false
	}
	in := io.Reader(r.Body)
	if a.MaxBody > 0 {
		in = &limited{in, a.MaxBody, a.MaxBody}
	}
	b, err := io.ReadAll(in)
	if err != nil {
		status(w, http.StatusBadRequest, "ErrorInvalidRequest", err.Error())
		return "", false
	}
	return string(b), true
}

func (a *Admin) postSchema(w http.ResponseWriter, r *http.Request) {
	input, ok := a.body(w, r)
	if !ok {
		return
	}
	err := a.Update(r.Context(), input)
	audit(r.Context(), slog.LevelInfo, "updateGQLSchema", err)
	if err != nil {
		status(w, http.StatusOK, "Error", "resolving updateGQLSchema failed because "+err.Error())
		return
	}
	success(w)
}

func (a *Admin) validate(w http.ResponseWriter, r *http.Request) {
	if a.Auth != nil { // in Dgraph it is open
		if _, ok := a.administrator(w, r, http.StatusOK); !ok {
			return
		}
	}
	input, ok := a.body(w, r)
	if !ok {
		return
	}
	if _, err := compile(input); err != nil {
		status(w, http.StatusBadRequest, "ErrorInvalidRequest", err.Error())
		return
	}
	status(w, http.StatusOK, "success", "Schema is valid")
}

func (a *Admin) alter(w http.ResponseWriter, r *http.Request) {
	body, ok := a.body(w, r)
	if !ok {
		return
	}
	var op struct {
		DropAttr  string `json:"drop_attr"`
		DropAttr2 string `json:"dropAttr"`
	}
	d := json.NewDecoder(strings.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(&op); err != nil || op.DropAttr+op.DropAttr2 == "" {
		err = errors.New(`Kumigraph only accepts {"drop_attr": "Type.field"} here: send a GraphQL schema to /admin/schema`) //nolint:staticcheck // a name
		audit(r.Context(), slog.LevelInfo, "alter", err)
		status(w, http.StatusOK, "Error", err.Error())
		return
	}
	pred := op.DropAttr + op.DropAttr2
	a.mu.RLock()
	err := a.Store.DropPredicate(r.Context(), pred)
	a.mu.RUnlock()
	audit(r.Context(), slog.LevelInfo, "drop_attr", err, "predicate", pred)
	if err != nil {
		status(w, http.StatusOK, "Error", err.Error())
		return
	}
	success(w)
}

func (a *Admin) probe(w http.ResponseWriter, _ *http.Request) {
	a.cors(w)
	a.mu.RLock()
	version := a.Store.Version
	a.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	write(w, map[string]any{"status": "up", "schemaUpdateCounter": version})
}

func (a *Admin) nodes() []any {
	n := map[string]any{"instance": "alpha", "address": "localhost", "status": "healthy", "group": "1", "version": "kumigraph " + Version,
		"uptime": int64(time.Since(a.started).Seconds()), "lastEcho": time.Now().Unix()}
	if left := a.building.indexing(); len(left) > 0 {
		n["ongoing"], n["indexing"] = []any{"opIndexing"}, toAny(left)
	}
	return []any{n}
}

func toAny(l []string) (out []any) {
	for _, s := range l {
		out = append(out, s)
	}
	return out
}

// health answers when the server can answer requests. ?live only asks whether the program runs: starting it again would
// not bring PostgreSQL back.
func (a *Admin) health(w http.ResponseWriter, r *http.Request) {
	a.cors(w)
	if _, live := r.URL.Query()["live"]; !live {
		ctx, stop := context.WithTimeout(r.Context(), 5*time.Second)
		defer stop()
		if err := a.Store.Pool.Ping(ctx); err != nil {
			slog.ErrorContext(r.Context(), "PostgreSQL does not answer", "error", err)
			http.Error(w, "PostgreSQL does not answer", http.StatusServiceUnavailable)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	write(w, a.nodes())
}

// cluster describes the contents like the state of a cluster of Dgraph with one node. The numbers of 64 bits are texts.
func (a *Admin) cluster(ctx context.Context) (map[string]any, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	c, err := a.Store.Contents(ctx)
	if err != nil {
		return nil, err
	}
	tablets := map[string]any{}
	for pred, n := range c.Bytes {
		name := "0-" + pred
		tablets[name] = map[string]any{"groupId": 1, "predicate": name, "force": false, "onDiskBytes": strconv.FormatInt(n, 10),
			"remove": false, "readOnly": false, "moveTs": "0", "uncompressedBytes": strconv.FormatInt(n, 10), "space": n}
	}
	member := func(group int) map[string]any {
		return map[string]any{"1": map[string]any{"id": "1", "groupId": group, "addr": "localhost", "leader": true, "amDead": false,
			"lastUpdate": strconv.FormatInt(a.started.Unix(), 10), "learner": false, "clusterInfoOnly": false, "forceGroupId": false}}
	}
	return map[string]any{"counter": strconv.FormatInt(a.Store.Version, 10), "maxUID": strconv.FormatInt(c.MaxUID, 10), "maxTxnTs": "0",
		"maxNsID": "0", "maxRaftId": "1", "removed": []any{}, "cid": "kumigraph", "zeros": member(0),
		"groups": map[string]any{"1": map[string]any{"members": member(1), "tablets": tablets, "snapshotTs": "0", "checksum": "0", "checkpointTs": "0"}}}, nil
}

func (a *Admin) state(w http.ResponseWriter, r *http.Request) {
	a.cors(w)
	c, err := a.cluster(r.Context())
	if err != nil {
		status(w, http.StatusOK, "Error", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	write(w, c)
}

// graphql serves /admin.
func (a *Admin) graphql(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	send(w, r, a.respond(r, a.administer))
}

func (a *Admin) administer(ctx context.Context, req *schema.Request) *schema.Response {
	if TooDeep(req.Query) {
		return schema.ErrorResponse(errors.New("the query has more than 500 levels"))
	}
	op, err := a.schema.Operation(req)
	if err != nil {
		return schema.ErrorResponse(err)
	}
	resp := &schema.Response{}
	add := func(f schema.Field, v any, err error) {
		if err != nil {
			resp.WithError(x.GqlErrorf("resolving %s failed because %s", f.Name(), err).WithLocations(f.Location()).WithPath([]any{f.ResponseName()}))
			v = nil
		}
		if v, err = plainJSON(v); err != nil {
			resp.WithError(err)
		}
		data, errs := schema.CompleteObject(nil, []schema.Field{f}, map[string]any{f.RemoteResponseName(): v})
		if len(errs) > 0 {
			resp.WithError(errs)
		}
		resp.AddData(data)
	}
	for _, m := range op.Mutations() {
		in, _ := m.ArgValue(schema.InputArgName).(map[string]any)
		switch m.Name() {
		case "updateGQLSchema":
		case "export":
			v, err := a.startExport(ctx, in)
			_, anonymized := in["anonymizeRules"]
			fields := []any{"anonymized", anonymized}
			if started, ok := v.(map[string]any); ok {
				fields = append(fields, "task", started["taskId"])
			}
			audit(ctx, slog.LevelInfo, "export", err, fields...)
			add(m, v, err)
			continue
		default:
			add(m, "Mutation", nil)
			continue
		}
		set, _ := in["set"].(map[string]any)
		input, _ := set["schema"].(string)
		err := a.Update(ctx, input)
		audit(ctx, slog.LevelInfo, "updateGQLSchema", err)
		add(m, map[string]any{"gqlSchema": a.current()}, err)
	}
	for _, q := range op.Queries() {
		audit(ctx, slog.LevelDebug, q.Name(), nil)
		switch {
		case q.Skip() || !q.Include():
		case q.QueryType() == schema.SchemaQuery:
			data, err := schema.Introspect(q)
			if err != nil {
				add(q, nil, err)
				continue
			}
			resp.AddData(data)
		case q.Name() == "getGQLSchema":
			add(q, a.current(), nil)
		case q.Name() == "task":
			in, _ := q.ArgValue(schema.InputArgName).(map[string]any)
			id, _ := in["id"].(string)
			v, err := a.task(ctx, id)
			add(q, v, err)
		case q.Name() == "health":
			add(q, a.nodes(), nil)
		case q.Name() == "state":
			c, err := a.cluster(ctx)
			if err == nil {
				c = lists(c)
			}
			add(q, c, err)
		}
	}
	return resp
}

// plainJSON gives v the types that CompleteObject knows.
func plainJSON(v any) (out any, err error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return out, schema.Unmarshal(b, &out)
}

// current is the schema, as a GQLSchema, or nil.
func (a *Admin) current() any {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.Schema == nil {
		return nil
	}
	return map[string]any{"id": fmt.Sprintf("%#x", max(a.Store.Version, 1)), "schema": a.input, "generatedSchema": a.api()}
}

// lists turns the maps of a state into lists: GraphQL has no maps.
func lists(c map[string]any) map[string]any {
	values := func(m any) (out []any) {
		all := m.(map[string]any)
		for _, k := range slices.Sorted(maps.Keys(all)) {
			out = append(out, all[k])
		}
		return out
	}
	c["zeros"], c["namespaces"] = values(c["zeros"]), []any{0}
	groups := values(c["groups"])
	for _, g := range groups {
		g := g.(map[string]any)
		g["id"], g["members"], g["tablets"] = 1, values(g["members"]), values(g["tablets"])
	}
	c["groups"] = groups
	numbers(c)
	return c
}

// numbers turns the texts of the numbers of 64 bits into numbers.
func numbers(v any) {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if text, ok := e.(string); ok {
				if _, err := strconv.ParseUint(text, 10, 64); err == nil {
					v[k] = json.Number(text)
				}
			}
			numbers(e)
		}
	case []any:
		for _, e := range v {
			numbers(e)
		}
	}
}
