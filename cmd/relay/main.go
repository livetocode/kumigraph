// Command relay stands between an application and two databases, Dgraph and Kumigraph. One answers, both get the writes,
// and either can become the active one. It is made to check a migration, and to come back without losing anything.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/livetocode/kumigraph/internal/logs"
	"github.com/livetocode/kumigraph/relay"
	"github.com/livetocode/kumigraph/server"
)

func main() {
	dgraph := flag.String("dgraph", "http://127.0.0.1:8080", "address of Dgraph")
	kumigraph := flag.String("kumigraph", "http://127.0.0.1:8090", "address of Kumigraph")
	active := flag.String("active", "dgraph", "the one that answers at first, dgraph or kumigraph; later POST /relay/switch?to=... changes it, and the file remembers it")
	addr := flag.String("addr", "127.0.0.1:8099", "address to listen on")
	file := flag.String("file", "relay.db", "the writes that the other database does not have yet; keep it on a disk that lasts")
	compare := flag.Bool("compare", true, "send the queries to the other database too, and read the nodes again after each write")
	workers := flag.Int("workers", 8, "writes at once on the other database")
	timeout := flag.Duration("timeout", 2*time.Minute, "how long a database may take to answer")
	maxBody := flag.Int64("max-body", 64, "size of the largest request, in MB")
	token := flag.String("admin-token", "", "token of the administration of both databases, that /relay/... wants too, in the header X-Dgraph-AuthToken, or KUMIGRAPH_ADMIN_TOKEN in the environment")
	whitelist := flag.String("whitelist", "", "addresses and networks that may use /relay/..., separated by commas; this machine always may")
	start := logs.Flags()
	flag.Parse()
	start()
	if *token == "" { // not as the default of the option: the help shows it
		*token = os.Getenv("KUMIGRAPH_ADMIN_TOKEN")
	}

	bases := map[string]*url.URL{}
	for name, text := range map[string]string{"dgraph": *dgraph, "kumigraph": *kumigraph} {
		u, err := url.Parse(text)
		if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			logs.Fatal(fmt.Sprintf("-%s must be an address such as http://127.0.0.1:8080, not %q", name, text))
		}
		bases[name] = u
	}
	allowed, err := server.ParseAllowed(*whitelist)
	if err != nil {
		logs.Fatal(err.Error())
	}
	r, err := relay.Open(relay.Config{Bases: bases, Active: *active, File: *file, Guard: server.Guard{Token: *token, Allowed: allowed},
		AdminToken: *token, MaxBody: *maxBody << 20, Timeout: *timeout, Compare: *compare, Workers: *workers})
	if err != nil {
		logs.Fatal(err.Error())
	}
	// a client that sends nothing, or does not read its answer, must not hold a connection for ever
	srv := &http.Server{Addr: *addr, Handler: logs.Named(r), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 2 * time.Minute, IdleTimeout: 5 * time.Minute,
		WriteTimeout: 2**timeout + 2*time.Minute} // a write may wait for the one before it
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		stop() // a second Ctrl-C stops at once
		slog.Info("stopping when the current requests are answered")
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = srv.Shutdown(wait)
	}()
	slog.Info("relay listening", "address", "http://"+*addr, "state", "/relay/status", "version", server.Version)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		logs.Fatal(err.Error())
	}
	<-stopped
	if err := r.Close(); err != nil {
		logs.Fatal(err.Error())
	}
}
