# Kumigraph, for coding agents

A Go server that takes the GraphQL schema and requests of Dgraph, and keeps the data in PostgreSQL. Compatible with Dgraph by default. Apache 2.0.

## Commands
- `./check.sh`: everything, before each commit. `./check.sh full` adds the known vulnerabilities.
- One package: `docker start kumigraph-test` (made by `check.sh`), then `TEST_DATABASE_URL=postgres://postgres@127.0.0.1:5547/postgres go test ./server -run TestName`.
- `go run ./cmd/kumigraph -schema examples/bookshop.graphql -ddl` prints the tables. The header `X-Kumigraph-Explain: sql` gives the SQL of a request.
- `bench/run.sh` measures against Dgraph, `compat/faults/faults.py` breaks things. Slow: only when asked, one database at a time.

## Map
`schema` (from Dgraph: parse, validate, generate the API) → `model` (stored types) → `plan` (logical query, `@auth`) → `postgres` (layout, SQL, writes, migrations) → `server` (HTTP, admin, metrics).
`relay` is for migrations. `compat` holds the tests of Dgraph. Details: `docs/ARCHITECTURE.md`.

## Rules
- The same schema must give the same API and the same answers as Dgraph. When in doubt, the reference is dgraph-io/dgraph at commit `6c1f2b642395c6a7d61ac98668fa8d8585c33b55`, `graphql/`. An improvement that changes an answer is an option.
- What is not supported is refused with a clear message, never half accepted. Out of scope: DQL, `@custom`, `@lambda`, subscriptions, federation, vector search, ACL.
- `schema/`, `authorization/` and `internal/x/` come from Dgraph: keep them close to the original, keep the notices, and say in the header what changed.
- One SQL statement for each query field. Every value is a parameter. No N+1.
- Never drop an error without a written reason. Each write has a test that reads the database again.
- Never write variables, values or tokens in a log.
- An HTTP address goes in `server/openapi.yaml`, a metric used by the dashboard must exist, an example of `docs/GRAPHQL.md` marked `run` must work: tests check all three.
- Minimal: no dependency, option or abstraction without a real use. A test checks something that could break.
- Code, comments and documentation are in plain English, with short sentences.
