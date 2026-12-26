# Compatibility

How do we know that Kumigraph behaves like Dgraph? By running the tests of Dgraph, and by sending the same requests to both.

## The tests of Dgraph

`compat/` holds the end-to-end suite of the GraphQL API of Dgraph (`graphql/e2e/common`, commit `6c1f2b64`), adapted to run against Kumigraph.
The adapted tests also pass against a real Dgraph v25.5.1, so the adaptation did not make them easier.

| Category | Schema `normal` | Schema `directives` | Out of scope |
|---|---:|---:|---:|
| Queries | 85 / 85 | 86 / 86 | 6 |
| Mutations | 55 / 55 | 55 / 55 | 3 |
| Fragments | 5 / 5 | 5 / 5 | 0 |
| Errors | 4 / 4 | 4 / 4 | 1 |
| Encoding, headers, schema | 5 / 5 | 5 / 5 | 1 |
| Administration, `@lambda` | – | – | 14 |
| **Total** | **154 / 154** | **155 / 155** | **25** |

Out of scope: the internals of the administration, `@lambda`, federation, DQL, and the counters of the engine of Dgraph. The list is in `outOfScope`, in `compat/compat_test.go`.

Two adaptations change what is checked:
- The order of a list of values is ignored: Dgraph takes it from a hash, Kumigraph keeps the order of writing.
- A direct access to the engine is replaced by a GraphQL mutation.

`compat/auth` does the same for `@auth` and `@secret`: 66 tests, with HS256 and with RS256.

`compat/subscription` has 8 of the 9 tests of Dgraph on the subscriptions. The last one needs `@custom(dql: ...)`. The messages of the protocol were also compared with a real Dgraph.

## Side by side

`TestSideBySide` sends 54 queries (unions, places, languages, empty and null filters, pages out of bounds, errors) and 60 with `@auth`. The expected answers were recorded from a real Dgraph.

The benchmark compares too: [PERFORMANCE.md](PERFORMANCE.md) says how many of its answers are the same.

During a migration, the [relay](MIGRATION.md) does it with your own queries and your own data. That is the check that counts.

## When things break

`compat/faults/faults.py` kills, freezes, cuts off and fills up PostgreSQL, Kumigraph, the relay and Dgraph while six clients write. Then it counts.
No accepted write was lost, and none was half done. Not tried: a power cut of the machine, a disk that lies, the failover of a real PostgreSQL cluster.

## Known differences

[GRAPHQL.md](GRAPHQL.md) has them all, next to the feature that they concern, with a [summary](GRAPHQL.md#summary-of-the-differences).

## Run the tests

```bash
./check.sh                                                                    # everything, on a PostgreSQL in a container
TEST_DATABASE_URL=postgres://... go test ./compat/...                         # on a server where databases can be created
COMPAT_DGRAPH_URL=http://127.0.0.1:8080 go test ./compat                      # on a real Dgraph: it erases its data
docker build -t kumigraph:faults . && python3 compat/faults/faults.py server  # the failures, about 10 minutes
```
