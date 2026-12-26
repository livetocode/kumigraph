package postgres

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Unavailable is a failure of PostgreSQL, and not of the request, which may work later. A client only learns that: the
// reason, which may name the server and its user, is in the log.
type Unavailable struct {
	Reason error
	// MayBeDone: the connection was lost during the commit, so nobody knows whether the mutation is done.
	MayBeDone bool
}

// The relay reads these texts: what says "try again" stays in its queue, and "may be done" is for both databases.
func (e *Unavailable) Error() string {
	code := ""
	var pg *pgconn.PgError
	if errors.As(e.Reason, &pg) {
		code = " (SQLSTATE " + pg.Code + ")"
	}
	switch {
	case e.MayBeDone:
		return "the connection to PostgreSQL was lost at the end of the mutation, which may be done or not" + code
	case errors.Is(e.Reason, context.DeadlineExceeded):
		return "PostgreSQL takes too long, so nothing was done, try again: context deadline exceeded"
	}
	return "PostgreSQL is not available, so nothing was done, try again" + code
}

func (e *Unavailable) Unwrap() error { return e.Reason }

// explained gives the errors of PostgreSQL itself another text. safe says that nothing was written for sure.
func explained(err error, safe bool) error {
	var pg *pgconn.PgError
	isPg := errors.As(err, &pg)
	switch {
	case err == nil:
		return nil
	case !safe && (!isPg || stops(pg)): // another error of the commit is a refusal
		err = &Unavailable{err, true}
	case unreachable(err) || errors.Is(err, context.DeadlineExceeded) || isPg && (stops(pg) || cannot(pg)):
		err = &Unavailable{err, false}
	default:
		return err
	}
	if now, last := time.Now().Unix(), lastLog.Load(); now != last && lastLog.CompareAndSwap(last, now) { // once a second is enough
		slog.Error("PostgreSQL is not available", "error", errors.Unwrap(err))
	}
	return err
}

var lastLog atomic.Int64

// stops recognizes a server that stops, crashed, or starts.
func stops(pg *pgconn.PgError) bool {
	return pg.Code == "57P01" || pg.Code == "57P02" || pg.Code == "57P03" || strings.HasPrefix(pg.Code, "08")
}

// cannot recognizes a server that lacks something, like room on its disk or connections, that has a broken disk, or that
// only reads because another one took over.
func cannot(pg *pgconn.PgError) bool {
	return strings.HasPrefix(pg.Code, "53") || strings.HasPrefix(pg.Code, "58") || pg.Code == "25006"
}

// unreachable recognizes a connection that cannot be made, or that is lost.
func unreachable(err error) bool {
	var connect *pgconn.ConnectError
	return errors.As(err, &connect) || lost(err)
}

func lost(err error) bool {
	var netErr net.Error
	return errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) || errors.As(err, &netErr) || err.Error() == "conn closed"
}
