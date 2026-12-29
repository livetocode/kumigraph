# Migrating from Dgraph

Kumigraph replaces a Dgraph that is used through GraphQL. This guide goes from "would it work for us?" to "Dgraph is off", with a way back at each step.

| Step | Risk | Way back |
|---|---|---|
| [1. Check that it fits](#1-check-that-it-fits) | none | |
| [2. Try a copy](#2-try-a-copy) | none | |
| [3. Run both](#3-run-both) | low: Dgraph still answers | Point the application at Dgraph |
| [4. Switch](#4-switch) | the real one | One command |
| [5. Finish](#5-finish) | | An export, then an import into Dgraph |

## 1. Check that it fits

Ask Kumigraph. It reads your Dgraph, writes nothing to it, and needs no PostgreSQL:

```bash
kumigraph -assess http://dgraph:8080 > report.md
```

The report gives a rate of compatibility, and for each problem its cause, the places that it concerns and what to do about it:

| Part | What is checked |
|---|---|
| The schema | Each type and field. All that is refused is listed at once, and what behaves differently |
| The requests | With `-requests`, a file of [real ones](#collect-the-real-queries): each is translated for PostgreSQL, but not run |
| The data | The nodes of each type, and the data that the schema does not have, which an import leaves out |
| Dgraph itself | ACL, tenants, several groups |

The rate is the lowest of the one of the schema and the one of the requests. A last section says what the report cannot know: it does not replace the next steps.
It has names of your schema and numbers of nodes, but no value. The counts read the indexes of Dgraph: on a large and busy one, choose a quiet moment.

If `/admin` wants a token, put it in `KUMIGRAPH_ADMIN_TOKEN`. If the schema cannot be read, give it with `-schema`.

Without this report, look for:

- **DQL**: a call to `/query`, `/mutate` or `/commit`, or a Dgraph client for Go, Java, Python or JavaScript. It has to become GraphQL.
- **Directives**: `@custom`, `@lambda`, `@default`, `@key`. They are refused.
- **Vector search, filters on polygons, ACL, tenants**: not supported.

Then read the notes *! Different* of [GRAPHQL.md](GRAPHQL.md). The usual one is a filter with two operators on one field.

### Collect the real queries

`record` is a relay that changes nothing, and keeps a few samples of each shape of query, with their variables, without headers or answers. Of a call in DQL, it only keeps the path.

```bash
record -target http://dgraph:8080 -addr 127.0.0.1:8099 -out requests.jsonl
```

Point the application at it for a day, then assess again. **The file holds real values**: treat it like the database.

```bash
kumigraph -assess http://dgraph:8080 -requests requests.jsonl > report.md
```

## 2. Try a copy

Export Dgraph as RDF, and import it into an empty PostgreSQL:

```bash
curl -s dgraph:8080/admin -H 'Content-Type: application/json' -d '{"query":"mutation { export(input: {format: \"rdf\"}) { response { message } } }"}'
kumigraph -db "$DATABASE_URL" -schema schema.graphql -import g01.rdf.gz
kumigraph -db "$DATABASE_URL" -addr 127.0.0.1:8090
```

**Memory.** The import holds the values in memory. Start with 1.3 times the size of the uncompressed file (`gunzip -c g01.rdf.gz | wc -c`). For example, 2 GB for 10.8 million triples and 1.5 GB of RDF, in half a minute. An export with a few very long values, of many MB each, needs more.
A container that has less is killed without a message (exit code 137). Then empty the database, and start again with more.

**The schema** must be the one that this Dgraph has, and not the one of your repository, which may be ahead. The export has it:

```bash
gunzip -c g01.gql_schema.gz | jq -r '.[0].Schema' > schema.graphql
```

Identifiers (`0x…`), passwords and links are kept. The import names what it cannot place, such as the data of a field that the schema no longer has.
Point a test environment of your application at it.

## 3. Run both

The **relay** stands between the application and both databases. The active one answers. The other one gets the same writes in the same order, and the relay compares them.

```
application ──> relay ──> active database (answers)
                  └─ queue on disk ──> other database (same writes, compared)
```

```bash
relay -dgraph http://dgraph:8080 -kumigraph http://kumigraph:8080 -file relay.db -addr 127.0.0.1:8099
```

`relay` is in the image of Kumigraph: `--entrypoint /relay`. The application uses the address of the relay instead of the one of Dgraph. Nothing else changes. On Kubernetes: `relay.enabled=true` and `relay.dgraph=http://dgraph-alpha:8080` in the chart.

Before you start:

- **Every write must go through the relay**: also the nightly jobs, the scripts, the updates of the schema and the tools on somebody's machine. One that goes straight to Dgraph is missing in Kumigraph, and so is a restore of Dgraph. The relay cannot see it: Kumigraph has to be filled again. If you can, let only the relay reach Dgraph.
- **Put the address of the relay where the deployment of the application takes it from.** Changed by hand in the cluster, it goes back to Dgraph at the next deployment. Check it after each one.
- **One admin token for all**: the relay gives both databases what the application sends, so Dgraph, Kumigraph and the relay need the same.
- **Give the relay a fast disk** (`relay.storage.storageClassName` in the chart): each write waits for it. On a network volume of hard disks, a batch of many small writes, one after the other, took about 25 % longer with the relay.

### Fill Kumigraph while the application runs

In this order, or writes may be missed:

1. `POST /relay/pause`: writes go to Dgraph, and wait in the queue for Kumigraph.
2. `POST /relay/clear-queue`: what comes before the export does not have to stay there.
3. Export Dgraph, then import into Kumigraph.
4. Start Kumigraph, then `POST /relay/resume`: the queue empties.

A write made during the export is in the export and in the queue. Doing it again gives the same node. The exception is a type without `@id`: a node that was added during the export may exist twice. Stop the writes of these types for that time.

**On Kubernetes, or to fill it again**, the same order has a few more steps. `kubectl port-forward` gives access to `/relay/...`, with the admin token.

1. Check in `/relay/status` that Dgraph is the active database. Pause, clear the queue, and export.
2. Copy the files, and compare their size with the original: `kubectl exec` and `kubectl cp` may cut a large file without an error. `gzip -t` finds it too.
3. Stop the servers: `kubectl scale deploy/kumigraph --replicas=0`. The application does not notice: Dgraph answers.
4. Empty the database of Kumigraph, or take a new one, and import.
5. Start the servers, and wait until they are ready. `POST /relay/clear-problems` removes the problems of the old copy. Then resume.

If a step fails, leave the relay paused and start again: the application stays on Dgraph.

### Watch the differences

- `/dashboard` of the relay, or `GET /relay/status`: which database is active, the length of the queue, the problems.
- `GET /relay/problems`: the last 1,000 problems, with their request, and its `request_id` in the logs. **It holds real values.**
- `GET /metrics`, with the Grafana dashboard `deploy/grafana/relay.json`.

| Problem | Meaning |
|---|---|
| `different` | A written node is not the same in both, even after reading it again |
| `answer` | A read does not give the same answer, although nothing was written meanwhile |
| `refused` | Only the active database accepted the write |
| `unknown` | The active one did not answer, and the other one refused the write, or did it without giving a node to compare |
| `twice` | The other one may have the write twice: the copy was interrupted, and the node has no `@id` |

A page without a complete order (`first` without a sort on a unique field) may differ without an error: it is counted apart, as `page`.
Some differences come from [answers that Dgraph gets wrong](COMPATIBILITY.md#what-dgraph-gets-wrong), such as an interface that misses older nodes.
Leave the relay in place for as long as it takes to see all that your application does: nightly jobs, monthly reports.

### Compare everything once

The relay only compares what passes through it. Before the switch, also compare the nodes that nobody reads. Ask each database directly, and not through the relay, while nothing writes:

1. The number of nodes of each type: `aggregateBook { count }`.
2. The nodes themselves, with all their fields and the `@id` of their links, in pages sorted by a unique field. Sort the lists of links before comparing: their order is free.

Compare the errors too: a required link to a deleted node is one in both. Such a reading takes memory in Dgraph: choose a quiet moment.

## 4. Switch

```bash
curl -X POST 'http://relay:8099/relay/switch?to=kumigraph'
```

New writes wait while the queue empties, then Kumigraph answers and Dgraph receives the copies. The relay refuses if the other database is late or down, or if there are problems left; `force=true` only lifts the last reason.

**To go back**: `to=dgraph`. Dgraph has all the writes made meanwhile, so nothing is lost.

## 5. Finish

After some days without problems, point the application at Kumigraph directly, and remove the relay. Then only, consider `-follow-fields` and the other options that Dgraph does not have.
You can still return with an [export](OPERATIONS.md#export), that Dgraph reads.

## What the relay guarantees

- A write is on disk before it is sent. If the relay stops, it is done again when it starts.
- If the other database is down, its writes stay in the queue, and are done later.
- A failure can leave a doubt about the writes in progress, that nobody got an answer for. It is reported.
- If the queue cannot be written, the write is refused. The databases never diverge in silence.
- Two writes on the same nodes go one after the other; the rest go in parallel.

## Its limits

- **One relay only**: it orders the writes in memory. It is therefore a single point of failure, for the time of the migration.
- A write also waits for the disk of the relay, twice.
- Fields of type `ID`: each database gives its own values to new nodes. The relay warns at the start. With `@id` fields there is no problem.
- With `@auth`, a copy uses the token of the user. If it expires during a long failure, the other database refuses it, and the relay reports it.
- Writes in DQL are refused: the relay could not copy them.
- Subscriptions go to the active database only, without comparison. A switch cuts them, and the clients connect again to the new one.
- The queue holds the writes and their headers, tokens included. Only its owner can read the file: keep it that way.
- `/relay/...` answers to the same machine, or to `-whitelist`, with the `-admin-token` if there is one.
