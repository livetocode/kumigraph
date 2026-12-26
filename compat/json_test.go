/*
 * SPDX-FileCopyrightText: © 2017-2026 Istari Digital, Inc.
 * SPDX-License-Identifier: Apache-2.0
 * Modified for Kumigraph: adapted from dgraph-io/dgraph testutil/json.go
 * (commit 6c1f2b642395c6a7d61ac98668fa8d8585c33b55).
 */

package compat

import (
	"encoding/json"
	"fmt"
	"hash/crc64"
	"reflect"
	"sort"
	"testing"
)

// CompareJSON compares two JSON objects, without the order of the lists.
func CompareJSON(t *testing.T, want, got string) {
	t.Helper()
	var w, g map[string]interface{}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("Could not unmarshal want JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("Could not unmarshal got JSON: %v", err)
	}
	sortJSON(w)
	sortJSON(g)
	if !reflect.DeepEqual(w, g) {
		a, _ := json.Marshal(w)
		b, _ := json.Marshal(g)
		t.Errorf("Expected JSON and actual JSON differ:\nwant %s\ngot  %s", a, b)
	}
}

// sortJSON looks for any arrays in the unmarshalled JSON and sorts them in an
// arbitrary but deterministic order based on their content.
func sortJSON(i interface{}) uint64 {
	if i == nil {
		return 0
	}
	switch i := i.(type) {
	case map[string]interface{}:
		return sortJSONMap(i)
	case []interface{}:
		return sortJSONArray(i)
	default:
		h := crc64.New(crc64.MakeTable(crc64.ISO))
		fmt.Fprint(h, i)
		return h.Sum64()
	}
}

func sortJSONMap(m map[string]interface{}) uint64 {
	var h uint64
	for _, k := range m {
		// Because xor is commutative, it doesn't matter that map iteration
		// is in random order.
		h ^= sortJSON(k)
	}
	return h
}

type arrayElement struct {
	elem   interface{}
	sortBy uint64
}

func sortJSONArray(a []interface{}) uint64 {
	var h uint64
	elements := make([]arrayElement, len(a))
	for i, elem := range a {
		elements[i] = arrayElement{elem, sortJSON(elem)}
		h ^= elements[i].sortBy
	}
	sort.Slice(elements, func(i, j int) bool {
		return elements[i].sortBy < elements[j].sortBy
	})
	for i := range a {
		a[i] = elements[i].elem
	}
	return h
}

func sortByText(l []any) {
	text := func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	sort.Slice(l, func(i, j int) bool { return text(l[i]) < text(l[j]) })
}
