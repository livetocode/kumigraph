package postgres

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// publicFirst keeps the tables of the types in the schema public. By default PostgreSQL looks first in the schema that has
// the name of the user: with a user kumigraph, a type named task would meet the table kumigraph.task. The rest of the path
// stays, for the extensions that are installed elsewhere.
const publicFirst = `SELECT set_config('search_path', concat_ws(', ', 'public', nullif(current_setting('search_path'), '')), false)
WHERE current_setting('search_path') !~ '^public\M'`

// Open connects to the database.
//
// The JIT compiler of PostgreSQL is off, unless the URL says jit=on: the estimated cost of a query with several relations
// is often high enough to start it, and compiling took 3/4 of the time of such queries, that run in less than 100 ms.
//
// The time zone is always UTC: PostgreSQL writes the dates of the JSON in the zone of the session, which is the one of its
// configuration otherwise.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	c, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	c.ConnConfig.Tracer = tracer{}
	if !strings.Contains(url, "connect_timeout") && os.Getenv("PGCONNECT_TIMEOUT") == "" {
		c.ConnConfig.ConnectTimeout = 5 * time.Second // after a failover, the old address may never answer
	}
	_, jit := c.ConnConfig.RuntimeParams["jit"]
	// not startup parameters: PgBouncer refuses the ones that it does not know
	c.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, publicFirst); err != nil {
			return err
		}
		if _, err := conn.Exec(ctx, "SET TimeZone = 'UTC'"); err != nil || jit {
			return err
		}
		_, err := conn.Exec(ctx, "SET jit = off")
		return err
	}
	return pgxpool.NewWithConfig(ctx, c)
}

// Ready waits until PostgreSQL answers, for the time of a failover or of a network that is not there yet, as in a new pod.
// A program that stops instead is started again later and later by Kubernetes. A refusal, such as a wrong password, does
// not go away by itself: it is returned at once.
func Ready(ctx context.Context, pool *pgxpool.Pool, most time.Duration) error {
	end := time.Now().Add(most)
	for wait := 100 * time.Millisecond; ; wait = min(2*wait, 5*time.Second) {
		err := pool.Ping(ctx)
		if err == nil || ctx.Err() != nil || time.Now().Add(wait).After(end) {
			return err
		}
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			if !stops(pg) && pg.Code != "53300" { // too many connections: the server that this one replaces has some
				return err
			}
		} else if !unreachable(err) {
			return err
		}
		slog.WarnContext(ctx, "waiting for PostgreSQL", "error", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}
