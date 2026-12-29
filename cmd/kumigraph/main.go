// Command kumigraph serves a Dgraph GraphQL schema on PostgreSQL.
package main

import (
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/livetocode/kumigraph/anonymize"
	"github.com/livetocode/kumigraph/assess"
	"github.com/livetocode/kumigraph/identity"
	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/server"
)

func main() {
	schemaFile := flag.String("schema", "", "GraphQL schema of a new database. The database keeps it: later, send another one to /admin/schema")
	db := flag.String("db", "", "PostgreSQL URL, or DATABASE_URL in the environment")
	addr := flag.String("addr", "127.0.0.1:8090", "address to listen on")
	ddl := flag.Bool("ddl", false, "print the DDL and stop")
	load := flag.String("import", "", "create the tables in an empty database, fill them from an RDF export of Dgraph (.rdf.gz), and stop")
	export := flag.String("export", "", "write the database in a new directory of this one, in the format of dgraph export, and stop; a running server goes on. The mutation export of /admin does the same")
	rulesFile := flag.String("anonymize", "", "with -export: leave out or change the values as this file of rules says (YAML); without it: only check the rules against -schema, and stop")
	assessed := flag.String("assess", "", "address of a Dgraph, such as http://localhost:8080: write a report, in Markdown on the standard output, on what would work with Kumigraph and what would not, and stop. It only reads, and needs no PostgreSQL. With -schema, that schema replaces the one of Dgraph")
	requests := flag.String("requests", "", "with -assess: also check the requests of this file, made by the program record")
	secret := flag.String("anonymize-key", "", "or KUMIGRAPH_ANONYMIZE_KEY in the environment: a secret of 32 characters or more, for exports to anonymize that give the same pseudonym to the same value each time; without it, each export has its own pseudonyms")
	keepFrom := flag.String("keep-new-from", "", "or KUMIGRAPH_KEEP_NEW_FROM in the environment; with -import: the PostgreSQL URL of a database that an import made earlier; the nodes that were added to it since are added to the new one. Without -schema, its schema is used")
	exportDir := flag.String("export-dir", "export", "where the mutation export of /admin writes, when it gives no destination")
	follow := flag.Bool("follow-fields", false, "keep the data of a field that moves between a type and its interface, or whose interface has another name; Dgraph leaves it behind, so only once Dgraph is not used any more")
	trigram := flag.Bool("trigram", true, "index the regexp filters (needs the extension pg_trgm)")
	indexes := flag.String("indexes", "all", "all: every index of @search, like Dgraph; useful: only the ones that are worth it for the data, which makes the writes faster. The answers are the same")
	tune := flag.Bool("tune", false, "make the indexes as -indexes says, and stop; a running server goes on")
	token := flag.String("admin-token", "", "token that /admin and /alter want in the header X-Dgraph-AuthToken, or KUMIGRAPH_ADMIN_TOKEN in the environment; with -assess, the one that Dgraph wants")
	whitelist := flag.String("whitelist", "", "addresses and networks that may use /admin and /alter, separated by commas; this machine always may")
	anyAddress := flag.Bool("no-whitelist", false, "administer from any address: only what -admin-token or -auth asks for counts, and one of them is needed")
	authFile := flag.String("auth", "", "file that says who may send requests (YAML): API keys, and tokens of OpenID Connect; see docs/AUTHENTICATION.md. Without it, like Dgraph: only -admin-token and -whitelist, and the rules of @auth")
	recut := flag.Bool("recut", false, "cut again the words of the searches by term and fulltext, after a new version of Kumigraph changed them, and stop")
	timeout := flag.Duration("timeout", time.Minute, "how long a request may last, 0 for no limit")
	poll := flag.Duration("poll-interval", time.Second, "how often the queries of the subscriptions are asked again, if something was written; like poll-interval of Dgraph")
	maxSubscriptions := flag.Int("max-subscriptions", 1000, "how many subscriptions there may be at once, and how many connections for them, 0 for no limit")
	slow := flag.Duration("slow", time.Second, "write the requests that take longer in the log, with their SQL and without their variables, 0 for none")
	maxBody := flag.Int64("max-body", 64, "size of the largest request, in MB, 0 for no limit")
	flag.BoolVar(&x.Config.GraphQLDebug, "graphql-debug", false, "send the errors that would tell somebody about nodes that the rules of @auth hide, like --graphql debug=true of Dgraph; not for production")
	flag.BoolVar(&x.Config.RequireAudience, "require-audience", false, "refuse the tokens that do not say for whom they are (aud), when Dgraph.Authorization gives an Audience; Dgraph accepts them")
	memory := containerMemory()
	maxAnswer := flag.Int64("max-answer", max(16, min(128, memory>>20/16)), "size of the largest answer, in MB, 0 for no limit; all the answers of a moment together may take twice that. By default a 16th of the memory of the container, 128 at most")
	maxNodes := flag.Float64("max-nodes", 1e6, "refuse a query that would give more nodes below one object, as estimated from the sizes of the tables, 0 for no limit")
	start := logs.Flags()
	flag.Parse()
	start()
	// not as defaults of the options: the help shows those, and these are secrets
	for name, value := range map[string]*string{"DATABASE_URL": db, "KUMIGRAPH_ADMIN_TOKEN": token, "KUMIGRAPH_ANONYMIZE_KEY": secret, "KUMIGRAPH_KEEP_NEW_FROM": keepFrom} {
		if *value == "" {
			*value = os.Getenv(name)
		}
	}
	if os.Getenv("GOGC") == "" && os.Getenv("GOMEMLIMIT") == "" {
		// Little memory stays in use between two requests, so the default collects all the time: a quarter of the CPU
		// of this program. Near the limit, it collects as often as needed.
		debug.SetGCPercent(400)
		debug.SetMemoryLimit(min(1<<30, memory/3)) // PostgreSQL may be in the same container
	}

	if *indexes != "all" && *indexes != "useful" {
		logs.Fatal(fmt.Sprintf("-indexes is all or useful, not %s", *indexes))
	}
	if *poll < 10*time.Millisecond {
		logs.Fatal(fmt.Sprintf("-poll-interval is too short: %s", *poll))
	}
	allowed, err := server.ParseAllowed(*whitelist)
	check(err)
	if *anyAddress && *whitelist != "" {
		logs.Fatal("-no-whitelist and -whitelist say the opposite of each other")
	}
	if *anyAddress && *token == "" && *authFile == "" {
		logs.Fatal("-no-whitelist needs -admin-token or -auth, or anybody could change the schema and delete data")
	}
	var auth *identity.Checker
	if *authFile != "" {
		text, err := os.ReadFile(*authFile)
		check(err)
		auth, err = identity.Read(text, *token, os.Getenv)
		check(err)
	}
	var input []byte
	if *schemaFile != "" {
		input, err = os.ReadFile(*schemaFile)
		check(err)
	}
	ctx := context.Background()
	if *requests != "" && *assessed == "" {
		logs.Fatal("-requests needs -assess")
	}
	if *assessed != "" {
		check(assessDgraph(ctx, *assessed, *token, string(input), *requests))
		return
	}
	var old *server.Server
	if *keepFrom != "" {
		if *load == "" {
			logs.Fatal("-keep-new-from needs -import")
		}
		old, err = server.New("")
		check(err)
		old.Store.Pool, err = postgres.Open(ctx, *keepFrom)
		check(err)
		check(old.Refresh(ctx))
		_, text, err := old.Store.Saved(ctx)
		check(err)
		if text == "" {
			logs.Fatal("the database of -keep-new-from has no schema")
		}
		if len(input) == 0 {
			input = []byte(text)
		}
	}
	s, err := server.New(string(input))
	check(err)
	s.Store.Trigram, s.Store.Tuned = *trigram, *indexes == "useful"
	if *ddl {
		tables, indexes := s.Store.DDL()
		for _, i := range indexes {
			tables = append(tables, i.SQL)
		}
		fmt.Println(strings.Join(tables, ";\n") + ";")
		return
	}
	var rules *anonymize.Rules
	if *rulesFile != "" {
		text, err := os.ReadFile(*rulesFile)
		check(err)
		rules, err = anonymize.Read(text)
		check(err)
		rules.Secret = *secret
		if *export == "" {
			if len(input) == 0 {
				logs.Fatal("-anonymize needs -export, or -schema to check the rules")
			}
			_, err = rules.Plan(s.Store.Model)
			check(err)
			slog.Info("the rules cover the schema")
			return
		}
	}
	s.Store.Pool, err = postgres.Open(ctx, *db)
	check(err)
	check(postgres.Ready(ctx, s.Store.Pool, 2*time.Minute)) // less than the startup probe of the chart allows
	if *load != "" {
		importRDF(ctx, s, string(input), *load, old)
		return
	}
	if *export != "" {
		start := time.Now()
		name, r, err := s.Export(ctx, *export, "rdf", rules)
		check(err)
		slog.Info("export done: " + server.Describe(name, r, start))
		return
	}
	if *recut || *tune {
		check(s.Refresh(ctx))
	}
	if *recut {
		n, err := s.Store.Recut(ctx)
		slog.Info("cut again", "rows", n)
		check(err)
		return
	}
	if *tune {
		t, err := s.Store.Tune(ctx)
		slog.Info("indexes", "to_create", len(t.Create), "to_drop", len(t.Drop))
		check(err)
		return
	}
	s.Timeout, s.MaxBody, s.Slow, s.Follow = *timeout, *maxBody<<20, *slow, *follow
	s.PollInterval, s.MaxSubscriptions = *poll, *maxSubscriptions
	s.Store.Limits = postgres.Limits{Answer: *maxAnswer << 20, Answers: 2 * *maxAnswer << 20, Nodes: *maxNodes}
	if s.Auth = auth; auth != nil {
		for _, err := range auth.Warm(ctx) {
			slog.Error(err.Error()) // the rest works, and the provider may come back
		}
	}
	check(s.Start(ctx))
	check(s.Store.ReadSizes(ctx))
	admin, err := server.NewAdmin(s)
	check(err)
	admin.Token, admin.Allowed, admin.AnyAddress, admin.ExportDir = *token, allowed, *anyAddress, *exportDir
	admin.AnonymizeKey = *secret
	// a client that sends nothing, or does not read its answer, must not hold a connection for ever
	h := &http.Server{Addr: *addr, Handler: admin.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, IdleTimeout: 5 * time.Minute}
	if *timeout > 0 {
		h.WriteTimeout = *timeout + 2*time.Minute
	}
	signals, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	go s.Watch(signals)
	stopped := make(chan struct{})
	go func() {
		<-signals.Done()
		slog.Info("stopping, once the requests in progress are answered")
		end, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		_ = h.Shutdown(end)
		close(stopped)
	}()
	slog.Info("listening", "address", "http://"+*addr+"/graphql", "version", server.Version)
	if err := h.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		check(err)
	}
	<-stopped
	s.Close()
	s.Store.Pool.Close()
}

// containerMemory is the limit of the memory of the container (cgroup v2), or a lot without one.
func containerMemory() int64 {
	b, _ := os.ReadFile("/sys/fs/cgroup/memory.max")
	if n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64); err == nil && n > 0 {
		return n
	}
	return 64 << 30
}

func assessDgraph(ctx context.Context, address, token, input, requests string) error {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("-assess must be an address such as http://localhost:8080")
	}
	var samples io.Reader
	if requests != "" {
		f, err := os.Open(requests)
		if err != nil {
			return err
		}
		defer f.Close()
		samples = f
	}
	r, err := assess.Run(ctx, &assess.Dgraph{URL: u, Token: token}, input, samples)
	if err != nil {
		return err
	}
	return r.Markdown(os.Stdout, server.Version, time.Now())
}

func importRDF(ctx context.Context, s *server.Server, input, name string, old *server.Server) {
	if input == "" {
		logs.Fatal("an import needs -schema")
	}
	file, err := os.Open(name)
	check(err)
	defer file.Close()
	in, err := gzip.NewReader(file)
	check(err)
	start := time.Now()
	step := func(what string, fields ...any) {
		slog.Info("import: "+what, append(fields, "duration", logs.Seconds(time.Since(start)))...)
	}
	check(s.Store.CreateTables(ctx))
	step("reading; it usually needs 1.3 times the size of the uncompressed file in memory")
	var from *postgres.Store
	if old != nil {
		from = old.Store
	}
	r, err := s.Store.Load(ctx, in, from)
	if r != nil {
		nodes := 0
		for _, n := range r.Nodes {
			nodes += n
		}
		step("read", "triples", r.Triples, "nodes", nodes, "types", len(r.Nodes), "kept", r.Kept)
		notes := make([]string, 0, len(r.Notes))
		for n := range r.Notes {
			notes = append(notes, n)
		}
		sort.Strings(notes)
		for _, n := range notes {
			slog.Warn("import: "+n, "count", r.Notes[n])
		}
	}
	check(err)
	step("copied, now the indexes")
	check(s.Store.CreateIndexes(ctx))
	check(s.Store.Adopt(ctx, input))
	step("done")
}

func check(err error) {
	if err != nil {
		logs.Fatal(err.Error())
	}
}
