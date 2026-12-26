/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 * Modified for Kumigraph: adapted from dgraph-io/dgraph graphql/e2e/common/common.go and testutil/graphql.go
 * (commit 6c1f2b642395c6a7d61ac98668fa8d8585c33b55).
 */

package auth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"

	"github.com/livetocode/kumigraph/internal/x"
)

// GraphqlURL is the server under test.
var GraphqlURL string

type GraphQLParams struct {
	Query         string                 `json:"query"`
	OperationName string                 `json:"operationName"`
	Variables     map[string]interface{} `json:"variables"`
	Headers       http.Header            `json:"-"`
}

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

type UserSecret struct {
	Id      string `json:"id,omitempty"`
	ASecret string `json:"aSecret,omitempty"`
	OwnedBy string `json:"ownedBy,omitempty"`
}

func (params *GraphQLParams) ExecuteAsPost(t require.TestingT, url string) *GraphQLResponse {
	body, err := json.Marshal(params)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	for h := range params.Headers {
		req.Header.Set(h, params.Headers.Get(h))
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	res, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var result *GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &result))
	return result
}

func RequireNoGQLErrors(t *testing.T, resp *GraphQLResponse) {
	t.Helper()
	require.NotNil(t, resp)
	if resp.Errors != nil {
		t.Fatalf("required no GraphQL errors, but received: %s", resp.Errors.Error())
	}
}

func DeleteGqlType(
	t *testing.T,
	typeName string,
	filter map[string]interface{},
	expectedNumUids int,
	expectedErrors x.GqlErrorList) {

	deleteTypeParams := &GraphQLParams{
		Query: fmt.Sprintf(`mutation delete%s($filter: %sFilter!) {
            delete%s(filter: $filter) { msg numUids }
        }`, typeName, typeName, typeName),
		Variables: map[string]interface{}{"filter": filter},
	}

	gqlResponse := deleteTypeParams.ExecuteAsPost(t, GraphqlURL)
	if len(expectedErrors) == 0 {
		RequireNoGQLErrors(t, gqlResponse)

		var result map[string]interface{}
		err := json.Unmarshal(gqlResponse.Data, &result)
		require.NoError(t, err)

		deleteField := fmt.Sprintf(`delete%s`, typeName)
		deleteType := result[deleteField].(map[string]interface{})
		gotNumUids := int(deleteType["numUids"].(float64))
		require.Equal(t, expectedNumUids, gotNumUids,
			"numUids mismatch while deleting %s (filter: %v) want: %d, got: %d", typeName, filter,
			expectedNumUids, gotNumUids)
		if expectedNumUids == 0 {
			require.Equal(t, "No nodes were deleted", deleteType["msg"],
				"while deleting %s (filter: %v)", typeName, filter)
		} else {
			require.Equal(t, "Deleted", deleteType["msg"], "while deleting %s (filter: %v)",
				typeName, filter)
		}
	} else if diff := cmp.Diff(expectedErrors, gqlResponse.Errors); diff != "" {
		t.Errorf("errors mismatch (-want +got):\n%s", diff)
	}
}

// AuthMeta makes the tokens of the tests.
type AuthMeta struct {
	Key       any
	Method    jwt.SigningMethod
	Namespace string
	Header    string
	AuthVars  map[string]interface{}
}

// GetSignedToken returns a token that expires after a while, or never with -1.
func (a *AuthMeta) GetSignedToken(expireAfter time.Duration) (string, error) {
	claims := jwt.MapClaims{a.Namespace: a.AuthVars, "iss": "test"}
	if expireAfter != -1 {
		claims["exp"] = time.Now().Add(expireAfter).Unix()
	}
	return jwt.NewWithClaims(a.Method, claims).SignedString(a.Key)
}

func GetJWT(t *testing.T, user, role interface{}, metaInfo *AuthMeta) http.Header {
	metaInfo.AuthVars = map[string]interface{}{}
	if user != nil {
		metaInfo.AuthVars["USER"] = user
	}

	if role != nil {
		metaInfo.AuthVars["ROLE"] = role
	}

	jwtToken, err := metaInfo.GetSignedToken(300 * time.Second)
	require.NoError(t, err)

	h := make(http.Header)
	h.Add(metaInfo.Header, jwtToken)
	return h
}

func GetJWTWithNullUser(t *testing.T, role interface{}, metaInfo *AuthMeta) http.Header {
	metaInfo.AuthVars = map[string]interface{}{}
	metaInfo.AuthVars["USER"] = nil
	metaInfo.AuthVars["ROLE"] = role
	jwtToken, err := metaInfo.GetSignedToken(300 * time.Second)
	require.NoError(t, err)
	h := make(http.Header)
	h.Add(metaInfo.Header, jwtToken)
	return h
}

func GetJWTForInterfaceAuth(t *testing.T, user, role string, ans bool, metaInfo *AuthMeta) http.Header {
	metaInfo.AuthVars = map[string]interface{}{}
	if user != "" {
		metaInfo.AuthVars["USER"] = user
	}

	if role != "" {
		metaInfo.AuthVars["ROLE"] = role
	}

	metaInfo.AuthVars["ANS"] = ans

	jwtToken, err := metaInfo.GetSignedToken(300 * time.Second)
	require.NoError(t, err)
	h := make(http.Header)
	h.Add(metaInfo.Header, jwtToken)
	return h
}

func (twt *Tweets) DeleteByID(t *testing.T, user string, metaInfo *AuthMeta) {
	getParams := &GraphQLParams{
		Headers: GetJWT(t, user, "", metaInfo),
		Query: `
			mutation delTweets ($filter : TweetsFilter!){
			  	deleteTweets (filter: $filter) {
					numUids
			  	}
			}
		`,
		Variables: map[string]interface{}{"filter": map[string]interface{}{
			"id": map[string]interface{}{"eq": twt.Id},
		}},
	}
	gqlResponse := getParams.ExecuteAsPost(t, GraphqlURL)
	RequireNoGQLErrors(t, gqlResponse)
}

func (us *UserSecret) Delete(t *testing.T, user, role string, metaInfo *AuthMeta) {
	getParams := &GraphQLParams{
		Headers: GetJWT(t, user, role, metaInfo),
		Query: `
			mutation deleteUserSecret($ids: [ID!]) {
				deleteUserSecret(filter:{id:$ids}) {
					msg
				}
			}
		`,
		Variables: map[string]interface{}{"ids": []string{us.Id}},
	}
	gqlResponse := getParams.ExecuteAsPost(t, GraphqlURL)
	RequireNoGQLErrors(t, gqlResponse)
}
