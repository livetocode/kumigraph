/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 * Modified for Kumigraph: adapted from dgraph-io/dgraph graphql/e2e/common/error.go
 * (commit 6c1f2b642395c6a7d61ac98668fa8d8585c33b55).
 */

package compat

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/livetocode/kumigraph/internal/x"
)

type ErrorCase struct {
	Name         string
	GQLRequest   string
	GQLVariables string
	Errors       x.GqlErrorList
}

func graphQLCompletionOn(t *testing.T) {
	newCountry := addCountry(t, postExecutor)

	// delete the country's name.
	// The schema states type Country `{ ... name: String! ... }`
	// so a query error will be raised if we ask for the country's name in a
	// query.  Don't think a GraphQL update can do this ATM, so do through Dgraph.
	deleteCountryName(t, newCountry.ID)

	tests := [2]string{"name", "id name"}
	for _, test := range tests {
		t.Run(test, func(t *testing.T) {
			queryCountry := &GraphQLParams{
				Query: fmt.Sprintf(`query {queryCountry {%s}}`, test),
			}

			// Check that the error is valid
			gqlResponse := queryCountry.ExecuteAsPost(t, GraphqlURL)
			require.NotNil(t, gqlResponse.Errors)
			require.Equal(t, 1, len(gqlResponse.Errors))
			require.Contains(t, gqlResponse.Errors[0].Error(),
				"Non-nullable field 'name' (type String!) was not present"+
					" in result from Dgraph.")

			// Check that the result is valid
			var result, expected struct {
				QueryCountry []*country
			}
			err := json.Unmarshal([]byte(gqlResponse.Data), &result)
			require.NoError(t, err)
			require.Equal(t, 5, len(result.QueryCountry))
			expected.QueryCountry = []*country{
				{Name: "Angola"},
				{Name: "Bangladesh"},
				{Name: "India"},
				{Name: "Mozambique"},
				nil,
			}

			sort.Slice(result.QueryCountry, func(i, j int) bool {
				if result.QueryCountry[i] == nil {
					return false
				}
				return result.QueryCountry[i].Name < result.QueryCountry[j].Name
			})

			for i := range 4 {
				require.NotNil(t, result.QueryCountry[i])
				require.Equal(t, result.QueryCountry[i].Name, expected.QueryCountry[i].Name)
			}
			require.Nil(t, result.QueryCountry[4])
		})
	}

	cleanUp(t,
		[]*country{newCountry},
		[]*author{},
		[]*post{},
	)
}

func deepMutationErrors(t *testing.T) {
	executeRequest := postExecutor

	newCountry := addCountry(t, postExecutor)

	tcases := map[string]struct {
		set *country
		exp string
	}{
		"missing ID and XID": {
			set: &country{States: []*state{{Name: "NOT A VALID STATE"}}},
			exp: "couldn't rewrite mutation updateCountry because failed to rewrite" +
				" mutation payload because field xcode cannot be empty",
		},
		"ID not valid": {
			set: &country{States: []*state{{ID: "HI"}}},
			exp: "couldn't rewrite mutation updateCountry because failed to rewrite " +
				"mutation payload because ID argument (HI) was not able to be parsed",
		},
		"ID not found": {
			set: &country{States: []*state{{ID: "0x1"}}},
			exp: "couldn't rewrite mutation updateCountry because failed to rewrite mutation" +
				" payload because ID \"0x1\" isn't a State",
		},
		"XID not found": {
			set: &country{States: []*state{{Code: "NOT A VALID CODE"}}},
			exp: "couldn't rewrite mutation updateCountry because failed to rewrite mutation" +
				" payload because type State requires a value for field name, but no value" +
				" present",
		},
	}

	for name, tcase := range tcases {
		t.Run(name, func(t *testing.T) {
			updateCountryParams := &GraphQLParams{
				Query: `mutation updateCountry($id: ID!, $set: CountryPatch!) {
					updateCountry(input: {filter: {id: [$id]}, set: $set}) {
						country { id }
					}
				}`,
				Variables: map[string]interface{}{
					"id":  newCountry.ID,
					"set": tcase.set,
				},
			}

			gqlResponse := executeRequest(t, GraphqlURL, updateCountryParams)
			require.NotNil(t, gqlResponse.Errors)
			require.Equal(t, 1, len(gqlResponse.Errors))
			require.EqualError(t, gqlResponse.Errors[0], tcase.exp)
		})
	}

	cleanUp(t, []*country{newCountry}, []*author{}, []*post{})
}

// requestValidationErrors just makes sure we are catching validation failures.
// Mostly this is provided by an external lib, so just checking we hit common cases.
func requestValidationErrors(t *testing.T) {
	b, err := os.ReadFile("testdata/error_test.yaml")
	require.NoError(t, err, "Unable to read test file")

	var tests []ErrorCase
	err = yaml.Unmarshal(b, &tests)
	require.NoError(t, err, "Unable to unmarshal test cases from yaml.")

	for _, tcase := range tests {
		if strings.HasPrefix(tcase.Name, "subscription") {
			continue // out of scope
		}
		t.Run(tcase.Name, func(t *testing.T) {
			// -- Arrange --
			var vars map[string]interface{}
			if tcase.GQLVariables != "" {
				d := json.NewDecoder(strings.NewReader(tcase.GQLVariables))
				d.UseNumber()
				err := d.Decode(&vars)
				require.NoError(t, err)
			}
			test := &GraphQLParams{
				Query:     tcase.GQLRequest,
				Variables: vars,
			}
			gqlResponse := test.ExecuteAsPost(t, GraphqlURL)
			require.Nil(t, gqlResponse.Data)
			if diff := cmp.Diff(tcase.Errors, gqlResponse.Errors); diff != "" {
				t.Errorf("errors mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// notGeneratedAPIErrors check that the mutations and queries explicitly asked to be not
// generated using the generate directive are indeed not generated
func notGeneratedAPIErrors(t *testing.T) {
	// Add and update university
	universityID := addUniversity(t)
	updateUniversity(t, universityID)

	// Try querying, should throw error as query API is not generated
	query := `
		query {
			queryUniversity {
				name
			}
		}`
	params := &GraphQLParams{Query: query}
	gqlResponse := params.ExecuteAsPost(t, GraphqlURL)
	require.NotNil(t, gqlResponse.Errors)
	require.Nil(t, gqlResponse.Data, string(gqlResponse.Data))
	require.Equal(t, 1, len(gqlResponse.Errors))
	require.True(t, strings.Contains(gqlResponse.Errors[0].Message,
		"Cannot query field \"queryUniversity\" on type \"Query\"."))

	// Try deleting university, should throw error as delete API does not exist
	mutation := `
		mutation {
			deleteUniversity(filter: {}) {
				name
			}
		}`
	params = &GraphQLParams{Query: mutation}
	gqlResponse = params.ExecuteAsPost(t, GraphqlURL)
	require.NotNil(t, gqlResponse.Errors)
	require.Nil(t, gqlResponse.Data, string(gqlResponse.Data))
	require.Equal(t, 1, len(gqlResponse.Errors))
	require.True(t, strings.Contains(gqlResponse.Errors[0].Message,
		"Cannot query field \"deleteUniversity\" on type \"Mutation\"."))
}
