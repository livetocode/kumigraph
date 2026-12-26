package server

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// The page only reads metrics that exist, and its policy lets its own script run.
func TestDashboard(t *testing.T) {
	a := admin(t, `type A { n: String! @id @search(by: [hash]) }`)
	must(t, a.Server, `mutation { addA(input: [{n: "x"}]) { numUids } }`)
	a.metrics.retries.WithLabelValues("deadlock").Inc()
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/dashboard", nil))
	page := w.Body.String()
	if policy := w.Header().Get("Content-Security-Policy"); w.Code != http.StatusOK || strings.Count(policy, "'sha256-") != 2 || strings.Contains(policy, "unsafe") {
		t.Error(w.Code, policy)
	}
	call{"POST", "/graphql", `{ queryA { n } }`, "", ""}.do(t, a)
	_, metrics := call{method: "GET", path: "/metrics"}.do(t, a)
	names := regexp.MustCompile(`(?:sum|rate|change|quantile|history|raw|get)\((?:[sh]|h\.at\(-1\)|h\.at\(-2\))?(?:, )?"([a-z_]+)"`).FindAllStringSubmatch(page, -1)
	if len(names) < 20 {
		t.Errorf("%d names found in the page", len(names))
	}
	for _, m := range names {
		name := m[1]
		if name == "kumigraph_" || strings.Contains(name, "relay_") {
			continue // checked by the relay
		}
		if !strings.HasPrefix(name, "process_") {
			name = "kumigraph_" + strings.TrimPrefix(name, "kumigraph_")
		}
		if !strings.Contains(metrics, "\n# TYPE "+name+" ") {
			t.Errorf("no metric %s", name)
		}
	}
	for _, want := range []string{`kumigraph_build_info{host="`, `version="` + Version + `"`} {
		if !strings.Contains(metrics, want) {
			t.Errorf("no %s", want)
		}
	}
}
