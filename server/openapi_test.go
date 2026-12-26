package server

import (
	"encoding/json"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"testing"
)

// The description has the addresses that the server has, no more and no less.
func TestOpenAPI(t *testing.T) {
	a := admin(t, `type A { n: String! @id }`)
	code, out := call{method: "GET", path: "/openapi.json", from: "10.1.2.3"}.do(t, a)
	var doc struct {
		OpenAPI string
		Info    struct{ Version string }
		Paths   map[string]map[string]struct{ Responses map[string]any }
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || code != http.StatusOK || doc.OpenAPI == "" || doc.Info.Version != Version {
		t.Fatal(code, err, out)
	}
	source, err := os.ReadFile("admin.go")
	if err != nil {
		t.Fatal(err)
	}
	// the other names of the metrics, and what is for the debugging of the program
	hidden := []string{"/debug/prometheus_metrics", "/debug/pprof/", "/debug/pprof/profile", "/debug/pprof/trace"}
	served := 0
	for _, m := range regexp.MustCompile(`mux\.Handle(?:Func)?\("([^"]+)"`).FindAllStringSubmatch(string(source), -1) {
		if served++; doc.Paths[m[1]] == nil && !slices.Contains(hidden, m[1]) {
			t.Errorf("%s is not described", m[1])
		}
	}
	if served != len(doc.Paths)+len(hidden) {
		t.Errorf("%d addresses for %d described", served, len(doc.Paths))
	}
	for path, methods := range doc.Paths {
		for method, operation := range methods {
			code, out := call{method: map[string]string{"get": "GET", "post": "POST"}[method], path: path}.do(t, a)
			if operation.Responses[strconv.Itoa(code)] == nil {
				t.Errorf("%s %s answers %d, which is not described: %s", method, path, code, out)
			}
		}
	}
}
