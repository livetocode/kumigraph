package server

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/postgres"
)

func unzip(t *testing.T, name string) string {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sorted(text string) []string {
	l := strings.Split(strings.TrimSpace(text), "\n")
	slices.Sort(l)
	return l
}

// clean is a database without anything that an import changes, so its export must be the same.
const clean = `<0x1> <Box.labels> <0x3> <0x0> .
<0x1> <Box.tools> <0x10> <0x0> .
<0x1> <Item.code> "b1"^^<xs:string> <0x0> .
<0x1> <dgraph.type> "Box"^^<xs:string> <0x0> .
<0x1> <dgraph.type> "Item"^^<xs:string> <0x0> .
<0x10> <Item.code> "t1"^^<xs:string> <0x0> .
<0x10> <Tool.at> "{'type':'Point','coordinates':[-73.5,45.5]}"^^<geo:geojson> <0x0> .
<0x10> <Tool.zone> "{'type':'Polygon','coordinates':[[[1,2],[3,4],[5,1],[1,2]]]}"^^<geo:geojson> <0x0> .
<0x10> <Tool.big> "9007199254740993"^^<xs:int> <0x0> .
<0x10> <Tool.box> <0x1> <0x0> .
<0x10> <Tool.made> "2026-01-02T03:04:05.123456Z"^^<xs:dateTime> <0x0> .
<0x10> <Tool.near> <0x10> <0x0> .
<0x10> <Tool.near> <0x11> <0x0> .
<0x10> <Tool.ok> "false"^^<xs:boolean> <0x0> .
<0x10> <Tool.price> "2.5E-07"^^<xs:float> <0x0> .
<0x10> <Tool.tags> "x"^^<xs:string> <0x0> .
<0x10> <Tool.tags> "y \"\\ \u003c\n"^^<xs:string> <0x0> .
<0x10> <Tool.text> ""^^<xs:string> <0x0> .
<0x10> <Tool.title> "Marteau"@fr <0x0> .
<0x10> <Tool.twin> <0x11> <0x0> .
<0x10> <Tool.vector> "[0.5,-1,1234567.9]"^^<xs:[]float32> <0x0> .
<0x10> <dgraph.type> "Item"^^<xs:string> <0x0> .
<0x10> <dgraph.type> "Tool"^^<xs:string> <0x0> .
<0x11> <Item.code> "t2"^^<xs:string> <0x0> .
<0x11> <Tool.near> <0x10> <0x0> .
<0x11> <Tool.twinOf> <0x10> <0x0> .
<0x11> <dgraph.type> "Item"^^<xs:string> <0x0> .
<0x11> <dgraph.type> "Tool"^^<xs:string> <0x0> .
<0x3> <Label.boxes> <0x1> <0x0> .
<0x3> <Label.name> "red é"^^<xs:string> <0x0> .
<0x3> <dgraph.type> "Label"^^<xs:string> <0x0> .
`

func TestExport(t *testing.T) {
	s, notes, err := importInto(t, clean)
	if err != nil || len(notes) > 0 {
		t.Fatal(notes, err)
	}
	ctx := context.Background()
	if err := s.Store.Adopt(ctx, stock); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	name, r, err := s.Export(ctx, dir, "rdf", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Nodes != 4 || r.Triples != 31 || len(r.Aside) > 0 {
		t.Errorf("%+v", r)
	}
	if got, want := sorted(unzip(t, filepath.Join(name, "g01.rdf.gz"))), sorted(clean); !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	var gql []struct{ Schema string }
	if err := json.Unmarshal([]byte(unzip(t, filepath.Join(name, "g01.gql_schema.gz"))), &gql); err != nil || len(gql) != 1 || gql[0].Schema != stock {
		t.Errorf("%v %v", gql, err)
	}
	if dql := unzip(t, filepath.Join(name, "g01.schema.gz")); !strings.Contains(dql, "Tool.price: float @index(float) .") || !strings.Contains(dql, "type Tool {") {
		t.Error(dql)
	}

	var objects []map[string]any
	if name, _, err = s.Export(ctx, t.TempDir(), "json", nil); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(unzip(t, filepath.Join(name, "g01.json.gz"))), &objects); err != nil || len(objects) != 31 {
		t.Errorf("%d objects, %v", len(objects), err)
	}

	// what the schema loses is still in the database, but not in the export: it must be said
	if err := s.Update(ctx, `interface Item { id: ID! code: String! @id } type Box implements Item { n: Int }`); err != nil {
		t.Fatal(err)
	}
	if _, r, err = s.Export(ctx, t.TempDir(), "rdf", nil); err != nil || r.Nodes != 1 || !strings.Contains(strings.Join(r.Aside, " "), "-Label") {
		t.Errorf("%+v %v", r, err)
	}
}

func TestExportFails(t *testing.T) {
	s := open(t, `type A { n: String! @id }`)
	if _, err := s.Store.Pool.Exec(context.Background(), `DROP TABLE "A"`); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, _, err := s.Export(context.Background(), dir, "rdf", nil); err == nil {
		t.Error("no error")
	}
	if left, _ := os.ReadDir(dir); len(left) > 0 {
		t.Errorf("an incomplete export is left: %v", left)
	}
	empty, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	empty.Store.Pool = testdb.Open(t)
	if _, _, err := empty.Export(context.Background(), dir, "rdf", nil); err == nil || !strings.Contains(err.Error(), "no schema") {
		t.Error(err)
	}
}

func TestExportByAdmin(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	must(t, a.Server, `mutation { addA(input: [{n: "x"}]) { numUids } }`)
	a.ExportDir = t.TempDir()
	ask := func(q string) string {
		_, out := call{"POST", "/admin", q, "", ""}.do(t, a)
		return out
	}
	out := ask(`mutation { export(input: {format: "RDF"}) { response { code message } taskId } }`)
	if out != `{"data":{"export":{"response":{"code":"Success","message":"Export queued with ID 0x1"},"taskId":"0x1"}}}` {
		t.Fatal(out)
	}
	out = ask(`{ task(input: {id: "0x1"}) { kind status lastUpdated } }`) // so small that the mutation saw its end
	if !regexp.MustCompile(`^{"data":{"task":{"kind":"Export","status":"Success","lastUpdated":"20[^"]*Z"}}}$`).MatchString(out) {
		t.Error(out)
	}
	files, _ := filepath.Glob(filepath.Join(a.ExportDir, "dgraph.r*", "g01.*.gz"))
	if len(files) != 3 {
		t.Error(files)
	}
	for q, want := range map[string]string{
		`mutation { export(input: {format: "xml"}) { taskId } }`:           "invalid export format: xml",
		`mutation { export(input: {destination: "s3://x/y"}) { taskId } }`: "S3 and Minio are not supported",
		`mutation { export(input: {namespace: 3}) { taskId } }`:            "only the namespace 0",
		`{ task(input: {id: "0x9"}) { status } }`:                          "is unknown",
		`{ task(input: {id: "x"}) { status } }`:                            "invalid task ID: x",
	} {
		if out := ask(q); !strings.Contains(out, want) {
			t.Errorf("%s: %s", q, out)
		}
	}
}

// The state of an export is the same on all the servers of a database, and a server that disappears does not leave it Running.
func TestTasksOfAllServers(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	other, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	other.Store.Pool = a.Store.Pool
	if err := other.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	b, err := NewAdmin(other)
	if err != nil {
		t.Fatal(err)
	}
	a.ExportDir, b.ExportDir = t.TempDir(), t.TempDir()
	ask := func(a *Admin, q string) string {
		_, out := call{"POST", "/admin", q, "", ""}.do(t, a)
		return out
	}
	const export, first = `mutation { export(input: {}) { taskId } }`, `{ task(input: {id: "0x1"}) { status } }`
	if out := ask(b, first); !strings.Contains(out, "is unknown") { // before the first export of the database
		t.Error(out)
	}
	// both start at the same time, on a database without a table for the tasks
	both := make(chan string)
	for _, one := range []*Admin{a, b} {
		go func() { both <- ask(one, export) }()
	}
	got := []string{<-both, <-both}
	slices.Sort(got)
	if want := []string{`{"data":{"export":{"taskId":"0x1"}}}`, `{"data":{"export":{"taskId":"0x2"}}}`}; !slices.Equal(got, want) {
		t.Fatal(got)
	}
	for _, one := range []*Admin{a, b} {
		if out := ask(one, first); !strings.Contains(out, "Success") {
			t.Error(out)
		}
	}
	for silence, want := range map[string]string{"30 seconds": "Running", "2 minutes": "Failed"} {
		if _, err := a.Store.Pool.Exec(t.Context(), "UPDATE kumigraph.task SET status = 'Running', updated = now() - $1::text::interval WHERE id = 1", silence); err != nil {
			t.Fatal(err)
		}
		if out := ask(b, first); !strings.Contains(out, want) {
			t.Errorf("after %s: %s", silence, out)
		}
	}
	// only the last ones are kept
	if _, err := a.Store.Pool.Exec(t.Context(), "ALTER TABLE kumigraph.task ALTER id RESTART WITH 102"); err != nil {
		t.Fatal(err)
	}
	if out := ask(a, export); !strings.Contains(out, "0x66") {
		t.Error(out)
	}
	if one, two := ask(b, first), ask(b, `{ task(input: {id: "0x2"}) { status } }`); !strings.Contains(one, "is unknown") || !strings.Contains(two, "is unknown") {
		t.Errorf("%s\n%s", one, two)
	}
}

// A long export says that it goes on, or the other servers would take it for a dead one.
func TestLongExport(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	a.ExportDir, a.beat = t.TempDir(), 10*time.Millisecond
	if err := a.updating.take(t.Context()); err != nil { // the export waits
		t.Fatal(err)
	}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		call{"POST", "/admin", `mutation { export(input: {}) { taskId } }`, "", ""}.do(t, a)
	}()
	for n := int64(0); n == 0; time.Sleep(time.Millisecond) { // once it has begun
		if tag, err := a.Store.Pool.Exec(t.Context(), "UPDATE kumigraph.task SET updated = now() - interval '1 hour'"); err == nil {
			n = tag.RowsAffected()
		}
	}
	for i := 0; ; i++ {
		task, err := a.Store.Task(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status == postgres.TaskRunning {
			break
		}
		if i > 500 {
			t.Fatalf("no sign of life: %+v", task)
		}
		time.Sleep(10 * time.Millisecond)
	}
	a.updating.leave()
	<-answered
	if task, err := a.Store.Task(t.Context(), 1); task.Status != postgres.TaskSuccess || err != nil {
		t.Errorf("%+v %v", task, err)
	}
}

// Without its task in the database, an export does not start. The next one is not blocked.
func TestTaskNotSaved(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	a.ExportDir = t.TempDir()
	ask := func(method, path, q string) (int, string) { return call{method, path, q, "", ""}.do(t, a) }
	const export = `mutation { export(input: {}) { taskId } }`
	if _, out := ask("POST", "/admin", export); !strings.Contains(out, "0x1") {
		t.Fatal(out)
	}
	rename := func(from, to string) {
		if _, err := a.Store.Pool.Exec(t.Context(), "ALTER TABLE kumigraph.task RENAME "+from+" TO "+to); err != nil {
			t.Fatal(err)
		}
	}
	rename("status", "broken")
	for _, q := range []string{export, `{ task(input: {id: "0x1"}) { status } }`} {
		if _, out := ask("POST", "/admin", q); !strings.Contains(out, "failed because") {
			t.Errorf("%s: %s", q, out)
		}
	}
	if code, out := ask("GET", "/admin/export?task=0x1", ""); code != 500 {
		t.Error(code, out)
	}
	if dirs, _ := os.ReadDir(a.ExportDir); len(dirs) != 1 {
		t.Error("an export was made without its task")
	}
	rename("broken", "status")
	a.ExportDir = t.TempDir() // the name of an export has the second
	if _, out := ask("POST", "/admin", export); !strings.Contains(out, `"taskId"`) || strings.Contains(out, "errors") {
		t.Error(out)
	}
}

// Like Dgraph, the mutation says it when the export fails at once, and the next one can start.
func TestExportFailsAtOnce(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	closed := filepath.Join(t.TempDir(), "closed")
	if err := os.Mkdir(closed, 0o500); err != nil {
		t.Fatal(err)
	}
	a.ExportDir = filepath.Join(closed, "export")
	for _, id := range []string{"0x1", "0x2"} {
		_, out := call{"POST", "/admin", `mutation { export(input: {}) { taskId } }`, "", ""}.do(t, a)
		if !strings.Contains(out, "export "+id+" failed: ") || !strings.Contains(out, "see -export-dir") {
			t.Error(out)
		}
		if _, out := (call{"POST", "/admin", `{ task(input: {id: "` + id + `"}) { status } }`, "", ""}).do(t, a); !strings.Contains(out, "Failed") {
			t.Error(out)
		}
	}
}

// An export that cannot be written is Failed, and never Success. A second one does not start beside the first.
func TestExportByAdminFails(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	ask := func(q string) string {
		_, out := call{"POST", "/admin", q, "", ""}.do(t, a)
		return out
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.updating.take(t.Context()); err != nil { // the first one waits
		t.Fatal(err)
	}
	first := ask(`mutation { export(input: {destination: "` + file + `"}) { taskId } }`)
	second := ask(`mutation { export(input: {}) { taskId } }`)
	running := ask(`{ task(input: {id: "0x1"}) { status } }`)
	a.updating.leave()
	if !strings.Contains(first, "0x1") || !strings.Contains(second, "another export is running") || !strings.Contains(running, "Running") {
		t.Errorf("%s\n%s\n%s", first, second, running)
	}
	for i := 0; ; i++ {
		out := ask(`{ task(input: {id: "0x1"}) { status } }`)
		if strings.Contains(out, "Failed") {
			break
		}
		if i > 200 || strings.Contains(out, "Success") {
			t.Fatal(out)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A file that cannot be written whole must be an error: nobody looks at a backup before needing it.
func TestWriteGzip(t *testing.T) {
	name := filepath.Join(t.TempDir(), "x.gz")
	if err := writeGzip(name, func(io.Writer) error { return io.ErrShortWrite }); !errors.Is(err, io.ErrShortWrite) {
		t.Error(err)
	}
	if err := writeGzip(name, func(io.Writer) error { return nil }); !errors.Is(err, os.ErrExist) {
		t.Errorf("a file was written over: %v", err)
	}
}

// The server stops in the middle of an export: it does not wait for the end, and leaves no half of a backup.
func TestExportStops(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	must(t, a.Server, `mutation { addA(input: [{n: "x"}]) { numUids } }`)
	a.ExportDir = t.TempDir()
	tx, err := a.Store.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background()) // it only holds a table
	if _, err := tx.Exec(t.Context(), `LOCK TABLE "A" IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		call{"POST", "/admin", `mutation { export(input: {}) { taskId } }`, "", ""}.do(t, a)
	}()
	for files := []string{}; len(files) == 0; time.Sleep(5 * time.Millisecond) {
		files, _ = filepath.Glob(filepath.Join(a.ExportDir, "*", "g01.rdf.gz")) // it has begun
	}
	a.Close()
	<-answered
	if left, _ := filepath.Glob(filepath.Join(a.ExportDir, "*")); len(left) > 0 {
		t.Error(left)
	}
	if task, err := a.Store.Task(t.Context(), 1); task.Status != postgres.TaskFailed || err != nil {
		t.Errorf("%+v %v", task, err)
	}
}
