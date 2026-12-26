package server

import (
	"archive/tar"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDownload(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	must(t, a.Server, `mutation { addA(input: [{n: "x"}]) { numUids } }`)
	a.ExportDir, a.Token = t.TempDir(), "secret"
	served := httptest.NewServer(a.Handler())
	defer served.Close()
	send := func(method, path, token, body string) (*http.Response, string) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, served.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Dgraph-AuthToken", token)
		r.Header.Set("Content-Type", "application/graphql")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(b)
	}
	if _, out := send("POST", "/admin", "secret", `mutation { export(input: {}) { taskId } }`); !strings.Contains(out, "0x1") {
		t.Fatal(out)
	}

	resp, out := send("GET", "/admin/export?task=0x1", "secret", "")
	dirs, _ := filepath.Glob(filepath.Join(a.ExportDir, "*"))
	if len(dirs) != 1 || resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Disposition"), filepath.Base(dirs[0])+".tar") {
		t.Fatal(dirs, resp.Status, resp.Header)
	}
	seen := 0
	for in := tar.NewReader(strings.NewReader(out)); ; seen++ {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(in)
		if err != nil {
			t.Fatal(err)
		}
		if want, err := os.ReadFile(filepath.Join(a.ExportDir, h.Name)); err != nil || string(got) != string(want) || len(got) == 0 {
			t.Errorf("%s is not the file: %v", h.Name, err)
		}
	}
	if seen != 3 {
		t.Errorf("%d files", seen)
	}

	if _, err := a.Store.Pool.Exec(t.Context(), `INSERT INTO kumigraph.task (status) VALUES ('Running'), ('Failed')`); err != nil {
		t.Fatal(err)
	}
	refused := func(method, path, token string, code int, want string) {
		t.Helper()
		if resp, out := send(method, path, token, ""); resp.StatusCode != code || !strings.Contains(out, want) {
			t.Errorf("%s %s: %s %s", method, path, resp.Status, out)
		}
	}
	refused("GET", "/admin/export?task=0x1", "other", 401, "Invalid X-Dgraph-AuthToken")
	refused("POST", "/admin/export?task=0x1", "secret", 405, "Invalid method")
	refused("GET", "/admin/export", "secret", 400, "task ID is missing")
	refused("GET", "/admin/export?task=../x", "secret", 400, "invalid task ID")
	refused("GET", "/admin/export?task=0x2", "secret", 409, "is not finished")
	refused("GET", "/admin/export?task=0x3", "secret", 404, "failed")
	refused("GET", "/admin/export?task=0x9", "secret", 404, "is unknown")
	if err := os.RemoveAll(dirs[0]); err != nil {
		t.Fatal(err)
	}
	refused("GET", "/admin/export?task=0x1", "secret", 404, "on another server")

	// the address counts too, as for /admin
	r := httptest.NewRequest("GET", "/admin/export?task=0x1", nil)
	r.RemoteAddr = "10.1.2.3:4"
	r.Header.Set("X-Dgraph-AuthToken", "secret")
	for allowed, code := range map[string]int{"10.9.0.0/16": 401, "10.1.0.0/16": 404} {
		a.Allowed = []netip.Prefix{netip.MustParsePrefix(allowed)}
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, r)
		if w.Code != code {
			t.Errorf("%s: %d %s", allowed, w.Code, w.Body)
		}
	}
}

// A client that receives a part of an export must know it.
func TestDownloadBreaks(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "a directory cannot be read like a file"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.AddTask(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := a.Store.SetTask(t.Context(), 1, "Success", dir); err != nil {
		t.Fatal(err)
	}
	served := httptest.NewServer(a.Handler())
	defer served.Close()
	resp, err := http.Get(served.URL + "/admin/export?task=1")
	if err == nil {
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
	}
	if err == nil {
		t.Error("the answer looks complete")
	}
}
