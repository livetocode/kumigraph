// Package auth runs the tests of Dgraph on @auth and @secret (graphql/e2e/auth) against Kumigraph. See docs/COMPATIBILITY.md.
package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
	"github.com/livetocode/kumigraph/server"

	"github.com/livetocode/kumigraph/compat/rdf"
)

var cases = []struct {
	name  string
	run   func(t *testing.T)
	debug bool // needs a server in debug mode, that shows the errors that it hides otherwise
}{
	// in the order of Dgraph: some need what others leave
	{"Auth_AddOnTypeWithRBACRuleOnInterface", caseAuth_AddOnTypeWithRBACRuleOnInterface, true},
	{"Auth_AddOnTypeWithGraphTraversalRuleOnInterface", caseAuth_AddOnTypeWithGraphTraversalRuleOnInterface, true},
	{"AddDeepFilter", caseAddDeepFilter, true},
	{"AddOrRBACFilter", caseAddOrRBACFilter, true},
	{"AddAndRBACFilterMultiple", caseAddAndRBACFilterMultiple, true},
	{"AddAndRBACFilter", caseAddAndRBACFilter, true},
	{"AddComplexFilter", caseAddComplexFilter, true},
	{"AddRBACFilter", caseAddRBACFilter, true},
	{"AddGQLOnly", caseAddGQLOnly, true},
	{"UpsertMutationsWithRBAC", caseUpsertMutationsWithRBAC, true},
	{"UpsertWithDeepAuth", caseUpsertWithDeepAuth, true},
	{"AddMutationWithAuthOnIDFieldHavingInterfaceArg", caseAddMutationWithAuthOnIDFieldHavingInterfaceArg, true},
	{"UpdateMutationWithIDFields", caseUpdateMutationWithIDFields, true},
	{"OptimizedNestedAuthQuery", caseOptimizedNestedAuthQuery, true},
	{"AddMutationWithXid", caseAddMutationWithXid, true},
	{"AuthWithDgraphDirective", caseAuthWithDgraphDirective, true},
	{"AuthOnInterfaces", caseAuthOnInterfaces, true},
	{"NestedAndAuthRulesWithMissingJWT", caseNestedAndAuthRulesWithMissingJWT, true},
	{"AuthRulesWithNullValuesInJWT", caseAuthRulesWithNullValuesInJWT, true},
	{"AuthOnInterfaceWithRBACPositive", caseAuthOnInterfaceWithRBACPositive, true},
	{"QueryWithStandardClaims", caseQueryWithStandardClaims, true},
	{"AuthRulesWithMissingJWT", caseAuthRulesWithMissingJWT, true},
	{"BearerToken", caseBearerToken, true},
	{"OrderAndOffset", caseOrderAndOffset, true},
	{"QueryAuthWithFilterOnIDType", caseQueryAuthWithFilterOnIDType, true},
	{"OrRBACFilter", caseOrRBACFilter, true},
	{"RootGetFilter", caseRootGetFilter, true},
	{"RootGetDeepFilter", caseRootGetDeepFilter, true},
	{"DeepFilter", caseDeepFilter, true},
	{"RootFilter", caseRootFilter, true},
	{"RootAggregateQuery", caseRootAggregateQuery, true},
	{"DeepRBACValue", caseDeepRBACValue, true},
	{"RBACFilter", caseRBACFilter, true},
	{"RBACFilterWithAggregateQuery", caseRBACFilterWithAggregateQuery, true},
	{"AndRBACFilter", caseAndRBACFilter, true},
	{"NestedFilter", caseNestedFilter, true},
	{"AuthPaginationWithCascade", caseAuthPaginationWithCascade, true},
	{"DeleteAuthRule", caseDeleteAuthRule, true},
	{"DeleteDeepAuthRule", caseDeleteDeepAuthRule, true},
	{"DeepRBACValueCascade", caseDeepRBACValueCascade, true},
	{"ChildAggregateQueryWithDeepRBAC", caseChildAggregateQueryWithDeepRBAC, true},
	{"ChildAggregateQueryWithOtherFields", caseChildAggregateQueryWithOtherFields, true},
	{"AuthWithSecretDirective", caseAuthWithSecretDirective, true},
	{"AuthRBACEvaluation", caseAuthRBACEvaluation, true},
	{"FragmentInAuthRulesWithUserDefinedCascade", caseFragmentInAuthRulesWithUserDefinedCascade, true},
	{"Auth_DeleteOnInterfaceWithAuthRules", caseAuth_DeleteOnInterfaceWithAuthRules, true},
	{"Auth_DeleteTypeWithRBACFilteronInterface", caseAuth_DeleteTypeWithRBACFilteronInterface, true},
	{"Auth_DeleteOnTypeWithGraphTraversalAuthRuleOnInterface", caseAuth_DeleteOnTypeWithGraphTraversalAuthRuleOnInterface, true},
	{"DeleteRootFilter", caseDeleteRootFilter, true},
	{"DeleteRBACFilter", caseDeleteRBACFilter, true},
	{"DeleteOrRBACFilter", caseDeleteOrRBACFilter, true},
	{"DeleteAndRBACFilter", caseDeleteAndRBACFilter, true},
	{"DeleteNestedFilter", caseDeleteNestedFilter, true},
	{"DeleteRBACRuleInverseField", caseDeleteRBACRuleInverseField, true},
	{"Auth_UpdateOnInterfaceWithAuthRules", caseAuth_UpdateOnInterfaceWithAuthRules, true},
	{"Auth_UpdateOnTypeWithGraphFilterOnInterface", caseAuth_UpdateOnTypeWithGraphFilterOnInterface, true},
	{"Auth_UpdateOnTypeWithRBACAuthRuleOnInterface", caseAuth_UpdateOnTypeWithRBACAuthRuleOnInterface, true},
	{"UpdateOrRBACFilter", caseUpdateOrRBACFilter, true},
	{"UpdateRootFilter", caseUpdateRootFilter, true},
	{"UpdateRBACFilter", caseUpdateRBACFilter, true},
	{"UpdateAndRBACFilter", caseUpdateAndRBACFilter, true},
	{"UpdateNestedFilter", caseUpdateNestedFilter, true},
	{"AddGQL/hidden", offAddGQL, false},
	{"AddMutationWithXid/hidden", offAddMutationWithXid, false},
	{"AddMutationWithAuthOnIDFieldHavingInterfaceArg/hidden", offAddMutationWithAuthOnIDFieldHavingInterfaceArg, false},
	{"UpdateMutationWithIDFields/hidden", offUpdateMutationWithIDFields, false},
}

const hmacKey = "secretkey-long-enough"

func TestHS256(t *testing.T) { runAll(t, jwt.SigningMethodHS256, []byte(hmacKey), hmacKey) }

func TestRS256(t *testing.T) {
	private, err := os.ReadFile("testdata/sample_private_key.pem")
	require.NoError(t, err)
	key, err := jwt.ParseRSAPrivateKeyFromPEM(private)
	require.NoError(t, err)
	public, err := os.ReadFile("testdata/sample_public_key.pem")
	require.NoError(t, err)
	runAll(t, jwt.SigningMethodRS256, key, strings.ReplaceAll(string(public), "\n", `\n`))
}

// store is the server under test, for what goes around its rules; nil with a real Dgraph.
var store *server.Server

func runAll(t *testing.T, method jwt.SigningMethod, key any, verification string) {
	const namespace, header = "https://xyz.io/jwt/claims", "X-Test-Auth"
	raw, err := os.ReadFile("testdata/schema.graphql")
	require.NoError(t, err)
	input := string(raw) + fmt.Sprintf(`
# Dgraph.Authorization {"VerificationKey":"%s","Header":"%s","Namespace":"%s","Algo":"%s","Audience":["aud1","63do0q16n6ebjgkumu05kkeian","aud5"]}
`, verification, header, namespace, method.Alg())
	metaInfo = &AuthMeta{Key: key, Method: method, Namespace: namespace, Header: header}
	data, err := os.ReadFile("testdata/test_data.json")
	require.NoError(t, err)
	if dgraph := os.Getenv("AUTH_DGRAPH_URL"); dgraph != "" {
		useDgraph(t, dgraph, input, string(data), "{queryRegion{name}}")
	} else {
		useKumigraph(t, input, data)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if store == nil && !c.debug {
				t.Skip("this Dgraph is in debug mode")
			}
			old := x.Config.GraphQLDebug
			x.Config.GraphQLDebug = c.debug
			defer func() { x.Config.GraphQLDebug = old }()
			c.run(t)
		})
	}
}

func useKumigraph(t *testing.T, input string, data []byte) {
	s, err := server.New(input)
	require.NoError(t, err)
	s.Store.Pool = testdb.Open(t)
	ctx := context.Background()
	require.NoError(t, s.Store.CreateTables(ctx))
	r, err := s.Store.Load(ctx, strings.NewReader(rdf.FromJSON(t, data)), nil)
	require.NoError(t, err)
	t.Log(r.Notes) // links without their inverse, and a field that is not in the schema
	require.NoError(t, s.Store.CreateIndexes(ctx))
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	GraphqlURL, store = ts.URL+"/graphql", s
}

// useDgraph runs the same tests on a Dgraph started with --graphql debug=true, to know that they are still right once
// adapted. Its data is erased.
func useDgraph(t *testing.T, dgraph, input, data, probe string) {
	GraphqlURL, store = dgraph+"/graphql", nil
	send(t, dgraph+"/alter", "application/json", `{"drop_all": true}`)
	require.Eventually(t, func() bool {
		return strings.Contains(send(t, dgraph+"/admin/schema", "text/plain", input), "Success")
	}, 30*time.Second, time.Second)
	require.Eventually(t, func() bool {
		return !strings.Contains(send(t, GraphqlURL, "application/json", `{"query":"`+probe+`"}`), "errors")
	}, 30*time.Second, time.Second/2)
	require.Contains(t, send(t, dgraph+"/mutate?commitNow=true", "application/json", `{"set":`+data+`}`), "uids")
}

func send(t *testing.T, url, contentType, body string) string {
	resp, err := http.Post(url, contentType, strings.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

// populate adds data without the rules: with GraphQL in Kumigraph, and as JSON in Dgraph.
func populate(t *testing.T, mutation, dgraphJSON string) {
	if store == nil {
		base := strings.TrimSuffix(GraphqlURL, "/graphql")
		require.Contains(t, send(t, base+"/mutate?commitNow=true", "application/json", dgraphJSON), "Success")
		return
	}
	op, err := store.Schema.Operation(&schema.Request{Query: mutation})
	require.NoError(t, err)
	_, errs, err := store.Store.Mutate(context.Background(), op.Mutations()[0], plan.NewAccess(store.Store.Model, nil, nil))
	require.NoError(t, err)
	require.Empty(t, errs)
}

func AddDeleteAuthTestData(t *testing.T) {
	populate(t, `mutation { addUserSecret(input: [{aSecret: "Secret data", ownedBy: "user1"}]) { numUids } }`,
		`{"set": [{"uid": "_:usersecret1", "dgraph.type": "UserSecret", "UserSecret.aSecret": "Secret data", "UserSecret.ownedBy": "user1"}]}`)
}

func AddDeleteDeepAuthTestData(t *testing.T) {
	resp := (&GraphQLParams{Query: `{ queryColumn(filter: {name: {eq: "Column1"}}) { colID } }`, Headers: GetJWT(t, "user1", "ADMIN", metaInfo)}).ExecuteAsPost(t, GraphqlURL)
	RequireNoGQLErrors(t, resp)
	var got struct{ QueryColumn []Column }
	require.NoError(t, json.Unmarshal(resp.Data, &got))
	require.Len(t, got.QueryColumn, 1)
	id := got.QueryColumn[0].ColID
	populate(t, `mutation { addTicket(input: [{title: "Ticket1", onColumn: {colID: "`+id+`"}}]) { numUids } }`,
		`{"set": [{"uid": "_:ticket1", "dgraph.type": "Ticket", "Ticket.onColumn": {"uid": "`+id+`"}, "Ticket.title": "Ticket1"}]}`)
}
