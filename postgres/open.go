package postgres

import (
	"context"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Open connects to the database.
//
// The JIT compiler of PostgreSQL is off, unless the URL says jit=on: the estimated cost of a query with several relations
// is often high enough to start it, and compiling took 3/4 of the time of such queries, that run in less than 100 ms.
func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	c, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	c.ConnConfig.Tracer = tracer{}
	if !strings.Contains(url, "connect_timeout") && os.Getenv("PGCONNECT_TIMEOUT") == "" {
		c.ConnConfig.ConnectTimeout = 5 * time.Second // after a failover, the old address may never answer
	}
	if _, ok := c.ConnConfig.RuntimeParams["jit"]; !ok {
		// not a startup parameter: PgBouncer refuses the ones that it does not know
		c.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "SET jit = off")
			return err
		}
	}
	return pgxpool.NewWithConfig(ctx, c)
}
