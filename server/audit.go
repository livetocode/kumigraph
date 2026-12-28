package server

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/livetocode/kumigraph/internal/logs"
)

type clientKey struct{}

// admitted is the context of a request that administrator accepted, for audit.
func admitted(ctx context.Context, client, user string) context.Context {
	return context.WithValue(logs.WithUser(ctx, user), clientKey{}, client)
}

// audit writes an action of the administration in the log, once it is done or has failed. The context gives who asked
// for it. The ones that only read are for the level debug: programs send them all the time.
func audit(ctx context.Context, level slog.Level, action string, err error, fields ...any) {
	client, _ := ctx.Value(clientKey{}).(string)
	fields = append([]any{"action", action, "client", client}, fields...)
	if err != nil {
		level = max(level, slog.LevelWarn)
		fields = append(fields, "error", err)
	}
	slog.Log(ctx, level, "administration", fields...)
}

// audited is for the profiles of the program.
func audited(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		audit(r.Context(), slog.LevelInfo, "profile", nil, "path", r.URL.Path)
		next(w, r)
	}
}
