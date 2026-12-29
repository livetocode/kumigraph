package server

import (
	"context"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/postgres"
)

// A server that starts before PostgreSQL can be reached waits for it, but not for a refusal.
func TestStartWaitsForPostgreSQL(t *testing.T) {
	real, err := url.Parse(testdb.New(t))
	if err != nil {
		t.Fatal(err)
	}
	// a free address where nothing listens yet
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	ready := func(host, path string, most time.Duration) (time.Duration, error) {
		u := *real
		u.Host, u.Path = host, path
		pool, err := postgres.Open(t.Context(), u.String())
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		start := time.Now()
		err = postgres.Ready(t.Context(), pool, most)
		return time.Since(start), err
	}

	if took, err := ready(address, real.Path, 500*time.Millisecond); err == nil || took > 5*time.Second {
		t.Errorf("nothing listens: %v after %s", err, took)
	}
	if took, err := ready(real.Host, "/nothing_here", time.Minute); err == nil || !strings.Contains(err.Error(), "3D000") || took > 10*time.Second {
		t.Errorf("a database that does not exist: %v after %s", err, took)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go func() {
		time.Sleep(700 * time.Millisecond)
		l, err := new(net.ListenConfig).Listen(ctx, "tcp", address)
		if err != nil {
			t.Error(err)
			return
		}
		context.AfterFunc(ctx, func() { _ = l.Close() })
		for {
			in, err := l.Accept()
			if err != nil {
				return // the end of the test
			}
			out, err := net.Dial("tcp", real.Host)
			if err != nil {
				t.Error(err)
				return
			}
			go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
			go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
		}
	}()
	if took, err := ready(address, real.Path, 30*time.Second); err != nil || took < 500*time.Millisecond {
		t.Errorf("PostgreSQL that comes later: %v after %s", err, took)
	}
}
