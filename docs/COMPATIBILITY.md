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
No accepted write was lost, and none was half done. Not tried: a power cut of the machine, a disk that lies.
A real PostgreSQL cluster once switched to another server under Kumigraph: it connected again by itself after about 40 seconds. We did not check what happens to the writes in progress at that moment.

## What Dgraph gets wrong

Comparing the two on real data also showed answers of Dgraph that are not right. Most come without an error, so an application does not notice.
We reproduced each of them on an empty Dgraph v25.5.1; `server/wrong_test.go` and `server/filter_test.go` check what Kumigraph does.

| What you do | Dgraph v25.5.1 | Kumigraph |
|---|---|---|
| Add an interface to a type that already has nodes, then query the interface | The older nodes are missing, from the counts too, even after an update: a node keeps the interfaces that its type had when it was created | All the nodes |
| Add a project `atlas` linked to the team `atlas`, when both types take their `@id` from one interface | The project is linked to itself, and the team has no project | The project is linked to the team |
| Filter with `{ day: { ge: 4, lt: 7 } }`, given in a variable | One of the two conditions is applied, picked at random: the same request has two answers | Refused: *expects only one filter function* |
| Delete a node that others link to, by a field without `@hasInverse` | `has` still finds the link, and reading a required field through it is an error. Dgraph [considers this expected](https://github.com/dgraph-io/dgraph/issues/5366) | The link is gone |
| Upsert two nodes, the first one linked to the second | *Only aggregation/math functions allowed inside empty blocks* | Both are written |

If you stay with Dgraph: write a link between two nodes with the same `@id` in an `update` after the `add`, and put the second condition of a filter in an `and`.

During a migration, the relay reports these answers as differences. Kumigraph is not the one to correct.

## Known differences

[GRAPHQL.md](GRAPHQL.md) has them all, next to the feature that they concern, with a [summary](GRAPHQL.md#summary-of-the-differences).

## Run the tests

```bash
./check.sh                                                                    # everything, on a PostgreSQL in a container
TEST_DATABASE_URL=postgres://... go test ./compat/...                         # on a server where databases can be created
COMPAT_DGRAPH_URL=http://127.0.0.1:8080 go test ./compat                      # on a real Dgraph: it erases its data
docker build -t kumigraph:faults . && python3 compat/faults/faults.py server  # the failures, about 10 minutes
```
