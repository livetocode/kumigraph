package postgres

import (
	"fmt"
	"strings"
	"testing"
)

// The values are packed in blocks, and the lines are read in the same memory: neither may mix them.
func TestReadTriples(t *testing.T) {
	want := map[string][]string{}
	var in strings.Builder
	add := func(uid int, pred, object, value string) {
		fmt.Fprintf(&in, "<%#x> <%s> %s <0x0> .\n", uid, pred, object)
		want[pred] = append(want[pred], fmt.Sprintf("%#x %s", uid, value))
	}
	for i := range 40000 { // several blocks
		text := fmt.Sprintf(`"value %d \" é"`, i)
		add(i+1, "A.text", text, text)
		add(i+1, "A.link", fmt.Sprintf("<%#x>", i+2), fmt.Sprintf("%#x", i+2))
	}
	for _, size := range []int{0, blockSize - 1, blockSize, 3 << 20} { // more than a block, and more than the reader has
		text := `"` + strings.Repeat("x", size) + `"`
		add(1<<40+size, "A.text", text, text)
		add(7, "A.text", `"after"`, `"after"`)
	}
	r := &Report{Notes: map[string]int{}}
	data, err := readTriples(strings.NewReader(strings.TrimSuffix(in.String(), "\n")), r)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != len(want) || r.Triples != 80008 {
		t.Fatalf("%d predicates, %d triples", len(data), r.Triples)
	}
	for pred, l := range want {
		i := 0
		err := data[pred].drain(func(uid int64, v []byte) error {
			if got := fmt.Sprintf("%#x %s", uid, v); i >= len(l) || got != l[i] {
				return fmt.Errorf("%s, value %d: %.80s", pred, i, got)
			}
			i++
			return nil
		})
		if err != nil || i != len(l) {
			t.Errorf("%d values of %d: %v", i, len(l), err)
		}
	}
}
