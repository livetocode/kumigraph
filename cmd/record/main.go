// Command record is a relay between an application and Dgraph. It passes everything on unchanged, and keeps samples of
// the GraphQL requests in a file, to replay them later. It never records the headers, nor the answers.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	target := flag.String("target", "http://127.0.0.1:8080", "address of Dgraph, such as DGRAPH_URL")
	addr := flag.String("addr", "127.0.0.1:8099", "address to listen on")
	out := flag.String("out", "requests.jsonl", "file of the samples; an existing one is continued")
	samples := flag.Int("samples", 5, "requests to keep for each shape of query")
	maxFile := flag.Int64("max-file", 500, "MB after which nothing more is recorded")
	flag.Parse()

	u, err := url.Parse(*target)
	if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		log.Fatalf("-target must be an address such as http://127.0.0.1:8080, not %q", *target)
	}
	rec, err := newRecorder(*out, *samples, *maxFile<<20)
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: *addr, Handler: newRelay(u, rec), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		for tick := time.NewTicker(time.Minute); ; {
			select {
			case <-tick.C:
				log.Print(rec.summary())
			case <-ctx.Done():
				return
			}
		}
	}()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		stop() // a second Ctrl-C stops at once
		log.Print("stopping when the current requests are answered")
		wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = srv.Shutdown(wait)
	}()
	log.Printf("relay on http://%s to %s, samples in %s", *addr, u.Redacted(), *out)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-stopped
	if err := rec.close(); err != nil {
		log.Fatal(err)
	}
	fmt.Println(rec.summary())
}
