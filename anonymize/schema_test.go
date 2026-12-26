package anonymize

import "testing"

func TestSchema(t *testing.T) {
	for in, want := range map[string]string{
		"# Dgraph.Secret a \"k\"\ntype A { n: Int }\n#Dgraph.Authorization {\"VerificationKey\":\"k\"}": "type A { n: Int }\n",
		"type A { n: Int } # Dgraph.Secret a \"k\"\n# a remark\n":                                       "type A { n: Int }\n# a remark\n",
		"\"color #1\" # Dgraph.Secret a \"k\"\r\ntype A { n: Int } # a remark":                          "\"color #1\"\ntype A { n: Int } # a remark",
	} {
		if got := Schema(in); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}
