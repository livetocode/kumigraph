// Package compat runs the end-to-end tests of the GraphQL API of Dgraph (graphql/e2e/common) on Kumigraph, or
// on Dgraph itself to check the adaptation: the failures that both have come from the tests.
//
//	COMPAT_DATABASE_URL  a PostgreSQL database that the tests may erase
//	COMPAT_DGRAPH_URL    a Dgraph that the tests may erase; it replaces Kumigraph
//	COMPAT_REPORT        a file for the results
package compat

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/require"

	"github.com/livetocode/kumigraph/compat/rdf"
	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/server"
)

// outOfScope are the tests of what Kumigraph does not do on purpose.
var outOfScope = map[string]string{
	"admin": "administration API of Dgraph", "health": "administration API of Dgraph",
	"partial health": "administration API of Dgraph", "alias should work in admin": "administration API of Dgraph",
	"state": "administration API of Dgraph", "propagate client remote ip": "access control",
	"touched uids header":                                              "internal counter of Dgraph",
	"queries have extensions":                                          "internal counter of Dgraph",
	"mutations have extensions":                                        "internal counter of Dgraph",
	"queries have touched_uids even if there are GraphQL errors":       "internal counter of Dgraph",
	"queries with debug flag have dql query in extensions":             "DQL",
	"panic catcher":                                                    "mocks the inside of Dgraph",
	"entities Query on extended type with key field of type String":    "federation",
	"entities Query on extended type with key field of type Int":       "federation",
	"add mutation on extended type with field of ID type as key field": "federation",
	"add mutation with deep extended type objects":                     "federation",
}

// directives are taken out of the schema: what they do is out of scope.
var directives = regexp.MustCompile(`@(lambda|lambdaOnMutate|withSubscription|key|extends|external|provides|requires)\b(\s*\([^)]*\))?`)

type runner struct {
	t        *testing.T
	category string
}

type count struct{ passed, total, skipped int }

var results = map[string]map[string]*count{} // by variant and category

func (r *runner) run(name string, f func(t *testing.T)) {
	variant := strings.TrimPrefix(r.t.Name(), "Test")
	if results[variant] == nil {
		results[variant] = map[string]*count{}
	}
	c := results[variant][r.category]
	if c == nil {
		c = &count{}
		results[variant][r.category] = c
	}
	if why := outOfScope[name]; why != "" || r.category == "lambda" {
		c.skipped++
		return
	}
	c.total++
	if r.t.Run(name, f) {
		c.passed++
	} else {
		reset(r.t) // what a failed test leaves would make others fail
	}
}

// anyOrder ignores the order of the lists of values: Dgraph sorts them by a hash, Kumigraph keeps the order in
// which they came.
var anyOrder = cmpopts.SortSlices(func(a, b string) bool { return a < b })

func skipped(*testing.T) {}

var (
	admin, health, partialHealth, adminAlias, adminState, clientInfoLogin, panicCatcher            = skipped, skipped, skipped, skipped, skipped, skipped, skipped
	lambdaOnTypeField, lambdaOnInterfaceField, lambdaOnQueryUsingDql, lambdaOnMutationUsingGraphQL = skipped, skipped, skipped, skipped
	lambdaOnQueryWithNoUniqueParents, lambdaInMutationWithDuplicateId, lambdaWithApolloFederation  = skipped, skipped, skipped
	lambdaOnMutateHooks                                                                            = skipped
	reset                                                                                          func(t *testing.T) // puts the schema and the data back
	deleteCountryName                                                                              func(t *testing.T, uid string)
)

func load(t *testing.T, variant string) {
	raw, err := os.ReadFile("testdata/" + variant + "/schema.graphql")
	require.NoError(t, err)
	schema := directives.ReplaceAllString(string(raw), "")
	schema = regexp.MustCompile(`(?s)\ntype (Query|Mutation) \{.*?\n\}`).ReplaceAllString(schema, "")
	data, err := os.ReadFile("testdata/" + variant + "/test_data.json")
	require.NoError(t, err)

	if dgraph := os.Getenv("COMPAT_DGRAPH_URL"); dgraph != "" {
		GraphqlURL = dgraph + "/graphql"
		deleteCountryName = func(t *testing.T, uid string) {
			send(t, dgraph+"/mutate?commitNow=true", "application/rdf", fmt.Sprintf("{ delete { <%s> <Country.name> * . } }", uid))
		}
		reset = func(t *testing.T) {
			send(t, dgraph+"/alter", "", `{"drop_all": true}`)
			time.Sleep(time.Second)
			require.Eventually(t, func() bool {
				return strings.Contains(send(t, dgraph+"/admin/schema", "", schema), "Success")
			}, 30*time.Second, time.Second)
			require.Eventually(t, func() bool {
				return !strings.Contains(send(t, GraphqlURL, "application/json", `{"query":"{queryCountry{name}}"}`), "errors")
			}, 30*time.Second, time.Second/2)
			require.Contains(t, send(t, dgraph+"/mutate?commitNow=true", "application/json", `{"set":`+string(data)+`}`), "Success")
		}
		reset(t)
		return
	}
	pool := testdb.Open(t)
	s, err := server.New(schema)
	require.NoError(t, err)
	s.Store.Pool = pool
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	GraphqlURL = ts.URL + "/graphql"
	deleteCountryName = func(t *testing.T, uid string) {
		tag, err := s.Store.Pool.Exec(context.Background(), `UPDATE "Country" SET name = NULL WHERE '0x' || to_hex(uid) = $1`, uid)
		require.NoError(t, err)
		require.EqualValues(t, 1, tag.RowsAffected())
	}
	rdf := rdf.FromJSON(t, data)
	reset = func(t *testing.T) {
		ctx := context.Background()
		_, err := s.Store.Pool.Exec(ctx, "DROP SCHEMA public CASCADE; CREATE SCHEMA public")
		require.NoError(t, err)
		require.NoError(t, s.Store.CreateTables(ctx))
		r, err := s.Store.Load(ctx, strings.NewReader(rdf))
		require.NoError(t, err)
		require.Empty(t, r.Notes)
		require.NoError(t, s.Store.CreateIndexes(ctx))
	}
	reset(t)
}

func send(t *testing.T, url, contentType, body string) string {
	resp, err := http.Post(url, contentType, strings.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

func TestNormal(t *testing.T) {
	load(t, "normal")
	RunAll(t)
}

func TestDirectives(t *testing.T) {
	load(t, "directives")
	RunAll(t)
	(&runner{t: t, category: "query"}).run("dgraph predicate with special characters", DgraphDirectiveWithSpecialCharacters)
}

func TestMain(m *testing.M) {
	code := m.Run()
	var b strings.Builder
	for _, variant := range []string{"Normal", "Directives"} {
		var names []string
		var all count
		for name, c := range results[variant] {
			names = append(names, name)
			all.passed, all.total, all.skipped = all.passed+c.passed, all.total+c.total, all.skipped+c.skipped
		}
		if all.total == 0 {
			continue
		}
		sort.Strings(names)
		for _, name := range names {
			c := results[variant][name]
			fmt.Fprintf(&b, "%-11s %-9s %3d / %3d  (out of scope: %d)\n", variant, name, c.passed, c.total, c.skipped)
		}
		fmt.Fprintf(&b, "%-11s %-9s %3d / %3d  (out of scope: %d)\n", variant, "ALL", all.passed, all.total, all.skipped)
	}
	fmt.Print(b.String())
	if out := os.Getenv("COMPAT_REPORT"); out != "" {
		_ = os.WriteFile(out, []byte(b.String()), 0o644)
	}
	os.Exit(code)
}
