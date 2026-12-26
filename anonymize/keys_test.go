package anonymize

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/model"
)

// The values of the keys go away at every depth of JSON in JSON, and everything else is the same byte for byte.
func TestMaskKeys(t *testing.T) {
	f := &model.Field{Parent: &model.Type{Name: "T"}, Name: "f", Scalar: "String"}
	r, err := Read([]byte(`keys: [by, contact, never]`))
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(&model.Model{})
	if err != nil {
		t.Fatal(err)
	}
	p.fields[f] = Mask
	bob := p.pseudonym("Bob")
	for in, want := range map[string]string{
		`{"by":"Bob","n":1}`:                       `{"by":"` + bob + `","n":1}`,
		"{\n  \"by\" : \"Bob\"\n}":                 "{\n  \"by\" : \"" + bob + "\"\n}",
		`{"by":"","n":"by"}`:                       `{"by":"","n":"by"}`,
		`{"by":null,"baby":"Bob","byte":"Bob"}`:    `{"by":null,"baby":"Bob","byte":"Bob"}`,
		`{"l":["by","Bob"],"by":4}`:                `{"l":["by","Bob"],"by":0}`,
		`{"by":-12.5e+3,"n":12}`:                   `{"by":0,"n":12}`,
		`{"by": 123`:                               `{"by": 0`,
		`{"by":true}`:                              `{"by":true}`,
		`: {"by":"Bob"} "by\"`:                     `: {"by":"` + bob + `"} "by\"`, // not JSON: a string without its end
		`{"contact":{"name":"B}","l":[{}]},"n":1}`: `{"contact":{},"n":1}`,
		`{"contact":["a]\"]","b"]}`:                `{"contact":[]}`,
		`{"contact":{"name":"Bo`:                   `{"contact":`,
		`{"by":"Bo`:                                `{"by":`,
		`{"by":`:                                   `{"by":`,
		`by: Bob`:                                  `by: Bob`, // not JSON
		`"by`:                                      `"by`,
		``:                                         ``,
	} {
		if got := p.Text(f, in); got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
	}

	var text string
	for depth := range 4 {
		doc := map[string]any{"a": `back\`, "by": `Started by "Bob \"the\" builder" \`, "contact": map[string]any{"x": `q"}\`}, "z": `"end\\"`}
		if text != "" {
			doc["inner"] = text
		}
		b, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		text = string(b)
		got := p.Text(f, text)
		if strings.Contains(got, "Bob") || strings.Contains(got, "builder") {
			t.Fatalf("depth %d: %s", depth, got)
		}
		for left := got; left != ""; {
			var out map[string]any
			if err := json.Unmarshal([]byte(left), &out); err != nil {
				t.Fatalf("depth %d: %v in %s", depth, err, got)
			}
			if out["a"] != doc["a"] || out["z"] != doc["z"] || !reflect.DeepEqual(out["contact"], map[string]any{}) {
				t.Fatalf("depth %d: %v", depth, out)
			}
			left, _ = out["inner"].(string)
		}
	}
	if l := p.Unseen(); len(l) != 1 || l[0] != "never" {
		t.Error(l)
	}
}

// Two exports agree when they have the same key, and only then.
func TestSecret(t *testing.T) {
	pseudonym := func(secret string) string {
		p, err := (&Rules{Secret: secret}).Plan(&model.Model{})
		if err != nil {
			t.Fatal(err)
		}
		return p.pseudonym("Bob")
	}
	long := strings.Repeat("k", MinSecret)
	for _, c := range []struct {
		first, second string
		same          bool
	}{{long, long, true}, {long, long + "k", false}, {"", "", false}} {
		if a, b := pseudonym(c.first), pseudonym(c.second); (a == b) != c.same {
			t.Errorf("%q and %q: %s and %s", c.first, c.second, a, b)
		}
	}
	if _, err := (&Rules{Secret: long[1:]}).Plan(&model.Model{}); err == nil || strings.Contains(err.Error(), "kkk") {
		t.Errorf("a short key: %v", err)
	}
}
