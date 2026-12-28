package server

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/livetocode/kumigraph/postgres"
)

// download sends the files of an export that /admin made, in a tar: GET /admin/export?task=0x1. Dgraph has nothing like it,
// so the errors have their own status, and a program that keeps the answer in a file sees them.
func (a *Admin) download(w http.ResponseWriter, r *http.Request) {
	user, ok := a.administrator(w, r, http.StatusUnauthorized)
	if !ok {
		return
	}
	ctx := admitted(r.Context(), r.RemoteAddr, user)
	if r.Method != http.MethodGet {
		status(w, http.StatusMethodNotAllowed, "ErrorInvalidMethod", "Invalid method")
		return
	}
	refuse := func(code int, kind, why string) {
		audit(ctx, slog.LevelInfo, "downloadExport", errors.New(why), "task", r.URL.Query().Get("task"))
		status(w, code, kind, why)
	}
	id, err := taskID(r.URL.Query().Get("task"))
	if err != nil {
		refuse(http.StatusBadRequest, "ErrorInvalidRequest", err.Error())
		return
	}
	t, err := a.Store.Task(ctx, id)
	switch {
	case err != nil:
		refuse(http.StatusInternalServerError, "Error", err.Error())
		return
	case t.Status == "":
		refuse(http.StatusNotFound, "Error", unknownTask(id).Error())
		return
	case t.Status == postgres.TaskRunning:
		refuse(http.StatusConflict, "Error", fmt.Sprintf("export %#x is not finished", id))
		return
	case t.Status != postgres.TaskSuccess:
		refuse(http.StatusNotFound, "Error", fmt.Sprintf("export %#x failed: it has no files", id))
		return
	}
	files, err := openAll(t.Result)
	if err != nil {
		code, why := http.StatusInternalServerError, err.Error()
		if errors.Is(err, fs.ErrNotExist) {
			code, why = http.StatusNotFound, fmt.Sprintf("the files of export %#x are not here: they were removed, or they are on another server that does not share its directory", id)
		}
		refuse(code, "Error", why)
		return
	}
	audit(ctx, slog.LevelInfo, "downloadExport", nil, "task", fmt.Sprintf("%#x", id)) // before: a client that leaves has a part of it
	defer closeAll(files)
	name := filepath.Base(t.Result)
	w.Header().Set("Content-Type", "application/x-tar")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name+".tar"))
	if err := writeTar(&patient{w, http.NewResponseController(w)}, name, files); err != nil {
		slog.ErrorContext(ctx, "sending an export", "task", fmt.Sprintf("%#x", id), "error", err)
		panic(http.ErrAbortHandler) // the client must not take a part for the whole
	}
}

// openAll opens the files of a directory, so that nothing can be missing once the answer has begun.
func openAll(dir string) (files []*os.File, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			closeAll(files)
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

func closeAll(files []*os.File) {
	for _, f := range files {
		_ = f.Close() // only read
	}
}

func writeTar(w io.Writer, dir string, files []*os.File) error {
	t := tar.NewWriter(w)
	for _, f := range files {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		h := &tar.Header{Name: dir + "/" + info.Name(), Mode: 0o640, Size: info.Size(), ModTime: info.ModTime()}
		if err := t.WriteHeader(h); err != nil {
			return err
		}
		if _, err := io.Copy(t, f); err != nil {
			return err
		}
	}
	return t.Close()
}

// patient lets an answer last as long as the client reads it: the limit of the server is for the whole answer.
type patient struct {
	w    io.Writer
	conn *http.ResponseController
}

func (p *patient) Write(b []byte) (int, error) {
	if err := p.conn.SetWriteDeadline(time.Now().Add(time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return 0, err
	}
	return p.w.Write(b)
}
