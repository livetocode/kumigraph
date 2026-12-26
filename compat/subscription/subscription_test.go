/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 * Modified for Kumigraph: from dgraph-io/dgraph graphql/e2e/subscription/subscription_test.go (commit
 * 6c1f2b642395c6a7d61ac98668fa8d8585c33b55). Each test has its own server; without DQL and the counters of Dgraph.
 */

package subscription

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/livetocode/kumigraph/schema"
)

const (
	sch = `
	type Product @withSubscription {
		productID: ID!
		name: String @search(by: [term])
		reviews: [Review] @hasInverse(field: about)
	}

	type Customer  {
		username: String! @id @search(by: ["hash", "regexp"])
		reviews: [Review] @hasInverse(field: by)
	}

	type Review {
		id: ID!
		about: Product!
		by: Customer!
		comment: String @search(by: [fulltext])
		rating: Int @search
	}
	`
	schAuth = `
	type Todo @withSubscription @auth(
    	query: { rule: """
    		query ($USER: String!) {
    			queryTodo(filter: { owner: { eq: $USER } } ) {
    				__typename
    			}
   			}"""
     	}
   ){
        id: ID!
    	text: String! @search(by: [term])
     	owner: String! @search(by: [hash])
   }
# Dgraph.Authorization {"VerificationKey":"secret-long-enough","Header":"Authorization","Namespace":"https://dgraph.io","Algo":"HS256"}
`
	subExp       = 3 * time.Second
	pollInterval = time.Second
)

func TestSubscription(t *testing.T) {
	var subscriptionResp GraphQLResponse

	s := start(t, sch)

	add := &GraphQLParams{
		Query: `mutation {
			addProduct(input: [
			  { name: "sanitizer"}
			]) {
			  product {
				productID
				name
			  }
			}
		  }`,
	}
	addResult := add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	subscriptionClient, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryProduct{
			  name
			}
		  }`,
	}, `{}`)
	require.NoError(t, err)
	res, err := subscriptionClient.RecvMsg()
	require.NoError(t, err)

	require.NoError(t, json.Unmarshal(res, &subscriptionResp))
	RequireNoGQLErrors(t, &subscriptionResp)

	require.JSONEq(t, `{"queryProduct":[{"name":"sanitizer"}]}`, string(subscriptionResp.Data))

	// Update the product to get the latest update.
	add = &GraphQLParams{
		Query: `mutation{
			updateProduct(input:{filter:{name:{allofterms:"sanitizer"}}, set:{name:"mask"}},){
			  product{
				name
			  }
			}
		  }
		  `,
	}
	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	res, err = subscriptionClient.RecvMsg()
	require.NoError(t, err)

	// makes sure that the we have a fresh instance to unmarshal to, otherwise there may be things
	// from the previous unmarshal
	subscriptionResp = GraphQLResponse{}
	require.NoError(t, json.Unmarshal(res, &subscriptionResp))
	RequireNoGQLErrors(t, &subscriptionResp)

	// Check the latest update.
	require.JSONEq(t, `{"queryProduct":[{"name":"mask"}]}`, string(subscriptionResp.Data))

	// Change schema to terminate subscription..
	s.update(t, schAuth)
	time.Sleep(pollInterval)
	res, err = subscriptionClient.RecvMsg()
	require.NoError(t, err)
	require.Nil(t, res)
}

func TestSubscriptionAuth(t *testing.T) {
	s := start(t, schAuth)

	metaInfo := &AuthMeta{
		PublicKey: "secret-long-enough",
		Namespace: "https://dgraph.io",
		Algo:      "HS256",
		Header:    "Authorization",
	}
	metaInfo.AuthVars = map[string]interface{}{
		"USER": "jatin",
		"ROLE": "USER",
	}

	add := &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "GraphQL is exciting!!",
                  owner : "jatin"}
               ])
             {
               todo{
                    text
                    owner
               }
           }
         }`,
	}

	addResult := add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	jwtToken, err := metaInfo.GetSignedToken("secret-long-enough", subExp)
	require.NoError(t, err)

	payload := fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	subscriptionClient, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err := subscriptionClient.RecvMsg()
	require.NoError(t, err)

	var resp GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"jatin","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))

	// Add a TODO for alice which should not be visible in the update because JWT belongs to
	// Jatin
	add = &GraphQLParams{
		Query: `mutation{
				 addTodo(input: [
					{text : "Dgraph is awesome!!",
					 owner : "alice"}
				  ])
				{
				  todo {
					   text
					   owner
				  }
			  }
			}`,
	}
	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)

	// Add another TODO for jatin which we should get in the latest update.
	add = &GraphQLParams{
		Query: `mutation{
	         addTodo(input: [
	            {text : "Dgraph is awesome!!",
	             owner : "jatin"}
	          ])
	        {
	          todo {
	               text
	               owner
	          }
	      }
	    }`,
	}

	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	res, err = subscriptionClient.RecvMsg()
	require.NoError(t, err)

	require.NoError(t, json.Unmarshal(res, &resp))
	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo": [
	 {
	   "owner": "jatin",
	   "text": "GraphQL is exciting!!"
	 },
	{
	   "owner" : "jatin",
	   "text" : "Dgraph is awesome!!"
	}]}`, string(resp.Data))

	// Terminate Subscription
	subscriptionClient.Terminate()
}

func TestSubscriptionWithAuthShouldExpireWithJWT(t *testing.T) {
	s := start(t, schAuth)

	metaInfo := &AuthMeta{
		PublicKey: "secret-long-enough",
		Namespace: "https://dgraph.io",
		Algo:      "HS256",
		Header:    "Authorization",
	}
	metaInfo.AuthVars = map[string]interface{}{
		"USER": "bob",
		"ROLE": "USER",
	}

	add := &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "GraphQL is exciting!!",
                  owner : "bob"}
               ])
             {
               todo{
                    text
                    owner
               }
           }
         }`,
	}

	addResult := add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	jwtToken, err := metaInfo.GetSignedToken("secret-long-enough", subExp)
	require.NoError(t, err)

	payload := fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	subscriptionClient, err := NewGraphQLSubscription(s.url,
		&schema.Request{
			Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
		}, payload)
	require.NoError(t, err)

	res, err := subscriptionClient.RecvMsg()
	require.NoError(t, err)

	var resp GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"bob","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))

	// Wait for JWT to expire.
	time.Sleep(subExp)

	// Add another TODO for bob but this should not be visible as the subscription should have
	// ended.
	add = &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "Dgraph is exciting!!",
                  owner : "bob"}
               ])
             {
               todo{
                    text
                    owner
               }
           }
         }`,
	}

	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	res, err = subscriptionClient.RecvMsg()
	require.NoError(t, err)
	require.Nil(t, res)
	// Terminate Subscription
	subscriptionClient.Terminate()
}

func TestSubscriptionAuthWithoutExpiry(t *testing.T) {
	s := start(t, schAuth)

	metaInfo := &AuthMeta{
		PublicKey: "secret-long-enough",
		Namespace: "https://dgraph.io",
		Algo:      "HS256",
		Header:    "Authorization",
	}
	metaInfo.AuthVars = map[string]interface{}{
		"USER": "jatin",
		"ROLE": "USER",
	}

	add := &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "GraphQL is exciting!!",
                  owner : "jatin"}
               ])
             {
               todo{
                    text
                    owner
               }
           }
         }`,
	}

	addResult := add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)

	jwtToken, err := metaInfo.GetSignedToken("secret-long-enough", -1)
	require.NoError(t, err)

	payload := fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	subscriptionClient, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err := subscriptionClient.RecvMsg()
	require.NoError(t, err)

	var resp GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"jatin","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))
}

func TestSubscriptionAuth_SameQueryAndClaimsButDifferentExpiry_ShouldExpireIndependently(t *testing.T) {
	s := start(t, schAuth)

	metaInfo := &AuthMeta{
		PublicKey: "secret-long-enough",
		Namespace: "https://dgraph.io",
		Algo:      "HS256",
		Header:    "Authorization",
	}
	metaInfo.AuthVars = map[string]interface{}{
		"USER": "jatin",
		"ROLE": "USER",
	}

	add := &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "GraphQL is exciting!!",
                  owner : "jatin"}
               ])
             {
               todo{
                    text
                    owner
               }
           }
         }`,
	}

	addResult := add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	jwtToken, err := metaInfo.GetSignedToken("secret-long-enough", subExp)
	require.NoError(t, err)

	// first subscription
	payload := fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	subscriptionClient, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err := subscriptionClient.RecvMsg()
	require.NoError(t, err)

	var resp GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &resp))
	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"jatin","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))

	// 2nd subscription
	jwtToken, err = metaInfo.GetSignedToken("secret-long-enough", 2*subExp)
	require.NoError(t, err)
	payload = fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	subscriptionClient1, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res, &resp))
	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"jatin","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))

	// Wait for JWT to expire for first subscription.
	time.Sleep(subExp)

	// Add another TODO for jatin for which 1st subscription shouldn't get updates.
	add = &GraphQLParams{
		Query: `mutation{
	         addTodo(input: [
	            {text : "Dgraph is awesome!!",
	             owner : "jatin"}
	          ])
	        {
	          todo {
	               text
	               owner
	          }
	      }
	    }`,
	}
	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	res, err = subscriptionClient.RecvMsg()
	require.NoError(t, err)
	require.Nil(t, res) // 1st subscription should get the empty response as subscription has expired.

	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res, &resp))
	RequireNoGQLErrors(t, &resp)
	// 2nd one still running and should get the  update
	require.JSONEq(t, `{"queryTodo": [
	 {
	   "owner": "jatin",
	   "text": "GraphQL is exciting!!"
	 },
	{
	   "owner" : "jatin",
	   "text" : "Dgraph is awesome!!"
	}]}`, string(resp.Data))

	// add extra delay for 2nd subscription to timeout
	time.Sleep(subExp)
	// Add another TODO for jatin for which 2nd subscription shouldn't get update.
	add = &GraphQLParams{
		Query: `mutation{
	         addTodo(input: [
	            {text : "Graph Database is the future!!",
	             owner : "jatin"}
	          ])
	        {
	          todo {
	               text
	               owner
	          }
	      }
	    }`,
	}
	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	// 2nd subscription should get the empty response as subscription has expired.
	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.Nil(t, res)
}

func TestSubscriptionAuth_SameQueryDifferentClaimsAndExpiry_ShouldExpireIndependently(t *testing.T) {
	s := start(t, schAuth)

	metaInfo := &AuthMeta{
		PublicKey: "secret-long-enough",
		Namespace: "https://dgraph.io",
		Algo:      "HS256",
		Header:    "Authorization",
	}
	metaInfo.AuthVars = map[string]interface{}{
		"USER": "jatin",
		"ROLE": "USER",
	}
	// for user jatin
	add := &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "GraphQL is exciting!!",
                  owner : "jatin"}
               ])
             {
               todo{
                    text
                    owner
               }
           }
         }`,
	}

	addResult := add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	jwtToken, err := metaInfo.GetSignedToken("secret-long-enough", subExp)
	require.NoError(t, err)

	// first subscription
	payload := fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	subscriptionClient, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err := subscriptionClient.RecvMsg()
	require.NoError(t, err)

	var resp GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"jatin","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))

	// for user pawan
	add = &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "GraphQL is exciting!!",
                  owner : "pawan"}
               ])
             {
               todo {
                    text
                    owner
               }
           }
         }`,
	}

	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	// 2nd subscription
	metaInfo.AuthVars["USER"] = "pawan"
	jwtToken, err = metaInfo.GetSignedToken("secret-long-enough", 2*subExp)
	require.NoError(t, err)
	payload = fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	subscriptionClient1, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"pawan","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))

	// Wait for JWT to expire for 1st subscription.
	time.Sleep(subExp)

	// Add another TODO for jatin for which 1st subscription shouldn't get updates.
	add = &GraphQLParams{
		Query: `mutation{
	         addTodo(input: [
	            {text : "Dgraph is awesome!!",
	             owner : "jatin"}
	          ])
	        {
	          todo {
	               text
	               owner
	          }
	      }
	    }`,
	}
	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)
	// 1st subscription should get the empty response as subscription has expired
	res, err = subscriptionClient.RecvMsg()
	require.NoError(t, err)
	require.Nil(t, res)

	// Add another TODO for pawan which we should get in the latest update of 2nd subscription.
	add = &GraphQLParams{
		Query: `mutation{
	         addTodo(input: [
	            {text : "Dgraph is awesome!!",
	             owner : "pawan"}
	          ])
	        {
	          todo {
	               text
	               owner
	          }
	      }
	    }`,
	}
	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res, &resp))
	RequireNoGQLErrors(t, &resp)
	// 2nd one still running and should get the  update
	require.JSONEq(t, `{"queryTodo": [
	 {
	   "owner": "pawan",
	   "text": "GraphQL is exciting!!"
	 },
	{
	   "owner" : "pawan",
	   "text" : "Dgraph is awesome!!"
	}]}`, string(resp.Data))

	// add delay for 2nd subscription  to timeout
	// Wait for JWT to expire.
	time.Sleep(subExp)
	// Add another TODO for pawan for which 2nd subscription shouldn't get updates.
	add = &GraphQLParams{
		Query: `mutation{
	         addTodo(input: [
	            {text : "Graph Database is the future!!",
	             owner : "pawan"}
	          ])
	        {
	          todo {
	               text
	               owner
	          }
	      }
	    }`,
	}

	addResult = add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	// 2nd subscription should get the empty response as subscription has expired
	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.Nil(t, res)
}

func TestSubscriptionAuthHeaderCaseInsensitive(t *testing.T) {
	s := start(t, schAuth)

	metaInfo := &AuthMeta{
		PublicKey: "secret-long-enough",
		Namespace: "https://dgraph.io",
		Algo:      "HS256",
		Header:    "authorization",
	}
	metaInfo.AuthVars = map[string]interface{}{
		"USER": "jatin",
		"ROLE": "USER",
	}

	add := &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "GraphQL is exciting!!",
                  owner : "jatin"}
               ])
             {
               todo{
                    text
                    owner
               }
           }
         }`,
	}

	addResult := add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)

	jwtToken, err := metaInfo.GetSignedToken("secret-long-enough", -1)
	require.NoError(t, err)

	payload := fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	subscriptionClient, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err := subscriptionClient.RecvMsg()
	require.NoError(t, err)

	var resp GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"jatin","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))

	// Terminate Subscriptions
	subscriptionClient.Terminate()
}

func TestSubscriptionAuth_MultiSubscriptionResponses(t *testing.T) {
	// Upload schema
	s := start(t, schAuth)

	metaInfo := &AuthMeta{
		PublicKey: "secret-long-enough",
		Namespace: "https://dgraph.io",
		Algo:      "HS256",
		Header:    "Authorization",
	}
	metaInfo.AuthVars = map[string]interface{}{
		"USER": "jatin",
		"ROLE": "USER",
	}

	jwtToken, err := metaInfo.GetSignedToken("secret-long-enough", -1)
	require.NoError(t, err)

	payload := fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	// first Subscription
	subscriptionClient, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err := subscriptionClient.RecvMsg()
	require.NoError(t, err)

	var resp GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[]}`,
		string(resp.Data))
	// Terminate subscription and wait for poll interval before starting new subscription
	subscriptionClient.Terminate()
	time.Sleep(pollInterval)

	jwtToken, err = metaInfo.GetSignedToken("secret-long-enough", 3*time.Second)
	require.NoError(t, err)

	payload = fmt.Sprintf(`{"Authorization": "%s"}`, jwtToken)
	// Second Subscription
	subscriptionClient1, err := NewGraphQLSubscription(s.url, &schema.Request{
		Query: `subscription{
			queryTodo{
                owner
                text
			}
		}`,
	}, payload)
	require.NoError(t, err)

	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[]}`,
		string(resp.Data))

	add := &GraphQLParams{
		Query: `mutation{
              addTodo(input: [
                 {text : "GraphQL is exciting!!",
                  owner : "jatin"}
               ])
             {
               todo{
                    text
                    owner
               }
           }
         }`,
	}

	addResult := add.ExecuteAsPost(t, s.url)
	RequireNoGQLErrors(t, addResult)
	time.Sleep(pollInterval)

	// 1st response
	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(res, &resp))

	RequireNoGQLErrors(t, &resp)
	require.JSONEq(t, `{"queryTodo":[{"owner":"jatin","text":"GraphQL is exciting!!"}]}`,
		string(resp.Data))

	// second response should be nil
	res, err = subscriptionClient1.RecvMsg()
	require.NoError(t, err)
	require.Nil(t, res)
	// Terminate Subscription
	subscriptionClient1.Terminate()
}
