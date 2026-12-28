// Package logs prepares the log of the programs: one line for each event, with fields, on the standard error.
package logs

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"time"
)

// Header is where a request says its name, and where the answer repeats it.
const Header = "X-Request-Id"

// Flags adds -log-format and -log-level. Call the result after flag.Parse.
func Flags() (start func()) {
	format := flag.String("log-format", "text", "text, or json for a program that collects the logs")
	level := flag.String("log-level", "info", "the least level to write: debug, info, warn or error. debug adds each request that fails, with its error, which may hold values")
	return func() {
		h, err := Handler(os.Stderr, *format, *level)
		if err != nil {
			Fatal(err.Error())
		}
		slog.SetDefault(slog.New(h))
		slog.SetLogLoggerLevel(slog.LevelError) // the errors of net/http, that uses the package log
	}
}

// Handler writes the log of a program to w.
func Handler(w io.Writer, format, level string) (slog.Handler, error) {
	o := &slog.HandlerOptions{}
	var least slog.Level
	if err := least.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("-log-level is debug, info, warn or error, not %s", level)
	}
	o.Level = least
	switch format {
	case "text":
		return named{slog.NewTextHandler(w, o)}, nil
	case "json":
		return named{slog.NewJSONHandler(w, o)}, nil
	}
	return nil, fmt.Errorf("-log-format is text or json, not %s", format)
}

// Fatal writes why the program stops, and stops it.
func Fatal(message string, fields ...any) {
	slog.Error(message, fields...)
	os.Exit(1)
}

// Seconds is d as the log has it, to the millisecond.
func Seconds(d time.Duration) float64 { return math.Round(d.Seconds()*1000) / 1000 }

type (
	nameKey struct{}
	userKey struct{}
)

// named adds the name of the request that the context comes from, and the ID of who sent it.
type named struct{ slog.Handler }

func (n named) Handle(ctx context.Context, r slog.Record) error {
	if name, ok := ctx.Value(nameKey{}).(string); ok {
		r = r.Clone()
		r.AddAttrs(slog.String("request_id", name))
	}
	if id, ok := ctx.Value(userKey{}).(string); ok {
		r = r.Clone()
		r.AddAttrs(slog.String("user", id))
	}
	return n.Handler.Handle(ctx, r)
}

func (n named) WithAttrs(l []slog.Attr) slog.Handler { return named{n.Handler.WithAttrs(l)} }
func (n named) WithGroup(g string) slog.Handler      { return named{n.Handler.WithGroup(g)} }

// Named gives a name to each request: the one that its client or a proxy chose, or a new one. The answer has it too, and
// so do the lines of the log.
func Named(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.Header.Get(Header)
		if !valid(name) {
			name = rand.Text()
			r.Header.Set(Header, name) // for the databases behind the relay
		}
		w.Header().Set(Header, name)
		next.ServeHTTP(w, r.WithContext(With(r.Context(), name)))
	})
}

// With is the context of a request that has this name.
func With(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, nameKey{}, name)
}

// WithUser is the context of a request that id sends. It is empty when nobody asked who it is.
func WithUser(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, userKey{}, id)
}

// valid refuses what would fill the log, or hide something in it.
func valid(name string) bool {
	for _, c := range []byte(name) {
		if c <= ' ' || c > '~' || c == '"' || c == '\\' {
			return false
		}
	}
	return name != "" && len(name) <= 128
}
