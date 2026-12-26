package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/livetocode/kumigraph/anonymize"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

// Export writes the database in a new directory of dir, with the names that dgraph export gives to the files: the data,
// the schema of GraphQL and the one of DQL. format is rdf or json. After an error, nothing is left.
// With rules, the values are anonymized, and the name of the directory says it.
func (s *Server) Export(ctx context.Context, dir, format string, rules *anonymize.Rules) (_ string, _ *postgres.Exported, err error) {
	// the tables cannot change in the middle, and everything else goes on
	if err := s.updating.take(ctx); err != nil {
		return "", nil, err
	}
	defer s.updating.leave()
	if err := s.refresh(ctx); err != nil {
		return "", nil, err
	}
	if s.input == "" {
		return "", nil, errors.New("there is no schema yet, so nothing to export")
	}
	input, prefix := s.input, "dgraph"
	var plan *anonymize.Plan
	if rules != nil {
		if plan, err = rules.Plan(s.Store.Model); err != nil {
			return "", nil, err
		}
		input, prefix = anonymize.Schema(input), "anonymized"
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", nil, unwritable(err)
	}
	now := time.Now().UTC()
	name := filepath.Join(dir, fmt.Sprintf("%s.r%d.u%s", prefix, now.Unix(), now.Format("0102.1504")))
	if err := os.Mkdir(name, 0o750); err != nil {
		return "", nil, unwritable(err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(name))
		}
	}()
	dql, err := schema.DQL(input)
	if err != nil {
		return "", nil, err
	}
	gql, err := json.Marshal([]any{map[string]any{"Namespace": 0, "Schema": input}})
	if err != nil {
		return "", nil, err
	}
	if err := writeGzip(filepath.Join(name, "g01.schema.gz"), func(w io.Writer) error { _, err := io.WriteString(w, dql); return err }); err != nil {
		return "", nil, err
	}
	if err := writeGzip(filepath.Join(name, "g01.gql_schema.gz"), func(w io.Writer) error { _, err := w.Write(gql); return err }); err != nil {
		return "", nil, err
	}
	var r *postgres.Exported
	err = writeGzip(filepath.Join(name, "g01."+format+".gz"), func(w io.Writer) (err error) {
		r, err = s.Store.Export(ctx, w, format, plan)
		return err
	})
	return name, r, err
}

// unwritable says what to do about a directory that a container does not have, or cannot write.
func unwritable(err error) error {
	if errors.Is(err, syscall.EROFS) || errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%w: an export needs a directory that the server can write, see -export-dir, or export.admin in the Helm chart", err)
	}
	return err
}

// writeGzip makes a file that is complete, and on the disk, when there is no error.
func writeGzip(name string, write func(io.Writer) error) (err error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640) //nolint:gosec // the administrator chooses the directory
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	z, err := gzip.NewWriterLevel(f, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if err := write(z); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	return f.Sync()
}

// quickFailure is how long the mutation export waits for an error before it answers, like Dgraph.
const quickFailure = 3 * time.Second

// startExport answers the mutation export: like Dgraph, it does not wait for the end, except for an error that comes quickly.
func (a *Admin) startExport(ctx context.Context, in map[string]any) (any, error) {
	text := func(name string) string { s, _ := in[name].(string); return s }
	format := strings.ToLower(text("format"))
	switch format {
	case "":
		format = "rdf"
	case "rdf", "json":
	default:
		return nil, fmt.Errorf("invalid export format: %v", text("format"))
	}
	if n, ok := in["namespace"]; ok && n != nil && fmt.Sprint(n) != "0" && !strings.HasPrefix(fmt.Sprint(n), "-") {
		return nil, fmt.Errorf("there is only the namespace 0, and not %v", n)
	}
	dir := text("destination")
	if strings.Contains(dir, "://") || text("accessKey") != "" || text("secretKey") != "" || text("sessionToken") != "" {
		return nil, errors.New("an export goes to a directory of the server: S3 and Minio are not supported")
	}
	if anonymous, _ := in["anonymous"].(bool); anonymous {
		return nil, errors.New("anonymous is for the access to S3 and Minio, which are not supported: anonymizeRules changes the values")
	}
	var rules *anonymize.Rules
	if text, given := in["anonymizeRules"]; given {
		// a variable that was forgotten must not export the real values
		text, ok := text.(string)
		if !ok || strings.TrimSpace(text) == "" {
			return nil, errors.New("anonymizeRules is empty: give the rules, or leave it out to export the real values")
		}
		var err error
		if rules, err = anonymize.Read([]byte(text)); err != nil {
			return nil, err
		}
		rules.Secret = a.AnonymizeKey
	}
	if dir == "" {
		dir = a.ExportDir
	}
	if !a.exporting.CompareAndSwap(false, true) {
		return nil, errors.New("another export is running")
	}
	id, err := a.Store.AddTask(ctx)
	if err != nil {
		a.exporting.Store(false)
		return nil, err
	}
	ended := make(chan error, 1)
	a.side.Go(func() { //nolint:contextcheck // the export lasts longer than the request: it has the life of the server
		err := a.runExport(id, dir, format, rules)
		a.exporting.Store(false)
		ended <- err
	})
	select {
	case err := <-ended:
		if err != nil {
			return nil, fmt.Errorf("export %#x failed: %w", id, err)
		}
	case <-time.After(quickFailure):
	case <-ctx.Done(): // the export goes on
	}
	return map[string]any{
		"response": map[string]any{"code": "Success", "message": fmt.Sprintf("Export queued with ID %#x", id)},
		"taskId":   fmt.Sprintf("%#x", id),
	}, nil
}

// runExport does the export of a task, and keeps its state in the database.
func (a *Admin) runExport(id int64, dir, format string, rules *anonymize.Rules) error {
	task := fmt.Sprintf("%#x", id)
	set := func(status, result string) {
		// also when the server stops: the others must know that it did not end
		ctx, cancel := context.WithTimeout(context.WithoutCancel(a.life), postgres.TaskBeat)
		defer cancel()
		if err := a.Store.SetTask(ctx, id, status, result); err != nil {
			slog.Error("the state of an export is not saved", "task", task, "state", status, "error", err)
		}
	}
	dir, err := filepath.Abs(dir) // for the servers that share the directory
	if err != nil {
		set(postgres.TaskFailed, "")
		return err
	}
	var name string
	start, ended := time.Now(), make(chan error, 1)
	go func() {
		var r *postgres.Exported
		var err error
		name, r, err = a.Export(a.life, dir, format, rules)
		if err == nil {
			slog.Info("export done: "+Describe(name, r, start), "task", task)
		}
		ended <- err
	}()
	beat := time.NewTicker(a.beat)
	defer beat.Stop()
	for {
		select {
		case <-beat.C:
			set(postgres.TaskRunning, "")
		case err := <-ended:
			if err != nil {
				slog.Error("the export failed", "task", task, "error", err)
				set(postgres.TaskFailed, "")
				return err
			}
			set(postgres.TaskSuccess, name)
			return nil
		}
	}
}

// Describe says what an export did.
func Describe(name string, r *postgres.Exported, start time.Time) string {
	s := fmt.Sprintf("%d nodes and %d triples in %s, in %.1f s", r.Nodes, r.Triples, name, time.Since(start).Seconds())
	if len(r.Aside) > 0 {
		s += ". Not exported, because the schema does not have them any more: " + strings.Join(r.Aside, ", ")
	}
	if len(r.Mails) > 0 {
		l := make([]string, 0, len(r.Mails))
		for f, n := range r.Mails {
			l = append(l, fmt.Sprintf("%s (%d)", f, n))
		}
		sort.Strings(l)
		s += ". Kept with mail addresses in the values: " + strings.Join(l, ", ")
	}
	if len(r.Unseen) > 0 {
		s += ". These keys of the rules are nowhere in the texts: " + strings.Join(r.Unseen, ", ")
	}
	return s
}

func taskID(id string) (int64, error) {
	if id == "" {
		return 0, errors.New("task ID is missing")
	}
	n, err := strconv.ParseInt(id, 0, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid task ID: %s", id)
	}
	return n, nil
}

func unknownTask(id int64) error {
	return fmt.Errorf("task %#x is unknown: only the last ones are kept", id)
}

// task answers the query of the same name, for the exports of all the servers of the database.
func (a *Admin) task(ctx context.Context, id string) (any, error) {
	n, err := taskID(id)
	if err != nil {
		return nil, err
	}
	t, err := a.Store.Task(ctx, n)
	if err != nil {
		return nil, err
	}
	if t.Status == "" {
		return nil, unknownTask(n)
	}
	return map[string]any{"kind": "Export", "status": t.Status, "lastUpdated": t.Updated.UTC().Format(time.RFC3339)}, nil
}
