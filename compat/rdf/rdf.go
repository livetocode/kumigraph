// Package rdf turns the JSON data of the tests of Dgraph into an export.
package rdf

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// FromJSON writes the JSON data of the tests as an RDF export.
func FromJSON(t *testing.T, data []byte) string {
	var nodes []map[string]any
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	require.NoError(t, d.Decode(&nodes))
	uids := map[any]string{}
	for i, n := range nodes {
		uids[n["uid"]] = fmt.Sprintf("%#x", i+1)
		if s, _ := n["uid"].(string); strings.HasPrefix(s, "0x") {
			uids[s] = s
		}
	}
	var out strings.Builder
	for _, n := range nodes {
		for pred, v := range n {
			if pred == "uid" {
				continue
			}
			l, ok := v.([]any)
			if !ok {
				l = []any{v}
			}
			for _, e := range l {
				object := ""
				if o, ok := e.(map[string]any); ok {
					object = "<" + uids[o["uid"]] + ">"
				} else {
					b, _ := json.Marshal(fmt.Sprint(e))
					object = string(b)
				}
				fmt.Fprintf(&out, "<%s> <%s> %s <0x0> .\n", uids[n["uid"]], pred, object)
			}
		}
	}
	return out.String()
}
