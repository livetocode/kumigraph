package assess

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/livetocode/kumigraph/schema"
)

// sample is a line of the file of the program record.
type sample struct {
	Path          string         `json:"path"` // for what is not GraphQL
	Query         string         `json:"query"`
	OperationName string         `json:"operationName"`
	Variables     map[string]any `json:"variables"`
}

var (
	names  = regexp.MustCompile(`[_A-Za-z][_0-9A-Za-z]*`)
	quoted = regexp.MustCompile(`"(?:\\.|[^"\\])*"`)
	place  = regexp.MustCompile(`\binput:(\d+:){0,2} `)
)

func (r *Report) requests(c *candidate, in io.Reader) error {
	r.Requests = &Rate{}
	b := bufio.NewReader(in)
	for line := 1; ; line++ {
		text, err := b.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if strings.TrimSpace(text) != "" {
			var s sample
			d := json.NewDecoder(strings.NewReader(text))
			d.UseNumber()
			if e := d.Decode(&s); e != nil || s.Query == "" && s.Path == "" {
				return fmt.Errorf("line %d of the requests is not a sample of the program record", line)
			}
			r.request(c, &s, fmt.Sprintf("line %d", line))
		}
		if err != nil {
			return nil //nolint:nilerr // the end of the file
		}
	}
}

func (r *Report) request(c *candidate, s *sample, where string) {
	if s.Path != "" {
		r.Requests.All++
		r.add(Blocks, "The application uses DQL", "Kumigraph only has GraphQL: write these calls as GraphQL queries and mutations.", s.Path+", "+where)
		return
	}
	invalid, refused := c.server.Check(&schema.Request{Query: s.Query, OperationName: s.OperationName, Variables: s.Variables})
	if invalid != nil {
		for _, n := range names.FindAllString(s.Query, -1) {
			if c.lost[n] || c.lost[rootOf(n, c.lost)] {
				r.Requests.All++
				r.add(Change, "Requests that use a part of the schema that is refused", "They work once that part is replaced: see above.", where)
				return
			}
		}
		r.Invalid++
		r.add(Know, "Not valid, for Dgraph either: "+hide(invalid), "The schema does not allow these requests. They are not in the rate.", where)
		return
	}
	r.Requests.All++
	if refused == nil {
		r.Requests.Good++
		return
	}
	message := hide(refused)
	advice := "Change these requests. [GRAPHQL.md](https://github.com/livetocode/kumigraph/blob/main/docs/GRAPHQL.md) has what is supported."
	if strings.Contains(message, schema.OneFunction) {
		advice = "Dgraph refuses some of them, and for the others applies only one of the operators, picked at random: the answer may be wrong today. Put the second one in an `and`, or use `between`."
	}
	r.add(Change, "Refused requests: "+message, advice, where)
}

// hide takes the values and the position out of an error: they may be private, and would make each error different.
func hide(err error) string {
	return strings.Join(strings.Fields(quoted.ReplaceAllString(place.ReplaceAllString(err.Error(), ""), `"..."`)), " ")
}

// rootOf gives the type of the queries and mutations that a schema generates, such as Author for queryAuthor.
func rootOf(name string, types map[string]bool) string {
	for _, p := range []string{"query", "get", "aggregate", "add", "update", "delete"} {
		if t, ok := strings.CutPrefix(name, p); ok && types[t] {
			return t
		}
	}
	return ""
}
