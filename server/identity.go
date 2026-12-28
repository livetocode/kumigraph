package server

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/livetocode/kumigraph/identity"
	"github.com/livetocode/kumigraph/internal/logs"
)

// closed says whether /graphql wants to know who asks.
func (s *Server) closed() bool { return s.Auth != nil && !s.Auth.AnonymousGraphQL }

// allowCredentials lets the pages of a browser send who they are.
func (s *Server) allowCredentials(h http.Header) {
	if s.Auth != nil {
		const name = "Access-Control-Allow-Headers"
		h.Set(name, h.Get(name)+", Authorization, "+identity.KeyHeader)
	}
}

// unidentified answers a request that s.Auth refuses. Dgraph has nothing like it, so the status says what happened.
func unidentified(w http.ResponseWriter, r *http.Request, err error) {
	slog.WarnContext(r.Context(), "refused", "path", r.URL.Path, "client", r.RemoteAddr, "error", err)
	code, reason := http.StatusForbidden, err.Error()
	var refusal *identity.Refusal
	if errors.As(err, &refusal) {
		code, reason = refusal.Status, refusal.Reason
	}
	if code == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	status(w, code, "ErrorUnauthorized", reason)
}

var errNotAdmin = errors.New("administering needs a superadmin, or one of the admins of the configuration")

// administrator says who sends a request that may administer, if it is known, and answers the other ones. code is the status for the refusals that
// Dgraph has too.
func (a *Admin) administrator(w http.ResponseWriter, r *http.Request, code int) (id string, ok bool) {
	var err error
	if a.Auth == nil {
		err = a.Refuses(r)
	} else {
		who, unknown := a.Auth.Identify(r.Context(), r.Header)
		if unknown != nil {
			unidentified(w, r, unknown)
			return "", false
		}
		id = who.ID
		if !who.Admin {
			unidentified(w, r.WithContext(logs.WithUser(r.Context(), id)), errNotAdmin)
			return "", false
		}
		err = a.refusesAddress(r)
	}
	if err != nil {
		slog.WarnContext(logs.WithUser(r.Context(), id), "refused", "path", r.URL.Path, "client", r.RemoteAddr, "error", err)
		status(w, code, "ErrorUnauthorized", err.Error())
		return "", false
	}
	return id, true
}

// whoami shows what the server understood of a key or of a token.
func (a *Admin) whoami(w http.ResponseWriter, r *http.Request) {
	a.cors(w)
	if r.Method == http.MethodOptions {
		return
	}
	if a.Auth == nil {
		status(w, http.StatusNotFound, "Error", "this server does not ask who sends the requests: see -auth")
		return
	}
	who, err := a.Auth.Identify(r.Context(), r.Header)
	if err != nil {
		unidentified(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	write(w, who)
}
