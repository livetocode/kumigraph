# Day 2 operations

Installing, watching, saving and changing a Kumigraph in production.

- [Install](#install) · [Configure](#configure) · [Secure](#secure) · [Watch](#watch) · [Diagnose](#diagnose)
- [Change the schema](#change-the-schema) · [Back up](#back-up) · [Export](#export) · [Anonymize](#anonymize-for-development) · [Upgrade](#upgrade) · [Incidents](#incidents)

## Install

The image is [`livetocode/kumigraph`](https://hub.docker.com/r/livetocode/kumigraph) on Docker Hub, for amd64 and arm64. It is about 20 MB, without a shell and without rights. It holds three programs: `kumigraph`, which it starts, `relay` and `record`.

```bash
docker run --rm livetocode/kumigraph:0.7.2 -help
docker run --rm --entrypoint /relay livetocode/kumigraph:0.7.2 -help
```

In production, name an exact version: `latest` and `0.2` move with the releases. The chart uses the version that it was made for.

PostgreSQL is not in the chart. The tests run on versions 17 and 18: use the one that you operate, or an operator. With [CloudNativePG](https://cloudnative-pg.io), the secret `<cluster>-app` already has the right key (`uri`).

```bash
helm install kumigraph deploy/helm/kumigraph --set database.existingSecret=pg-app --set-file schema=schema.graphql
```

| Value of the chart | Effect |
|---|---|
| `image.repository`, `image.tag` | Another registry, such as a mirror of your company, or another version |
| `replicas` | 2 by default. They follow each other's schema changes within 2 seconds |
| `whitelist`, `adminToken.existingSecret` | Who can administer: the address **and** the token |
| `auth.config`, `auth.existingSecret`, `noWhitelist` | [Authentication](AUTHENTICATION.md#kubernetes): API keys and OpenID Connect |
| `schema` | Only for an empty database. The database then keeps the schema |
| `extraArgs` | Options of the program, for example `["-timeout", "30s"]` |
| `export.enabled`, `export.schedule`, `export.existingClaim` | An export on a volume, on a schedule. Nothing removes the old ones |
| `export.anonymize.rules`, `export.anonymize.existingSecret` | [Anonymizes](#anonymize-for-development) the scheduled export, with [pseudonyms that do not change](#refresh-a-development-database) |
| `export.admin` | Gives this volume to the servers too, for the mutation `export`. With several servers it must be `ReadWriteMany` |
| `networkPolicy.enabled`, `networkPolicy.from` | [Only these pods](#who-can-connect) may connect. Off by default |
| `relay.enabled`, `relay.dgraph` | The relay of a [migration](MIGRATION.md). Always one only |
| `serviceMonitor.enabled`, `dashboards.enabled` | Prometheus and Grafana |

The chart was tried on Kubernetes 1.35 (k3s), with two servers, the relay, a Dgraph and a shared volume of exports. It was not tried yet with CloudNativePG or with the operator of Prometheus.

### Size

- **PostgreSQL** does most of the work. Start with 2 CPUs and 4 GB for a database that fits in memory, with `shared_buffers` at a quarter of it, and `random_page_cost=1.1` on SSD.
- **Kumigraph** needs 250m of CPU and 256 MB to start with, and 1 GB as a limit. Add replicas for simple queries, which cost more in Go than in SQL.
- **Connections**: each server opens as many as `pool_max_conns` in the URL. Keep the sum under `max_connections`. With PgBouncer, use the session mode.
  On a shared PostgreSQL, the limit is often the one of the role (`SELECT rolconnlimit FROM pg_roles WHERE rolname = current_user`; -1 is none). An upgrade runs one more server for a moment, and an import, an export or a `psql` needs some too: with 2 servers of 4 connections, ask for 20.

## Configure

`kumigraph -help` lists every option. The ones to know:

| Option | Default | Role |
|---|---|---|
| `-db`, or `DATABASE_URL` | | The PostgreSQL URL |
| `-addr` | `127.0.0.1:8090`; `:8080` in the image | Where to listen |
| `-admin-token`, or `KUMIGRAPH_ADMIN_TOKEN` | none | The token of the administration |
| `-whitelist` | this machine | The addresses that may administer |
| `-no-whitelist` | off | Administer from any address. Needs `-admin-token` or `-auth` |
| `-auth` | none | A file that says who may send requests: API keys, OpenID Connect. See [Authentication](AUTHENTICATION.md) |
| `-timeout` | 1 min | Time of a request |
| `-slow` | 1 s | Over this time, a request goes to the log |
| `-log-format`, `-log-level` | `text`, `info` | See [Logs](#logs). The relay has them too |
| `-max-body` | 64 MB | Size of a request |
| `-max-answer` | a 16th of the memory, 16 to 128 MB | Size of an answer; all of them together take twice that |
| `-max-nodes` | 1 million | Nodes that a query could give below one object, estimated |
| `-poll-interval` | 1 s | How often each server looks whether something was written, and then asks the queries of its subscriptions again |
| `-max-subscriptions` | 1000 | Subscriptions at once, and connections for them; 0 for no limit |
| `-indexes` | `all` | `useful` only makes the indexes that are worth it |
| `-require-audience` | off | Refuses a token without `aud`, when the schema gives an `Audience`. Turn it on when your identity provider serves several applications |
| `-follow-fields` | off | See [below](#moving-a-field-to-an-interface) |

## Secure

- [ ] Put TLS in front: an ingress or a mesh. Kumigraph speaks HTTP.
- [ ] Use TLS to PostgreSQL too: `sslmode=verify-full` in the URL.
- [ ] Set an admin token, or better [an identity for each admin](AUTHENTICATION.md), and a `-whitelist` as narrow as possible. Behind a proxy, the address that counts is the one of the proxy.
- [ ] Do not publish `/metrics`, `/dashboard` and `/state`: they are open, like in Dgraph, and name your types. An ingress that only lets `/graphql` through is enough.
- [ ] Without `@auth` in the schema, whoever reaches `/graphql` can read and write everything. Use `-auth` to let in only the ones that you know, `@auth` with `ClosedByDefault` for the rights on the data, or keep the address private.
- [ ] In Kubernetes, say [which pods may connect](#who-can-connect). Without an ingress, the other pods of the cluster still can.
- [ ] Give Kumigraph a role of its own in PostgreSQL. It owns its database, and needs nothing in the others.

### Who can connect

A service without an ingress is still open to every pod of the cluster, in all the namespaces. With a `NetworkPolicy`, only the ones that you name can connect:

```yaml
# the values of the chart
networkPolicy:
  enabled: true
  from:
    - podSelector: {matchLabels: {app: my-application}}  # in the same namespace
    - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: monitoring}}
      podSelector: {matchLabels: {app.kubernetes.io/name: prometheus}}
```

- It is for the servers and for the relay, whose way to the servers stays open.
- It looks at the pods, and not at the addresses: whoever may connect can also read `/metrics` and `/state`, and Prometheus can reach `/graphql`. [Authentication](AUTHENTICATION.md) makes the difference.
- The chart refuses an empty list, that Kubernetes would take for everybody.
- The network of the cluster has to apply the policies, and some do not, without a word. Check it from a pod that is not in the list: `wget -T 5 -qO- http://kumigraph.my-namespace:8080/health` must not answer.
- A connection that was open before the policy may go on. After turning it on, restart the clients that must not connect any more.
- `kubectl port-forward` often passes beside it: the rights on `pods/portforward` decide who can use it.

## Watch

**`/dashboard`** shows a server live: requests, times, errors, connections, slow requests, size, indexes being made, and each operation of the API. It reads `/metrics` from the browser, so it has the same access. The relay has its own.
Behind a load balancer, each reading may reach another replica: the page then lists them, and shows one at a time.

![The dashboard of Kumigraph](images/dashboard.png)

**`/metrics`** is for Prometheus. The Grafana dashboards are in `deploy/grafana`. Alert on these first:

| Metric | Alert when |
|---|---|
| `kumigraph_postgres_up` | it is 0 for a minute |
| `kumigraph_requests_total{result="error"}` | its share grows |
| `kumigraph_request_duration_seconds` | the 95th percentile passes your objective |
| `kumigraph_pool_wait_seconds_total` | it grows: too few connections, or a slow PostgreSQL |
| `kumigraph_schema_version` | it differs between servers for more than a minute |
| `kumigraph_indexes_to_build` | it stays above 0 |

**Probes.** `/health?live` only says that the program runs: use it for liveness. `/health` also asks PostgreSQL: use it for readiness. The chart does. A liveness probe that depends on the database would restart every server when the database is the one in trouble.

**Start.** The server waits up to 2 minutes for a PostgreSQL that does not answer, and says so in its log. It stops at once when PostgreSQL refuses it, for a wrong password for example. The startup probe of the chart leaves 5 minutes in all.

### Subscriptions

Their cost is read queries on PostgreSQL, and **each replica asks its own**. At each `-poll-interval`, one second by default:

1. Each replica that has subscriptions asks PostgreSQL one small question, whatever their number: was anything written since the last time?
2. If not, it stops there. If so, it asks once each *different* query of its subscriptions. The clients that send the same query with the same token claims and expiry share it.

| 20 different queries, each followed on 3 replicas | Queries a second on PostgreSQL |
|---|---|
| Nothing is written | 3 small ones |
| Something is written every second | 3 small ones, and up to 60 |

So more replicas do not lighten the subscriptions: they multiply their queries. And a page that is the same for everybody costs one query, but one with a rule of `@auth` on the user costs one for each user.

PostgreSQL answers for the whole server, not for one database: **a write in any of its databases counts**, and so does some of its own maintenance. On a PostgreSQL that is shared with busy applications, expect the second line of the table all the time. One of its own gives the full gain.

If they become a load: raise `-poll-interval`, index what they filter on, or give Kumigraph a PostgreSQL of its own.

To follow them, the dashboards have a part for them. `kumigraph_subscriptions` counts them, and `kumigraph_subscription_queries` the different queries behind them, for each replica: their sum is the most that is asked at each interval. `rate(kumigraph_requests_total{kind="subscription"}[5m])` is what is really asked; far below that sum, the check does its work.

The proxies in front must let WebSockets through, and keep a connection that is silent for more than 30 seconds: Kumigraph sends a ping at that interval. When a server stops, its clients connect again to another one.

## Logs

One line for each event that is out of the ordinary, on the standard error. A normal request leaves no trace: the metrics count it, and the proxy in front can log it.

```json
{"time":"2026-12-26T18:02:11.482Z","level":"WARN","msg":"slow request","kind":"query","operations":"queryBook","duration":1.204,"statements":1,"sql_duration":1.198,"bytes":48210,"graphql":"query { queryBook(filter: { title: { eq: … } }, first: 100) { title } }","longest_duration":1.198,"longest_sql":"SELECT ...","request_id":"7QK2..."}
```

- `-log-format json` is for Loki, Elastic and the like; the chart uses it. The default, `text`, is for people. Durations are in seconds.
- `-log-level`: `error` is something to repair, `warn` something to look at (a slow request, a refused administrator, a problem of the relay), `info` the life of the server (start, new schema, export). `debug` adds each request that fails.
- **`request_id`** is the header `X-Request-Id` of the request, or a new name. The answer has the same header, so a client can give it to you. The relay sends it to both databases, and keeps it with its problems.
- **`user`** is the ID of who sent the request, with [`-auth`](AUTHENTICATION.md). Never the name, the email, the key or the token.
- **The administration** leaves a line `administration` for each `action`, done (`info`) or failed (`warn`): a new schema, a predicate that is deleted, an export and whether it was `anonymized`, its download, a profile, a request with `X-Kumigraph-Explain`. It has the address as `client`, and the `user`. What only reads, such as `getGQLSchema`, `state` or `task`, is at the level `debug`. The refusals have the line `refused`. With `-log-level warn`, only the failures and the refusals stay. An action of the command line (`-import`, `-export`, `-tune`) is not there: whoever runs it has the password of PostgreSQL.
- **The data of the users is left out**: a slow request is written without its variables, and with `…` for the texts and numbers of its GraphQL. `true`, `false` and the values of an `enum` stay: they are words of the schema. To hide them too, send them as variables. The relay writes the kind of a problem; what differs is in `/relay/problems`.
  Two exceptions: `debug` writes the errors, which may quote a value, and a panic writes its message.

## Diagnose

**A slow request** is in the log, with its GraphQL and its longest SQL, and [without the data of the users](#logs). To see how PostgreSQL runs it:

```bash
curl -s localhost:8080/graphql -H 'X-Kumigraph-Explain: analyze' -H "X-Dgraph-AuthToken: $TOKEN" \
  -H 'Content-Type: application/json' -d '{"query":"{ queryBook(first: 10) { title } }"}' | jq -r '.extensions.explain.statements[] | .sql, .plan'
```

| You see | Look at |
|---|---|
| `Seq Scan` on a large table | An `@search` that is missing, or `-indexes useful` on a table that has grown: run `kumigraph -tune -indexes useful` |
| Estimates far from the real numbers | Statistics: `ANALYZE` |
| Little time in SQL, much in the request | A large answer: page it |
| *this query would give about … nodes* | A query that goes back and forth between types. Add `first`, or raise `-max-nodes` |
| *expects only one filter function* | Two operators on one field: see [GRAPHQL.md](GRAPHQL.md#filters) |

`/state` lists every field with its size, in the format of Dgraph: a quick way to find what fills the disk.

## Change the schema

```bash
curl -s localhost:8080/admin/schema/validate --data-binary @schema.graphql                                   # checks, changes nothing
curl -s localhost:8080/admin/schema -H "X-Dgraph-AuthToken: $TOKEN" --data-binary @schema.graphql            # applies
```

Send the whole schema. It is one transaction; requests wait for it, then go on. New indexes come afterwards, in the background: `kumigraph_indexes_to_build` counts them.

- A field that you remove is **set aside**, with its data. Put it back, and the data is back.
- To delete the data for good: `curl localhost:8080/alter -H "X-Dgraph-AuthToken: $TOKEN" -d '{"drop_attr": "Book.price"}'`.
- To rename without losing data: `@dgraph(type: "OldName")` or `@dgraph(pred: "Book.oldName")`.

### Moving a field to an interface

In Dgraph a value belongs to a predicate: `title` in `Note` is `Note.title`; declared in its interface `Doc`, it is `Doc.title`. Moving the field therefore leaves its values behind. Kumigraph does the same by default.

With `-follow-fields`, it recognizes the field by its type and its name, and keeps its values and links. The log names the fields.
- **Not while Dgraph is still in use**: it would lose sight of these values, and the relay would report differences. Every server needs the same option.
- `@dgraph(pred: ...)` keeps priority. Renaming an ordinary type still needs `@dgraph(type: ...)`.
- When both the old and the new place have values, the change is refused and nothing is lost.

## Back up

Physical backups and recovery to a point in time are the job of PostgreSQL, and it does them well: CloudNativePG, pgBackRest, or the ones of your cloud. **Everything is in the database**, schema included; there is nothing to save in Kumigraph.

Test a restore: start a Kumigraph on the restored database, and look at `/dashboard`.

## Export

An export is a logical copy, in the format of `dgraph export`. It is not a replacement for backups: use it to move data, or to go back to Dgraph.

```bash
kumigraph -db "$DATABASE_URL" -export /exports
```

It shows the database at one moment. Reads and writes go on; a change of schema waits for the end. It makes a directory `dgraph.r….u…` with the data, the GraphQL schema and the DQL schema.

**Over HTTP**, as in Dgraph, the mutation `export` of `/admin` answers with a task at once. A mistake that shows within 3 seconds is in the answer.

```graphql
mutation { export(input: { format: "rdf" }) { response { message } taskId } }
query { task(input: { id: "0x1" }) { status lastUpdated } }
```

Any server knows the last 100 tasks. If the server that makes the export disappears, the task becomes `Failed` after a minute. Then get the files (this address is not in Dgraph):

```bash
curl -fOJ -H "X-Dgraph-AuthToken: $TOKEN" 'localhost:8080/admin/export?task=0x1'
```

Several servers need a shared volume for this (`export.admin`). A download removes nothing.

- **Into Kumigraph**, in an empty database: `kumigraph -db "$NEW" -schema schema.graphql -import g01.rdf.gz`. See [the memory that it needs](MIGRATION.md#2-try-a-copy).
- **Into Dgraph**: `dgraph live -s g01.schema.gz -f g01.rdf.gz`, then send the GraphQL schema. A new Dgraph must first reserve the identifiers: `curl 'zero:6080/assign?what=uids&num=…'`.
- Prefer `rdf`: `json` loses the type of the values, so the passwords.
- Fields that are set aside are not exported; the log names them. S3 and Minio are not supported.

## Anonymize, for development

```bash
kumigraph -db "$DATABASE_URL" -export /dev-data -anonymize rules.yaml
```

```yaml
drop:                       # not in the export; a required text becomes empty
  Message: ["*"]            # the whole type, with its nodes and the links to them
  "*": [notes]              # in every type
replace:                    # a pseudonym, the same everywhere for the same value
  User: [name, email]
  "*": [createdBy]
mask:                       # kept, except the mail addresses and the values of the keys below
  Order: [note]
keys: [approvedBy]           # JSON keys, whose values are replaced in the texts of mask
keep:
  Book: [title, isbn]
```

- **Closed by default**: a text field (or a place, or an `@embedding`) without a rule stops the export, which names it. Numbers, dates, booleans, enums and links stay, unless they are in `drop`. A `@secret` is never exported.
- With several rules for a field, the strictest wins: `drop`, `replace`, `mask`, `keep`.
- The key of the pseudonyms is random, and is written nowhere: two exports have different ones. To get the same ones each time, [give a key](#refresh-a-development-database).
- Check the rules in continuous integration, without a database: `kumigraph -schema schema.graphql -anonymize rules.yaml`.
- Over HTTP: give the text of the file in `anonymizeRules`. The option `anonymous` of Dgraph is about S3, and is refused.
- **This lowers the risk, it does not guarantee anonymity.** A name written inside a text that you keep stays there. At the end, the log names the kept fields that hold mail addresses.

## Refresh a development database

Production exports an anonymized copy each night. Development starts again from it, and keeps the nodes that were made there.

**1. In production**, make a key once, and keep it there. With it, the same value gets the same pseudonym in each export, so a link to an anonymized `@id` stays right.

```bash
kubectl create secret generic kumigraph-pseudonyms --from-literal=key="$(openssl rand -hex 32)"
```

```bash
helm upgrade kumigraph deploy/helm/kumigraph --reuse-values --set export.enabled=true,export.existingClaim=dev-data \
  --set-file export.anonymize.rules=rules.yaml --set export.anonymize.existingSecret=kumigraph-pseudonyms
```

Without the chart, the key is in the variable `KUMIGRAPH_ANONYMIZE_KEY`. It is as secret as the data: whoever has it can check whether a name is in the export. Never give it to development.

**2. In development**, import into a new empty database. `$OLD` is only read, and its server goes on.

```bash
kumigraph -db "$NEW" -import g01.rdf.gz -keep-new-from "$OLD"
```

Without `-schema`, the new database has the schema of the old one: the one that you develop, and not the one of production.

**3. Give `$NEW` to the server**, and drop the old database when all is well. What is written to the old one after the import has started is lost.

| In development, since the last refresh | After |
|---|---|
| A new node | Kept, with its links in both directions, and a new `id` |
| A new node, whose `@id` is now in production too | Production wins, and the log counts it |
| A change of a node of production, or a new link between two of them | Lost: production wins |
| A link to a node that production deleted | Removed, and the log counts it |
| A deleted node of production | Back again |

- The first time, import without `-keep-new-from`: only a database that an import of this version made can tell its new nodes.
- Nodes are the same when they have the same `@id`. For a type without any `@id`, the internal `id` is used, that an export keeps.
- A field that is a pseudonym in production is an ordinary value for a new node: only the export is anonymized, not what you write in development.

### Each night, with two databases

[`deploy/refresh-dev.sh`](../deploy/refresh-dev.sh) does steps 2 and 3 with two databases that stay: it empties and fills the one that the server does not use, checks it, then gives it to the server. The applications see nothing: they talk to Kumigraph, whose address does not change. The role of the databases needs no right to create or drop a database: a database of its own is enough, or the right `CREATE` on it and on its schema `public`.

**Once**, make three secrets with the key `uri`: `kumigraph-dev-a` and `kumigraph-dev-b` have the URLs of the two databases, and `kumigraph-active` is a copy of the first one, or of the one in use. Install the chart with `database.existingSecret=kumigraph-active`. Only the script may change this secret: a tool that writes it again from Git or from a vault would undo the switch.

**The first time**, development was not made by an import: `KEEP=no` starts again from production only, with the schema of development.

```bash
KEEP=no ./refresh-dev.sh /exports
```

**Then each night**, after the export of production has arrived. It takes the newest `anonymized.r…` of the directory, and never an export with the real values.

```bash
./refresh-dev.sh /exports
```

- **A failure before the switch changes nothing** for the server, and the script ends with an error: an export that is not complete, an import that fails, fewer than 80 % of the nodes that there were (`MIN_PERCENT`), or your own check.
- **Your own check** is a command in `CHECK`, with the URL of the new database in `DATABASE_URL`. When it fails, the new database is emptied.
- **After the switch**, a server that does not become ready within 5 minutes gets its database of before again.
- **To go back** in the morning: `./refresh-dev.sh --back`. The other database is as it was at the switch, until the next refresh.
- Run it in a pod, one at a time (`concurrencyPolicy: Forbid`), in an image that has a shell, `psql`, `kubectl` and `kumigraph` (`COPY --from=livetocode/kumigraph:0.7.2 /kumigraph /usr/local/bin/`). Give it the memory of [an import](MIGRATION.md#2-try-a-copy). Its service account reads the three secrets, patches `kumigraph-active`, and patches and watches the deployment.
- The names of the secrets, of their key and of the deployment are variables, at the top of the script.

## Upgrade

1. Read the release notes. If they say so, run `kumigraph -recut` after the upgrade: it cuts the words of the searches again.
2. Change the image. Replicas are replaced one by one; requests go on. (With the relay, there is only one: writes stop for a moment.)
3. To go back, put the old image back.

For a **new major version of PostgreSQL**, follow its own procedure. The statistics must be computed again: `ANALYZE`.

## Incidents

| Symptom | Meaning | Do |
|---|---|---|
| `/health` answers 503 | PostgreSQL does not answer | Look at PostgreSQL. Servers come back by themselves |
| Errors for some seconds, then all is well | PostgreSQL switched to another server, for a failure or for maintenance. We saw about 40 seconds on a real cluster | Nothing in Kumigraph: it connects again by itself. Let the batches retry for longer than a switch takes |
| *the server is busy with other large answers* | The memory for answers is used | Page the large queries, or raise `-max-answer` with the memory |
| *may be done or not* in an error | The connection was lost, or the time was over, during the last writes and the commit | Send it again: harmless with `upsert` |
| *the mutation is done, but its answer cannot be given* | The nodes of the payload are more than `-max-answer`, or the memory for answers is used | Do not send it again. Ask for fewer fields in the payload |
| `kumigraph_retries_total` grows fast | Many writers on the same nodes | Group these writes, or send them in order |
| An export stays `Running` | It is large, or its server is stuck | Its log says when it ends |
| Disk almost full | | `/state` for the largest fields; `/alter` for the ones set aside |
