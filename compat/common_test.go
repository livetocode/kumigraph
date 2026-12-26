/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 * Modified for Kumigraph: adapted from dgraph-io/dgraph graphql/e2e/common/common.go
 * (commit 6c1f2b642395c6a7d61ac98668fa8d8585c33b55).
 */

package compat

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/golang/glog"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/schema"
)

// GraphqlURL is the server under test.
var GraphqlURL string

// GraphQLParams is parameters for constructing a GraphQL query - that's
// http POST with this body, or http GET with this in the query string.
//
// https://graphql.org/learn/serving-over-http/ says:
//
// POST
// ----
// 'A standard GraphQL POST request should use the application/json content type,
// and include a JSON-encoded body of the following form:
// {
// 	  "query": "...",
// 	  "operationName": "...",
// 	  "variables": { "myVariable": "someValue", ... }
// }
// operationName and variables are optional fields. operationName is only
// required if multiple operations are present in the query.'
//
//
// GET
// ---
//
// http://myapi/graphql?query={me{name}}
// "Query variables can be sent as a JSON-encoded string in an additional query parameter
// called variables. If the query contains several named operations, an operationName query
// parameter can be used to control which one should be executed."
//
// acceptGzip sends "Accept-Encoding: gzip" header to the server, which would return the
// response after gzip.
// gzipEncoding would compress the request to the server and add "Content-Encoding: gzip"
// header to the same.

type GraphQLParams struct {
	Query         string                    `json:"query"`
	OperationName string                    `json:"operationName"`
	Variables     map[string]interface{}    `json:"variables"`
	Extensions    *schema.RequestExtensions `json:"extensions,omitempty"`
	acceptGzip    bool
	gzipEncoding  bool
	Headers       http.Header
}

type requestExecutor func(t *testing.T, url string, params *GraphQLParams) *GraphQLResponse

// GraphQLResponse GraphQL response structure.
// see https://graphql.github.io/graphql-spec/June2018/#sec-Response
type GraphQLResponse struct {
	Data       json.RawMessage        `json:"data,omitempty"`
	Errors     x.GqlErrorList         `json:"errors,omitempty"`
	Extensions map[string]interface{} `json:"extensions,omitempty"`
}

type Tweets struct {
	Id        string `json:"id,omitempty"`
	Text      string `json:"text,omitempty"`
	Timestamp string `json:"timestamp,omitempty"`
	User      *User  `json:"user,omitempty"`
}

type User struct {
	Username string `json:"username,omitempty"`
	Age      uint64 `json:"age,omitempty"`
	IsPublic bool   `json:"isPublic,omitempty"`
	Disabled bool   `json:"disabled,omitempty"`
	Password string `json:"password,omitempty"`
}

type country struct {
	ID     string   `json:"id,omitempty"`
	Name   string   `json:"name,omitempty"`
	States []*state `json:"states,omitempty"`
}

type author struct {
	ID            string     `json:"id,omitempty"`
	Name          string     `json:"name,omitempty"`
	Qualification string     `json:"qualification,omitempty"`
	Dob           *time.Time `json:"dob,omitempty"`
	Reputation    float32    `json:"reputation,omitempty"`
	Country       *country   `json:"country,omitempty"`
	Posts         []*post    `json:"posts,omitempty"`
}

type user struct {
	Name     string `json:"name,omitempty"`
	Password string `json:"password,omitempty"`
}

type post struct {
	PostID      string    `json:"postID,omitempty"`
	Title       string    `json:"title,omitempty"`
	Text        string    `json:"text,omitempty"`
	Tags        []string  `json:"tags,omitempty"`
	Topic       string    `json:"topic,omitempty"`
	NumLikes    int       `json:"numLikes,omitempty"`
	NumViews    int64     `json:"numViews,omitempty"`
	IsPublished bool      `json:"isPublished,omitempty"`
	PostType    string    `json:"postType,omitempty"`
	Author      *author   `json:"author,omitempty"`
	Category    *category `json:"category,omitempty"`
}

type category struct {
	ID    string `json:"id,omitempty"`
	Name  string `json:"name,omitempty"`
	Posts []post `json:"posts,omitempty"`
}

type state struct {
	ID      string   `json:"id,omitempty"`
	Name    string   `json:"name,omitempty"`
	Code    string   `json:"xcode,omitempty"`
	Capital string   `json:"capital,omitempty"`
	Country *country `json:"country,omitempty"`
	Region  *region  `json:"region,omitempty"`
}

type region struct {
	ID       string    `json:"id,omitempty"`
	Name     string    `json:"name,omitempty"`
	District *district `json:"district,omitempty"`
}

type district struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type movie struct {
	ID       string      `json:"id,omitempty"`
	Name     string      `json:"name,omitempty"`
	Director []*director `json:"moviedirector,omitempty"`
}

// Ngram test struct definitions
type article struct {
	ID        string   `json:"id,omitempty"`
	Title     string   `json:"title,omitempty"`
	Summaries []string `json:"summaries,omitempty"`
}

type director struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type teacher struct {
	ID      string     `json:"id,omitempty"`
	Xid     string     `json:"xid,omitempty"`
	Name    string     `json:"name,omitempty"`
	Subject string     `json:"subject,omitempty"`
	Teaches []*student `json:"teaches,omitempty"`
}

type student struct {
	ID       string     `json:"id,omitempty"`
	Xid      string     `json:"xid,omitempty"`
	Name     string     `json:"name,omitempty"`
	TaughtBy []*teacher `json:"taughtBy,omitempty"`
}

type UserSecret struct {
	Id      string `json:"id,omitempty"`
	ASecret string `json:"aSecret,omitempty"`
	OwnedBy string `json:"ownedBy,omitempty"`
}

type Todo struct {
	Id    string `json:"id,omitempty"`
	Text  string `json:"text,omitempty"`
	Owner string `json:"owner,omitempty"`
}

// JSONEqGraphQL compares two JSON strings obtained from a /graphql response.
// To avoid issues, don't use space for indentation in expected input.
//
// The comparison requirements for JSON reported by /graphql are following:
//   - The key order matters in object comparison, i.e.
//     {"hello": "world", "foo": "bar"}
//     is not same as:
//     {"foo": "bar", "hello": "world"}
//   - A key missing in an object is not same as that key present with value null, i.e.
//     {"hello": "world"}
//     is not same as:
//     {"hello": "world", "foo": null}
//   - Integers that are out of the [-(2^53)+1, (2^53)-1] precision range supported by JSON RFC,
//     should still be encoded with full precision. i.e., the number 9007199254740993 ( = 2^53 + 1)
//     should not get encoded as 9007199254740992 ( = 2^53). This happens in Go's standard JSON
//     parser due to IEEE754 precision loss for floating point numbers.
//
// The above requirements are not satisfied by the standard require.JSONEq or CompareJSON
// methods.
// In order to satisfy all these requirements, this implementation just requires that the input
// strings be equal after removing `\r`, `\n`, `\t` whitespace characters from the inputs.
// TODO:
//
//	Find a better way to do this such that order isn't mandated in list comparison.
//	So that it is actually usable at places it is not used at present.
func JSONEqGraphQL(t *testing.T, expected, actual string) {
	expected = strings.ReplaceAll(expected, "\r", "")
	expected = strings.ReplaceAll(expected, "\n", "")
	expected = strings.ReplaceAll(expected, "\t", "")

	actual = strings.ReplaceAll(actual, "\r", "")
	actual = strings.ReplaceAll(actual, "\n", "")
	actual = strings.ReplaceAll(actual, "\t", "")

	require.Equal(t, expected, actual)
}

// RunAll runs all the test functions in this package as sub tests, by category.
func RunAll(t *testing.T) {
	r := &runner{t: t}
	r.category = "admin"
	r.run("admin", admin)
	r.run("health", health)
	r.run("partial health", partialHealth)
	r.run("alias should work in admin", adminAlias)
	r.run("state", adminState)
	r.run("propagate client remote ip", clientInfoLogin)

	r.category = "schema"
	r.run("graphql descriptions", graphQLDescriptions)
	r.category = "header"
	r.run("touched uids header", touchedUidsHeader)
	r.run("cache-control header", cacheControlHeader)

	r.category = "encoding"
	r.run("gzip compression", gzipCompression)
	r.run("gzip compression header", gzipCompressionHeader)
	r.run("gzip compression no header", gzipCompressionNoHeader)

	r.category = "query"
	r.run("get request", getRequest)
	r.run("get query empty variable", getQueryEmptyVariable)
	r.run("post request with application/graphql", queryApplicationGraphQl)
	r.run("query by type", queryByType)
	r.run("uid alias", uidAlias)
	r.run("order at root", orderAtRoot)
	r.run("page at root", pageAtRoot)
	r.run("regexp", regExp)
	r.run("multiple search indexes", multipleSearchIndexes)
	r.run("multiple search indexes wrong field", multipleSearchIndexesWrongField)
	r.run("hash search", hashSearch)
	r.run("in filter", inFilterOnString)
	r.run("in filter on Int", inFilterOnInt)
	r.run("in filter on Float", inFilterOnFloat)
	r.run("in filter on DateTime", inFilterOnDateTime)
	r.run("between filter", betweenFilter)
	r.run("deep between filter", deepBetweenFilter)
	r.run("deep filter", deepFilter)
	r.run("deep has filter", deepHasFilter)
	r.run("many queries", manyQueries)
	r.run("query order at root", queryOrderAtRoot)
	r.run("queries with error", queriesWithError)
	r.run("date filters", dateFilters)
	r.run("float filters", floatFilters)
	r.run("has filters", hasFilters)
	r.run("has filter on list of fields", hasFilterOnListOfFields)
	r.run("Int filters", int32Filters)
	r.run("Int64 filters", int64Filters)
	r.run("boolean filters", booleanFilters)
	r.run("term filters", termFilters)
	r.run("full text filters", fullTextFilters)
	r.run("string exact filters", stringExactFilters)
	r.run("scalar list filters", scalarListFilters)
	r.run("skip directive", skipDirective)
	r.run("include directive", includeDirective)
	r.run("include and skip directive", includeAndSkipDirective)
	r.run("query by mutliple ids", queryByMultipleIds)
	r.run("enum filter", enumFilter)
	r.run("default enum filter", defaultEnumFilter)
	r.run("query by multiple invalid ids", queryByMultipleInvalidIds)
	r.run("ngram filters", ngramFilters)
	r.run("ngram stemming", ngramStemming)
	r.run("ngram stop words", ngramStopWords)
	r.run("ngram array fields", ngramArrayFields)
	r.run("ngram case insensitive", ngramCaseInsensitive)
	r.run("ngram compound words", ngramCompoundWords)
	r.run("ngram linguistic variations", ngramLinguisticVariations)
	r.run("query typename", queryTypename)
	r.run("query nested typename", queryNestedTypename)
	r.run("typename for interface", typenameForInterface)
	r.run("query only typename", queryOnlyTypename)
	r.run("query nested only typename", querynestedOnlyTypename)
	r.run("test onlytypename for interface types", onlytypenameForInterface)
	r.run("entities Query on extended type with key field of type String", entitiesQueryWithKeyFieldOfTypeString)
	r.run("entities Query on extended type with key field of type Int", entitiesQueryWithKeyFieldOfTypeInt)

	r.run("get state by xid", getStateByXid)
	r.run("get state without args", getStateWithoutArgs)
	r.run("get state by both xid and uid", getStateByBothXidAndUid)
	r.run("query state by xid", queryStateByXid)
	r.run("query state by xid regex", queryStateByXidRegex)
	r.run("multiple operations", multipleOperations)
	r.run("query post with author", queryPostWithAuthor)
	r.run("queries have extensions", queriesHaveExtensions)
	r.run("queries with debug flag have dql query in extensions", queriesWithDebugFlagHaveDQLQueryInExtensions)
	r.run("queries have touched_uids even if there are GraphQL errors", erroredQueriesHaveTouchedUids)
	r.run("alias works for queries", queryWithAlias)
	r.run("multiple aliases for same field in query", queryWithMultipleAliasOfSameField)
	r.run("cascade directive", queryWithCascade)
	r.run("filter in queries with array for AND/OR", filterInQueriesWithArrayForAndOr)
	r.run("query geo near filter", queryGeoNearFilter)
	r.run("persisted query", persistedQuery)
	r.run("query aggregate without filter", queryAggregateWithoutFilter)
	r.run("query aggregate with filter", queryAggregateWithFilter)
	r.run("query aggregate on empty data", queryAggregateOnEmptyData)
	r.run("query aggregate on empty scalar data", queryAggregateOnEmptyData2)
	r.run("query aggregate with alias", queryAggregateWithAlias)
	r.run("query aggregate with repeated fields", queryAggregateWithRepeatedFields)
	r.run("query aggregate at child level", queryAggregateAtChildLevel)
	r.run("query aggregate at child level with filter", queryAggregateAtChildLevelWithFilter)
	r.run("query aggregate at child level with empty data", queryAggregateAtChildLevelWithEmptyData)
	r.run("query aggregate at child level on empty scalar data", queryAggregateOnEmptyData3)
	r.run("query aggregate at child level with multiple alias", queryAggregateAtChildLevelWithMultipleAlias)
	r.run("query aggregate at child level with repeated fields", queryAggregateAtChildLevelWithRepeatedFields)
	r.run("query aggregate and other fields at child level", queryAggregateAndOtherFieldsAtChildLevel)
	r.run("query at child level with multiple alias on scalar field", queryChildLevelWithMultipleAliasOnScalarField)
	r.run("checkUserPassword query", passwordTest)
	r.run("query id directive with int", idDirectiveWithInt)
	r.run("query id directive with int64", idDirectiveWithInt64)
	r.run("query filter ID values coercion to List", queryFilterWithIDInputCoercion)
	r.run("query multiple language Fields", queryMultipleLangFields)
	r.run("query @id field with interface arg on interface", queryWithIDFieldAndInterfaceArg)

	r.category = "mutation"
	r.run("add mutation", addMutation)
	r.run("update mutation by ids", updateMutationByIds)
	r.run("update mutation by name", updateMutationByName)
	r.run("update mutation by name no match", updateMutationByNameNoMatch)
	r.run("update delete", updateRemove)
	r.run("filter in update", filterInUpdate)
	r.run("selection in add object", testSelectionInAddObject)
	r.run("delete mutation with multiple ids", deleteMutationWithMultipleIds)
	r.run("delete mutation with single id", deleteMutationWithSingleID)
	r.run("delete mutation by name", deleteMutationByName)
	r.run("delete mutation removes references", deleteMutationReferences)
	r.run("add mutation updates references", addMutationReferences)
	r.run("update set mutation updates references", updateMutationReferences)
	r.run("delete wrong id", deleteWrongID)
	r.run("many mutations", manyMutations)
	r.run("mutations with deep filter", mutationWithDeepFilter)
	r.run("many mutations with query error", manyMutationsWithQueryError)
	r.run("query interface after add mutation", queryInterfaceAfterAddMutation)
	r.run("add mutation with xid", addMutationWithXID)
	r.run("deep mutations", deepMutations)
	r.run("add multiple mutations", testMultipleMutations)
	r.run("deep XID mutations", deepXIDMutations)
	r.run("three level xid", testThreeLevelXID)
	r.run("nested add mutation with multiple linked lists and @hasInverse",
		nestedAddMutationWithMultipleLinkedListsAndHasInverse)
	r.run("add mutation with @hasInverse overrides correctly", addMutationWithHasInverseOverridesCorrectly)
	r.run("error in multiple mutations", addMultipleMutationWithOneError)
	r.run("dgraph directive with reverse edge adds data correctly",
		addMutationWithReverseDgraphEdge)
	r.run("numUids test", testNumUids)
	r.run("empty delete", mutationEmptyDelete)
	r.run("duplicate xid in single mutation", deepMutationDuplicateXIDsSameObjectTest)
	r.run("query typename in mutation", queryTypenameInMutation)
	r.run("ensure alias in mutation payload", ensureAliasInMutationPayload)
	r.run("mutations have extensions", mutationsHaveExtensions)
	r.run("alias works for mutations", mutationsWithAlias)
	r.run("three level deep", threeLevelDeepMutation)
	r.run("update mutation without set & remove", updateMutationTestsWithDifferentSetRemoveCases)
	r.run("Input coercing for int64 type", int64BoundaryTesting)
	r.run("List of integers", intWithList)
	r.run("Check cascade with mutation without ID field", checkCascadeWithMutationWithoutIDField)
	r.run("Geo - Point type", mutationPointType)
	r.run("Geo - Polygon type", mutationPolygonType)
	r.run("Geo - MultiPolygon type", mutationMultiPolygonType)
	r.run("filter in mutations with array for AND/OR", filterInMutationsWithArrayForAndOr)
	r.run("filter in update mutations with array for AND/OR", filterInUpdateMutationsWithFilterAndOr)
	r.run("mutation id directive with int", idDirectiveWithIntMutation)
	r.run("mutation id directive with int64", idDirectiveWithInt64Mutation)
	r.run("add mutation on extended type with field of ID type as key field", addMutationOnExtendedTypeWithIDasKeyField)
	r.run("add mutation with deep extended type objects", addMutationWithDeepExtendedTypeObjects)
	r.run("three level double XID mutation", threeLevelDoubleXID)
	r.run("two levels linked to one XID", twoLevelsLinkedToXID)
	r.run("cyclically linked mutation", cyclicMutation)
	r.run("parallel mutations", parallelMutations)
	r.run("input coercion to list", inputCoerciontoList)
	r.run("multiple external Id's tests", multipleXidsTests)
	r.run("Upsert Mutation Tests", upsertMutationTests)
	r.run("Update language tag fields", updateLangTagFields)
	r.run("mutation with @id field and interface arg", addMutationWithIDFieldHavingInterfaceArg)
	r.run("xid update and nullable tests", xidUpdateAndNullableTests)

	r.category = "error"
	r.run("graphql completion on", graphQLCompletionOn)
	r.run("request validation errors", requestValidationErrors)
	r.run("panic catcher", panicCatcher)
	r.run("deep mutation errors", deepMutationErrors)
	r.run("not generated query, mutation using generate directive", notGeneratedAPIErrors)

	r.category = "fragment"
	r.run("fragment in mutation", fragmentInMutation)
	r.run("fragment in query", fragmentInQuery)
	r.run("fragment in query on Interface", fragmentInQueryOnInterface)
	r.run("fragment in query on union", fragmentInQueryOnUnion)
	r.run("fragment in query on Object", fragmentInQueryOnObject)

	r.category = "lambda"
	r.run("lambda on type field", lambdaOnTypeField)
	r.run("lambda on interface field", lambdaOnInterfaceField)
	r.run("lambda on query using dql", lambdaOnQueryUsingDql)
	r.run("lambda on mutation using graphql", lambdaOnMutationUsingGraphQL)
	r.run("lambda on query with no unique parents", lambdaOnQueryWithNoUniqueParents)
	r.run("query lambda field in a mutation with duplicate @id", lambdaInMutationWithDuplicateId)
	r.run("lambda with apollo federation", lambdaWithApolloFederation)
	r.run("lambdaOnMutate hooks", lambdaOnMutateHooks)
}

func gunzipData(data []byte) ([]byte, error) {
	b := bytes.NewBuffer(data)

	r, err := gzip.NewReader(b)
	if err != nil {
		return nil, err
	}

	var resB bytes.Buffer
	if _, err := resB.ReadFrom(r); err != nil {
		return nil, err
	}
	return resB.Bytes(), nil
}

func gzipData(data []byte) ([]byte, error) {
	var b bytes.Buffer
	gz, err := gzip.NewWriterLevel(&b, gzip.BestSpeed)
	x.Check(err)

	if _, err := gz.Write(data); err != nil {
		return nil, err
	}

	if err := gz.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// This tests that if a request has gzip header but the body is
// not compressed, then it should return an error
func gzipCompressionHeader(t *testing.T) {
	queryCountry := &GraphQLParams{
		Query: `query {
			queryCountry {
				name
			}
		}`,
	}

	req, err := queryCountry.CreateGQLPost(GraphqlURL)
	require.NoError(t, err)

	req.Header.Set("Content-Encoding", "gzip")

	resData, err := RunGQLRequest(req)
	require.NoError(t, err)

	var result *GraphQLResponse
	err = json.Unmarshal(resData, &result)
	require.NoError(t, err)
	require.NotNil(t, result.Errors)
	require.Contains(t, result.Errors[0].Message, "Unable to parse gzip")
}

// This tests that if a req's body is compressed but the
// header is not present, then it should return an error
func gzipCompressionNoHeader(t *testing.T) {
	queryCountry := &GraphQLParams{
		Query: `query {
			queryCountry {
				name
			}
		}`,
		gzipEncoding: true,
	}

	req, err := queryCountry.CreateGQLPost(GraphqlURL)
	require.NoError(t, err)

	req.Header.Del("Content-Encoding")
	resData, err := RunGQLRequest(req)
	require.NoError(t, err)

	var result *GraphQLResponse
	err = json.Unmarshal(resData, &result)
	require.NoError(t, err)
	require.NotNil(t, result.Errors)
	require.Contains(t, result.Errors[0].Message, "Not a valid GraphQL request body")
}

func getRequest(t *testing.T) {
	add(t, getExecutor)
}

func getQueryEmptyVariable(t *testing.T) {
	queryCountry := &GraphQLParams{
		Query: `query {
			queryCountry {
				name
			}
		}`,
	}
	req, err := queryCountry.createGQLGet(GraphqlURL)
	require.NoError(t, err)

	q := req.URL.Query()
	q.Del("variables")
	req.URL.RawQuery = q.Encode()

	res := queryCountry.Execute(t, req)
	RequireNoGQLErrors(t, res)
}

// Execute takes a HTTP request from either ExecuteAsPost or ExecuteAsGet
// and executes the request
func (params *GraphQLParams) Execute(t require.TestingT, req *http.Request) *GraphQLResponse {
	for h := range params.Headers {
		req.Header.Set(h, params.Headers.Get(h))
	}
	res, err := RunGQLRequest(req)
	require.NoError(t, err)

	var result *GraphQLResponse
	if params.acceptGzip {
		res, err = gunzipData(res)
		require.NoError(t, err)
		require.Contains(t, req.Header.Get("Accept-Encoding"), "gzip")
	}
	err = json.Unmarshal(res, &result)
	require.NoError(t, err)

	return result
}

// ExecuteAsPost builds a HTTP POST request from the GraphQL input structure
// and executes the request to url.
func (params *GraphQLParams) ExecuteAsPost(t require.TestingT, url string) *GraphQLResponse {
	req, err := params.CreateGQLPost(url)
	require.NoError(t, err)

	return params.Execute(t, req)
}

// ExecuteAsPostApplicationGraphql builds an HTTP Post with type application/graphql
// Note, variables are not allowed
func (params *GraphQLParams) ExecuteAsPostApplicationGraphql(t *testing.T, url string) *GraphQLResponse {
	require.Empty(t, params.Variables)

	req, err := params.createApplicationGQLPost(url)
	require.NoError(t, err)

	return params.Execute(t, req)
}

// ExecuteAsGet builds a HTTP GET request from the GraphQL input structure
// and executes the request to url.
func (params *GraphQLParams) ExecuteAsGet(t *testing.T, url string) *GraphQLResponse {
	req, err := params.createGQLGet(url)
	require.NoError(t, err)

	return params.Execute(t, req)
}

func getExecutor(t *testing.T, url string, params *GraphQLParams) *GraphQLResponse {
	return params.ExecuteAsGet(t, url)
}

func postExecutor(t *testing.T, url string, params *GraphQLParams) *GraphQLResponse {
	return params.ExecuteAsPost(t, url)
}

func (params *GraphQLParams) createGQLGet(url string) (*http.Request, error) {
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	q := req.URL.Query()
	q.Add("query", params.Query)
	q.Add("operationName", params.OperationName)

	variableString, err := json.Marshal(params.Variables)
	if err != nil {
		return nil, err
	}
	q.Add("variables", string(variableString))

	req.URL.RawQuery = q.Encode()
	if params.acceptGzip {
		req.Header.Set("Accept-Encoding", "gzip")
	}
	return req, nil
}

func (params *GraphQLParams) buildPostRequest(url string, body []byte, contentType string) (*http.Request, error) {
	var err error
	if params.gzipEncoding {
		if body, err = gzipData(body); err != nil {
			return nil, err
		}
	}

	req, err := http.NewRequest("POST", url, bytes.NewBuffer(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if params.gzipEncoding {
		req.Header.Set("Content-Encoding", "gzip")
	}

	if params.acceptGzip {
		req.Header.Set("Accept-Encoding", "gzip")
	}

	return req, nil
}

func (params *GraphQLParams) CreateGQLPost(url string) (*http.Request, error) {
	body, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}

	return params.buildPostRequest(url, body, "application/json")
}

func (params *GraphQLParams) createApplicationGQLPost(url string) (*http.Request, error) {
	return params.buildPostRequest(url, []byte(params.Query), "application/graphql")
}

// RunGQLRequest runs a HTTP GraphQL request and returns the data or any errors.
func RunGQLRequest(req *http.Request) ([]byte, error) {
	client := &http.Client{Timeout: 200 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	// GraphQL server should always return OK, even when there are errors
	if status := resp.StatusCode; status != http.StatusOK {
		return nil, errors.Errorf("unexpected status code: %v", status)
	}

	if strings.ToLower(resp.Header.Get("Content-Type")) != "application/json" {
		return nil, errors.Errorf("unexpected content type: %v", resp.Header.Get("Content-Type"))
	}

	if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		return nil, errors.Errorf("cors headers weren't set in response")
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			glog.Warningf("error closing body: %v", err)
		}
	}()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.Errorf("unable to read response body: %v", err)
	}

	return body, nil
}

func requireUID(t *testing.T, uid string) {
	_, err := strconv.ParseUint(uid, 0, 64)
	require.NoError(t, err)
}

func RequireNoGQLErrors(t *testing.T, resp *GraphQLResponse) {
	require.NotNil(t, resp)
	if resp.Errors != nil {
		t.Logf("required no GraphQL errors, but received: %s\n", resp.Errors.Error())
		debug.PrintStack()
		t.FailNow()
	}
}

func (gqlRes *GraphQLResponse) RequireNoGQLErrors(t *testing.T) {
	RequireNoGQLErrors(t, gqlRes)
}
