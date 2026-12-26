package auth

import (
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/livetocode/kumigraph/internal/x"
)

const sideSchema = `
type Account @secret(field: "pin") @auth(
  password: { rule: "{$ROLE: {in: [\"admin\", \"clerk\"]}}" }
  query: { or: [{ rule: "{$ROLE: {eq: \"admin\"}}" }, { rule: "query($USER: String!) { queryAccount(filter: {login: {eq: $USER}}) { login } }" }] }
  update: { rule: "query($USER: String!) { queryAccount(filter: {login: {eq: $USER}}) { login } }" }
  delete: { not: { rule: "{$ROLE: {regexp: \"^gu\"}}" } }
) { login: String! @id age: Int @search docs: [Doc] @hasInverse(field: owner) friend: Account @hasInverse(field: friendOf) friendOf: Account things: [Thing] }
interface Doc @auth(
  query: { or: [{ rule: "{$ROLE: {eq: \"admin\"}}" }, { rule: "query { queryDoc(filter: {public: true}) { code } }" }, { rule: "query($USER: String!) { queryDoc { owner(filter: {login: {eq: $USER}}) { login } } }" }] }
) { code: String! @id public: Boolean @search owner: Account }
type Note implements Doc @auth(
  add: { rule: "query($USER: String!) { queryNote { owner(filter: {login: {eq: $USER}}) { login } } }" }
) { hidden: Boolean @search text: String @search(by: [term]) }
type Memo implements Doc @auth(delete: { rule: "{$LEVEL: {eq: 3}}" }, update: { rule: "{$TEAMS: {in: [\"red\", \"blue\"]}}" }) { size: Int @search }
type Plain @auth(query: { not: { rule: "query($USER: String!) { queryPlain(filter: {hiddenFrom: {eq: $USER}}) { name } }" } }) { name: String! @id hiddenFrom: String @search(by: [exact]) }
type Rock { id: ID! weight: Int }
type Secret @auth(query: { rule: "{$ROLE: {eq: \"admin\"}}" }) { name: String! @id weight: Int }
union Thing = Rock | Secret | Memo
type Both @auth(query: { and: [{ rule: "{$ROLE: {eq: \"admin\"}}" }, { rule: "query($AGE: Int!) { queryBoth(filter: {age: {le: $AGE}}) { name } }" }] }) { name: String! @id age: Int @search }
type Few @auth(query: { rule: "query($LIST: [String]) { queryFew(filter: {name: {in: $LIST}}) { name } }" }) { name: String! @id }
`

type claims map[string]any

var (
	nobody = claims(nil)
	admin  = claims{"ROLE": "admin", "USER": "root"}
	ann    = claims{"USER": "ann"}
	bob    = claims{"USER": "bob", "ROLE": "clerk", "TEAMS": []string{"green", "blue"}, "LEVEL": 3}
	guest  = claims{"USER": "ann", "ROLE": "guest"}
)

const all = `{ queryAccount(order: {asc: login}) { login age docs(order: {asc: code}) { __typename code owner { login } } friend { login } friendOf { login } } }`

var sideSteps = []struct {
	name string
	who  claims
	q    string
}{
	{"add accounts", nobody, `mutation { addAccount(input: [{login: "ann", pin: "annann", age: 30}, {login: "bob", pin: "bobbob", age: 40}, {login: "cat", pin: "catcat"}, {login: "root", pin: "rootroot"}]) { numUids account { login } } }`},
	{"short password", nobody, `mutation { addAccount(input: [{login: "dan", pin: "x"}]) { numUids } }`},
	{"a note for herself", ann, `mutation { addNote(input: [{code: "n1", owner: {login: "ann"}, text: "one"}, {code: "n2", owner: {login: "ann"}, public: true, hidden: true}]) { numUids note { code } } }`},
	{"a note for another", ann, `mutation { addNote(input: [{code: "n3", owner: {login: "bob"}}]) { numUids } }`},
	{"half of the notes", ann, `mutation { addNote(input: [{code: "n4", owner: {login: "ann"}}, {code: "n5"}]) { numUids } }`},
	{"a note without a token", nobody, `mutation { addNote(input: [{code: "n6", owner: {login: "ann"}}]) { numUids } }`},
	{"nested notes", bob, `mutation { addMemo(input: [{code: "m1", size: 3, public: true, owner: {login: "bob", docs: [{code: "n7"}]}}, {code: "m2", size: 5, owner: {login: "ann"}}, {code: "m3", size: 7}]) { numUids memo { code owner { login } } } }`},
	{"everything: admin", admin, all},
	{"everything: ann", ann, all},
	{"everything: bob", bob, all},
	{"everything: nobody", nobody, all},
	{"docs: admin", admin, `{ queryDoc(order: {asc: code}) { __typename code } }`},
	{"docs: ann", ann, `{ queryDoc(order: {asc: code}) { __typename code } }`},
	{"docs: nobody", nobody, `{ queryDoc(order: {asc: code}) { __typename code } }`},
	{"pages", ann, `{ queryDoc(order: {asc: code}, first: 1, offset: 1) { code } queryNote(filter: {code: {in: ["n1", "n2", "n3"]}}, order: {desc: code}) { code } }`},
	{"get", ann, `{ a: getAccount(login: "ann") { login } b: getAccount(login: "bob") { login } n: getNote(code: "n2") { code } d: getDoc(code: "m2") { code } }`},
	{"counts: admin", admin, `{ aggregateDoc { count codeMin } aggregateNote { count } aggregateSecret { count } aggregateAccount { count ageMax } }`},
	{"counts: ann", ann, `{ aggregateNote { count } aggregateSecret { count nameMin } aggregateAccount { count ageMax } }`},
	{"counts: nobody", nobody, `{ aggregateMemo { count sizeSum } aggregateSecret { count } aggregateBoth { count } }`},
	{"counts below", ann, `{ queryAccount { login docsAggregate { count codeMax } } }`},
	{"has and cascade", ann, `{ a: queryMemo(filter: {has: owner}, order: {asc: code}) { code owner { login } } b: queryMemo @cascade { code owner { login } } }`},
	{"things", nobody, `mutation { addAccount(input: [{login: "eve", pin: "eveeve", things: [{rockRef: {weight: 1}}, {secretRef: {name: "s1", weight: 2}}, {memoRef: {code: "m4", public: false}}, {memoRef: {code: "m5", public: true}}]}]) { numUids } }`},
	{"union: admin", admin, `{ getAccount(login: "eve") { things { __typename ... on Rock { weight } ... on Secret { name } ... on Memo { code } } } }`},
	{"numbers", nobody, `mutation { addBoth(input: [{name: "b1", age: 1}, {name: "b2", age: 5}, {name: "b3", age: 9}]) { numUids } addFew(input: [{name: "f1"}, {name: "f2"}, {name: "f3"}]) { numUids } }`},
	{"number in the token", claims{"ROLE": "admin", "AGE": 5}, `{ queryBoth(order: {asc: name}) { name } }`},
	{"number without the role", claims{"AGE": 5}, `{ queryBoth { name } }`},
	{"role without the number", admin, `{ queryBoth { name } }`},
	{"list in the token", claims{"LIST": []string{"f1", "f3"}}, `{ queryFew(order: {asc: name}) { name } }`},
	{"no list in the token", ann, `{ queryFew { name } }`},
	{"roles in a list", claims{"ROLE": []string{"x", "admin"}}, `{ querySecret { name } }`},
	{"null role", claims{"ROLE": nil}, `{ querySecret { name } queryBoth { name } }`},
	{"password: clerk", bob, `{ checkAccountPassword(login: "ann", pin: "annann") { login age } }`},
	{"password: wrong", bob, `{ checkAccountPassword(login: "ann", pin: "bobbob") { login } }`},
	{"password: nobody there", bob, `{ checkAccountPassword(login: "zoe", pin: "zoezoe") { login } }`},
	{"password: without the right", ann, `{ checkAccountPassword(login: "ann", pin: "annann") { login } }`},
	{"another password", ann, `mutation { updateAccount(input: {filter: {login: {in: ["ann", "bob"]}}, set: {pin: "secret", age: 31}}) { numUids account { login age } } }`},
	{"password: the old one", bob, `{ checkAccountPassword(login: "ann", pin: "annann") { login } }`},
	{"password: the new one", bob, `{ checkAccountPassword(login: "ann", pin: "secret") { login } bob: checkAccountPassword(login: "bob", pin: "bobbob") { login } }`},
	{"error: password in a query", admin, `{ queryAccount { pin } }`},
	{"error: filter on a password", admin, `{ queryAccount(filter: {pin: {eq: "x"}}) { login } }`},
	{"upsert: herself", ann, `mutation { addAccount(input: [{login: "ann", pin: "secret", age: 32}], upsert: true) { numUids account { login age } } }`},
	{"upsert: another", ann, `mutation { addAccount(input: [{login: "bob", pin: "stolen", age: 1}], upsert: true) { numUids account { login age } } }`},
	{"upsert: a new one", ann, `mutation { addAccount(input: [{login: "fay", pin: "fayfay", age: 2}], upsert: true) { numUids account { login age } } }`},
	{"not", nobody, `mutation { addPlain(input: [{name: "p1", hiddenFrom: "ann"}, {name: "p2"}, {name: "p3", hiddenFrom: "bob"}]) { numUids plain { name } } }`},
	{"not: ann", ann, `{ queryPlain(order: {asc: name}) { name } }`},
	{"not: nobody", nobody, `{ queryPlain(order: {asc: name}) { name } }`},
	{"after the upsert", admin, all},
	{"already there", ann, `mutation { addAccount(input: [{login: "bob", pin: "bobbob"}]) { numUids } }`},
	{"already there: no rule", nobody, `mutation { addRock(input: [{weight: 7}]) { numUids } }`},
	{"a doc of another", bob, `mutation { updateMemo(input: {filter: {code: {eq: "m2"}}, set: {owner: {login: "bob"}}}) { numUids memo { code owner { login } } } }`},
	{"a doc of his own", bob, `mutation { updateMemo(input: {filter: {code: {eq: "m1"}}, set: {size: 4, owner: {login: "ann"}}}) { numUids memo { code size owner { login } } } }`},
	{"update without the team", ann, `mutation { updateMemo(input: {filter: {code: {eq: "m1"}}, set: {size: 9}}) { numUids memo { code } } }`},
	{"update through the interface", ann, `mutation { updateDoc(input: {filter: {code: {in: ["n1", "m1"]}}, set: {public: true}}) { numUids doc { code public } } }`},
	{"make a friend", ann, `mutation { updateAccount(input: {filter: {login: {eq: "ann"}}, set: {friend: {login: "bob"}}}) { numUids account { login friend { login } } } }`},
	{"steal a friend", claims{"USER": "cat"}, `mutation { updateAccount(input: {filter: {login: {eq: "cat"}}, set: {friend: {login: "bob"}}}) { numUids } }`},
	{"after the friends", admin, all},
	{"delete with the wrong level", ann, `mutation { deleteMemo(filter: {}) { numUids msg } }`},
	{"delete with the level", bob, `mutation { deleteMemo(filter: {code: {in: ["m1", "m2", "m5"]}}) { numUids msg memo { code } } }`},
	{"delete through the interface", ann, `mutation { deleteDoc(filter: {}) { numUids } }`},
	{"a guest cannot delete", guest, `mutation { deleteAccount(filter: {login: {eq: "ann"}}) { numUids msg } }`},
	{"delete without a token", nobody, `mutation { deleteAccount(filter: {login: {eq: "cat"}}) { numUids msg } }`},
	{"what is left", admin, `{ queryAccount(order: {asc: login}) { login age } queryDoc(order: {asc: code}) { code } }`},
	{"introspection", nobody, `{ __type(name: "Account") { fields { name } } }`},
	{"expired", claims{"exp": 1000, "ROLE": "admin"}, `{ queryRock { weight } }`},
	{"wrong audience", claims{"aud": "other"}, `{ queryRock { weight } }`},
	{"right audience", claims{"aud": []string{"other", "aud1"}}, `{ queryRock { weight } }`},
}

// TestSideBySide compares the answers with the ones of a real Dgraph, kept in testdata/side.json. With AUTH_DGRAPH_URL it
// asks a Dgraph in debug mode, whose data it erases, and writes the file again.
func TestSideBySide(t *testing.T) {
	const file = "testdata/side.json"
	dgraph := os.Getenv("AUTH_DGRAPH_URL")
	line := `# Dgraph.Authorization {"VerificationKey":"` + hmacKey + `","Header":"X-Auth","Namespace":"ns","Algo":"HS256","Audience":["aud1"]}` + "\n"
	input, want := sideSchema+line, map[string]map[string]any{}
	if dgraph != "" {
		useDgraph(t, dgraph, input, `[{"probe": 1}]`, "{queryRock{weight}}")
	} else {
		b, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(b, &want))
		useKumigraph(t, input, []byte(`[]`))
		x.Config.GraphQLDebug = true
		defer func() { x.Config.GraphQLDebug = false }()
	}
	for _, s := range sideSteps {
		p := &GraphQLParams{Query: s.q, Headers: map[string][]string{}}
		if s.who != nil {
			all := jwt.MapClaims{"exp": time.Now().Add(time.Hour).Unix()}
			own := map[string]any{}
			for k, v := range s.who {
				if k == "exp" || k == "aud" {
					all[k] = v
				} else {
					own[k] = v
				}
			}
			all["ns"] = own
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, all).SignedString([]byte(hmacKey))
			require.NoError(t, err)
			p.Headers.Set("X-Auth", token)
		}
		resp := p.ExecuteAsPost(t, GraphqlURL)
		got := map[string]any{}
		var data any
		if len(resp.Data) > 0 {
			require.NoError(t, json.Unmarshal(resp.Data, &data), s.name)
		}
		got["data"] = data
		var errs []string
		for _, e := range resp.Errors {
			message, _, _ := strings.Cut(e.Message, " by ") // "expired by 3 hours"
			errs = append(errs, message)
		}
		sort.Strings(errs)
		got["errors"] = strings.Join(errs, "\n")
		if dgraph != "" {
			want[s.name] = got
		} else if !reflect.DeepEqual(got, want[s.name]) {
			g, _ := json.Marshal(got)
			w, _ := json.Marshal(want[s.name])
			t.Errorf("%s\n kumigraph %s\n dgraph    %s", s.name, g, w)
		}
	}
	if dgraph != "" {
		b, _ := json.MarshalIndent(want, "", " ")
		require.NoError(t, os.WriteFile(file, append(b, '\n'), 0o644))
	}
}

// TestStricter shows where Kumigraph follows the rules as they are written, and Dgraph does not.
func TestStricter(t *testing.T) {
	const input = `
interface Doc { code: String! @id owner: Account }
type Note implements Doc @auth(query: { rule: "query { queryNote(filter: {public: true}) { code } }" }) { public: Boolean @search }
type Account { login: String! @id docs: [Doc] @hasInverse(field: owner) things: [Thing] }
union Thing = Note | Rock
type Rock { name: String! @id }
type Staff @auth(query: { not: { or: [{ rule: "{$ROLE: {eq: \"guest\"}}" }, { rule: "{$ROLE: {eq: \"thief\"}}" }] } }) { name: String! @id }
type Mixed @auth(query: { and: [{ rule: "query { queryMixed(filter: {ok: true}) { name } }" }, { or: [{ rule: "{$ROLE: {eq: \"admin\"}}" }, { rule: "query($USER: String!) { queryMixed(filter: {name: {eq: $USER}}) { name } }" }] }] }) { name: String! @id ok: Boolean @search }
type Unknown @auth(query: { not: { or: [{ rule: "query($USER: String!) { queryUnknown(filter: {name: {eq: $USER}}) { name } }" }, { rule: "query { queryUnknown(filter: {name: {eq: \"x\"}}) { name } }" }] } }) { name: String! @id }
# Dgraph.Authorization {"VerificationKey":"` + hmacKey + `","Header":"X-Auth","Namespace":"ns","Algo":"HS256"}
`
	useKumigraph(t, input, []byte(`[]`))
	ask := func(who claims, q string) string {
		p := &GraphQLParams{Query: q, Headers: map[string][]string{}}
		if who != nil {
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"ns": who}).SignedString([]byte(hmacKey))
			require.NoError(t, err)
			p.Headers.Set("X-Auth", token)
		}
		resp := p.ExecuteAsPost(t, GraphqlURL)
		RequireNoGQLErrors(t, resp)
		return string(resp.Data)
	}
	ask(nil, `mutation {
		addAccount(input: [{login: "ann", things: [{noteRef: {code: "n1", public: true, owner: {login: "ann"}}}, {noteRef: {code: "n2", owner: {login: "ann"}}}, {rockRef: {name: "r"}}]}]) { numUids }
		addStaff(input: [{name: "s"}]) { numUids }
		addMixed(input: [{name: "a", ok: true}, {name: "b", ok: false}, {name: "c", ok: true}]) { numUids }
		addUnknown(input: [{name: "u"}, {name: "x"}]) { numUids }
	}`)
	for _, c := range []struct {
		name string
		who  claims
		q    string
		want string
	}{
		{"a relation to an interface", nil, `{ queryAccount { docs { code } docsAggregate { count } } }`,
			`{"queryAccount":[{"docs":[{"code":"n1"}],"docsAggregate":{"count":1}}]}`},
		{"a relation to a union", nil, `{ queryAccount { things { ... on Note { code } ... on Rock { name } } } }`,
			`{"queryAccount":[{"things":[{"code":"n1"},{"name":"r"}]}]}`},
		{"the opposite of several roles", claims{"ROLE": "thief"}, `{ queryStaff { name } }`, `{"queryStaff":[]}`},
		{"another role", claims{"ROLE": "clerk"}, `{ queryStaff { name } }`, `{"queryStaff":[{"name":"s"}]}`},
		{"a role is enough in or", claims{"ROLE": "admin"}, `{ queryMixed(order: {asc: name}) { name } }`, `{"queryMixed":[{"name":"a"},{"name":"c"}]}`},
		{"without the role", claims{"USER": "c"}, `{ queryMixed { name } }`, `{"queryMixed":[{"name":"c"}]}`},
		{"the opposite of what is unknown", nil, `{ queryUnknown { name } }`, `{"queryUnknown":[]}`},
		{"the opposite of what is known", claims{"USER": "x"}, `{ queryUnknown { name } }`, `{"queryUnknown":[{"name":"u"}]}`},
	} {
		t.Run(c.name, func(t *testing.T) { require.JSONEq(t, c.want, ask(c.who, c.q)) })
	}
}
