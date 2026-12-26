/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 * Modified for Kumigraph: adapted from dgraph-io/dgraph graphql/e2e/common/subscription.go, common.go and testutil/graphql.go
 * (commit 6c1f2b642395c6a7d61ac98668fa8d8585c33b55).
 */

// Package subscription runs the tests of Dgraph on the subscriptions against Kumigraph. See docs/COMPATIBILITY.md.
package subscription

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/schema"
	"github.com/livetocode/kumigraph/server"
)

type running struct {
	*server.Server
	url string
}

func start(t *testing.T, input string) *running {
	t.Parallel()
	s, err := server.New(input)
	require.NoError(t, err)
	s.Store.Pool = testdb.Open(t)
	require.NoError(t, s.Start(t.Context()))
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	t.Cleanup(s.Close)
	return &running{s, ts.URL + "/graphql"}
}

func (r *running) update(t *testing.T, input string) {
	require.NoError(t, r.Update(t.Context(), input))
}

type GraphQLParams struct {
	Query string `json:"query"`
}

type GraphQLResponse struct {
	Data   json.RawMessage `json:"data,omitempty"`
	Errors x.GqlErrorList  `json:"errors,omitempty"`
}

func (params *GraphQLParams) ExecuteAsPost(t *testing.T, url string) *GraphQLResponse {
	body, err := json.Marshal(params)
	require.NoError(t, err)
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	res, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var result *GraphQLResponse
	require.NoError(t, json.Unmarshal(res, &result))
	return result
}

func RequireNoGQLErrors(t *testing.T, resp *GraphQLResponse) {
	require.NotNil(t, resp)
	require.Empty(t, resp.Errors)
}

type AuthMeta struct {
	PublicKey string
	Namespace string
	Algo      string
	Header    string
	AuthVars  map[string]interface{}
}

// GetSignedToken returns a token that expires after a while, or never with -1.
func (a *AuthMeta) GetSignedToken(key string, expireAfter time.Duration) (string, error) {
	claims := jwt.MapClaims{a.Namespace: a.AuthVars, "iss": "test"}
	if expireAfter != -1 {
		claims["exp"] = time.Now().Add(expireAfter).Unix()
	}
	return jwt.NewWithClaims(jwt.GetSigningMethod(a.Algo), claims).SignedString([]byte(key))
}

type operationMessage struct {
	ID      string          `json:"id,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Type    string          `json:"type"`
}

// GraphQLSubscriptionClient uses apollo subscription protocol to subscribe on GraphQL server.
type GraphQLSubscriptionClient struct {
	conn *websocket.Conn
	id   string
}

const patience = 20 * time.Second

// NewGraphQLSubscription returns graphql subscription client.
func NewGraphQLSubscription(url string, req *schema.Request, subscriptionPayload string) (*GraphQLSubscriptionClient, error) {
	ctx, stop := context.WithTimeout(context.Background(), patience)
	defer stop()
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{Subprotocols: []string{"graphql-ws"}})
	if err != nil {
		return nil, err
	}
	if err = wsjson.Write(ctx, conn, operationMessage{Type: "connection_init", Payload: []byte(subscriptionPayload)}); err != nil {
		return nil, err
	}
	msg := operationMessage{}
	if err = wsjson.Read(ctx, conn, &msg); err != nil {
		return nil, err
	}
	if msg.Type != "connection_ack" {
		return nil, fmt.Errorf("expected ack response from the server but got %+v", msg)
	}

	// We got ack, now send start the subscription by sending the query to the server.
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	id := fmt.Sprintf("%d", rand.Int())
	if err = wsjson.Write(ctx, conn, operationMessage{ID: id, Type: "start", Payload: payload}); err != nil {
		return nil, err
	}
	return &GraphQLSubscriptionClient{id: id, conn: conn}, nil
}

// RecvMsg recives graphql update from the server. It gives nothing for a message without data, such as the end.
func (client *GraphQLSubscriptionClient) RecvMsg() ([]byte, error) {
	ctx, stop := context.WithTimeout(context.Background(), patience)
	defer stop()
	msg := &operationMessage{}
	if err := wsjson.Read(ctx, client.conn, msg); err != nil {
		return nil, err
	}
	if msg.Type == "error" {
		return nil, errors.New(string(msg.Payload))
	}
	if msg.Type != "data" {
		return nil, nil
	}
	return msg.Payload, nil
}

// Terminate will terminate the subscription.
func (client *GraphQLSubscriptionClient) Terminate() {
	_ = wsjson.Write(context.Background(), client.conn, operationMessage{ID: client.id, Type: "connection_terminate"})
	_ = client.conn.CloseNow()
}
