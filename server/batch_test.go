package server

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/postgres"
	"github.com/livetocode/kumigraph/schema"
)

func TestAggregatesTogether(t *testing.T) {
	ctx := context.Background()
	s, err := New(zoo)
	if err != nil {
		t.Fatal(err)
	}
	if s.Store.Pool, err = postgres.Open(ctx, testdb.New(t)); err != nil {
		t.Fatal(err)
	}
	defer s.Store.Pool.Close()
	if err := s.Store.Create(ctx); err != nil {
		t.Fatal(err)
	}
	do := func(query string) string {
		var out bytes.Buffer
		_, _ = s.Do(ctx, &schema.Request{Query: query}).WriteTo(&out)
		return out.String()
	}
	do(`mutation { addOwner(input: [{login: "ann", dogs: [{name: "rex"}, {name: "fido"}]}]) { numUids } }`)

	// in the order of the request, with other fields between them, and more of them than one batch holds
	query := `{ a: aggregateDog { count nameMin } o: queryOwner { login } b: aggregateOwner { count } t: __typename c: aggregateCat { count }`
	want := `{"a":{"count":2,"nameMin":"fido"},"o":[{"login":"ann"}],"b":{"count":1},"t":"Query","c":{"count":0}`
	for i := range 450 {
		k := "n" + strings.Repeat("x", i)
		query, want = query+" "+k+`: aggregateDog(filter: {name: {eq: "rex"}}) { count }`, want+`,"`+k+`":{"count":1}`
	}
	var got struct{ Data json.RawMessage }
	if err := json.Unmarshal([]byte(do(query+" }")), &got); err != nil || string(got.Data) != want+"}" {
		t.Errorf("%v %.300s", err, got.Data)
	}

	// one that fails does not touch the others
	if _, err := s.Store.Pool.Exec(ctx, `DROP TABLE "Cat" CASCADE`); err != nil {
		t.Fatal(err)
	}
	out := do(`{ a: aggregateDog { count } c: aggregateCat { count } b: aggregateOwner { count } }`)
	if !strings.Contains(out, `"data":{"a":{"count":2},"c":null,"b":{"count":1}}`) || !strings.Contains(out, `"path":["c"]`) || strings.Count(out, `"message"`) != 1 {
		t.Error(out)
	}
}
