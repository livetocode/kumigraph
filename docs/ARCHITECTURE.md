# Architecture

This page explains how Kumigraph is made, and why. It is for those who will change it, and for those who must decide to depend on it.

## The problem

Dgraph is two things: a GraphQL API that a schema generates, and a distributed graph engine underneath. Many applications chose it for the first one.
They then have to operate the second: its own storage, its own backups, its own memory profile, its own failure modes.

Kumigraph keeps the API and replaces the engine by PostgreSQL, which most teams already know how to run, back up, secure and query.

**Goals**, in order:
1. *A safe replacement.* The same schema file, queries, mutations and administration addresses. Clients do not change.
2. *Correct data.* An error is never swallowed; a mutation happens completely or not at all.
3. *Little to operate.* One program without state, one PostgreSQL.
4. *Fast enough that nobody has to think about it.* See [PERFORMANCE.md](PERFORMANCE.md).

**Not goals**: DQL, a general graph engine, sharding across machines, a second database engine before somebody needs one.

## Overview

```mermaid
flowchart LR
  A[Applications] -->|GraphQL over HTTP| K
  subgraph K[Kumigraph, any number of replicas]
    direction LR
    S[schema<br/>parse, validate,<br/>generate the API] --> P[plan<br/>logical query]
    P --> G[postgres<br/>one SQL statement]
  end
  G --> D[(PostgreSQL<br/>one table for each type)]
  O[Prometheus<br/>/dashboard] -.-> K
```

A replica has no state of its own: the schema is in the database, with a version number. Replicas read that number every 2 seconds, and each write checks it.
Replicas may start together on an empty database: one of them makes the tables under a lock of PostgreSQL, and the others wait for it, then use its schema.

### From a request to an answer

```mermaid
sequenceDiagram
  participant C as Client
  participant H as server
  participant S as schema
  participant P as plan
  participant Q as postgres
  C->>H: POST /graphql
  H->>S: parse, validate (cached by query text)
  H->>P: Build, with the rules of @auth for this token
  P->>Q: a tree of nodes, filters, orders, pages
  Q->>Q: write one SQL statement, every value as a parameter
  Q-->>H: rows of JSON arrays, streamed
  H-->>C: JSON, the keys written by Go
```

### Subscriptions

The server asks the query again at an interval and compares the data, like Dgraph. The clients that send the same query with the same claims and the same expiry share one loop, so a thousand of them cost one query a second.

Before that, one loop for the whole server compares `pg_current_snapshot()` with the one of the last interval. It is the set of transactions that a query sees, so it changes with each commit, whoever made it, and costs nothing to the writes. If it is the same, no query is asked. A query is also asked once more after a client joins it, and after an error. The snapshot is the one of the whole PostgreSQL server: writes in its other databases change it too.

These loops use at most half of the connections to PostgreSQL. A client that is slow to read gets the last answer, not all of them. Each replica has its own loops, so [the queries are multiplied by the number of replicas](OPERATIONS.md#subscriptions). In return it needs nothing from the others: it sees in the database what they write. A client whose replica stops connects again, to any of them, and gets the current answer first.

`LISTEN`/`NOTIFY` would be faster to react, but would make each write slower, and would not tell which answers changed. It can come later without changing the clients.

## Packages

| Package | Role | Origin |
|---|---|---|
| `schema` | Parses the schema, checks it, generates the API, validates requests, introspection | Dgraph, modified |
| `authorization` | Reads and checks tokens: keys, JWKS, audience | Dgraph, modified |
| `model` | The stored types: fields, relations, indexes. Knows nothing of a database | new |
| `plan` | The logical form of a query, and the conditions of `@auth`. Knows nothing of SQL | new |
| `postgres` | Layout of the tables, SQL, writes, migrations, import, export, limits | new |
| `server` | HTTP, administration, metrics, explain, OpenAPI | new |
| `anonymize` | The rules that leave out or replace values in an export | new |
| `relay` | Double writes and comparison during a migration | new |
| `internal/logs` | The log: its format, the names of the requests, what is left out | new |
| `internal/dashboard` | The page of `/dashboard` | new |
| `assess` | What of a Dgraph would work, and the report about it | new |
| `cmd/kumigraph`, `cmd/relay`, `cmd/record` | The three programs | new |

The dependency goes one way: `server` → `postgres` → `plan` → `model`, `schema`.

**Why reuse the code of Dgraph for the schema?** Generating the API has hundreds of small rules: names of inputs, which filters exist for which index, what an interface gives.
Rewriting them would give an API that is almost the same, and "almost" breaks clients. The files stay close to the originals so that they can be compared with a later version.

**Why rewrite the resolvers?** In Dgraph they produce DQL. Translating DQL to SQL would mean writing the engine again. They served as the reference for the meaning of each operation.

## Storage

One table for each type, one typed column for each field. For this schema:

```graphql
type Author    { handle: String! @id  name: String!  books: [Book] @hasInverse(field: authors) }
type Book      { isbn: String! @id  title: String! @search(by: [exact, term])  publisher: Publisher  authors: [Author] }
type Publisher { name: String! @id  books: [Book] @hasInverse(field: publisher) }
```

`kumigraph -schema schema.graphql -ddl` prints:

```sql
CREATE TABLE "Author" (uid bigint PRIMARY KEY DEFAULT nextval('uid_seq'), "handle" text COLLATE "C", "name" text COLLATE "C");
CREATE TABLE "Book" (uid bigint PRIMARY KEY DEFAULT nextval('uid_seq'), "isbn" text COLLATE "C", "title" text COLLATE "C",
                     "title.term" text[] COLLATE "C", "publisher" bigint);
CREATE TABLE "Publisher" (uid bigint PRIMARY KEY DEFAULT nextval('uid_seq'), "name" text COLLATE "C");
CREATE TABLE "Author.books" (src bigint NOT NULL, dst bigint NOT NULL, PRIMARY KEY (src, dst));

CREATE UNIQUE INDEX "Book.isbn.btree" ON "Book" ("isbn");
CREATE INDEX "Book.title.btree" ON "Book" ("title");
CREATE INDEX "Book.title.term.gin" ON "Book" USING gin ("title.term");
CREATE INDEX "Book.publisher.btree" ON "Book" ("publisher", uid);   -- and so on
```

- **`uid`** comes from one sequence for the whole database, like in Dgraph. The identifiers of an imported database are kept.
- **Relations.** A pair is stored once. With a single side, it is a column (`Book.publisher`); with lists on both sides, a table (`Author.books`). `@hasInverse` is then a fact of the storage, not a second write that could be missed.
- **Interfaces** have no table: a query on an interface reads the table of each type that implements it. A union too.
- **Words.** `term` and `fulltext` keep their words in an array next to the text, with a GIN index. They are cut by the library that Dgraph uses, because the text search of PostgreSQL cuts and stems differently.
- **Order.** `COLLATE "C"` compares bytes, like Dgraph.
- **No foreign key.** A delete removes the links in the same transaction, and an import may hold links to nodes that do not exist.
- One extension, `pg_trgm`, for `regexp`. `-trigram=false` does without it.

These tables are in the schema `public`. What Kumigraph keeps for itself (the versions of the GraphQL schema, the exports in progress, the last import) is in a schema of its own, `kumigraph`: a type may have any of these names.

These tables are readable on purpose: reports and data science can use SQL directly, on a replica for example. Do not write to them, since searches rely on the extra columns. The names of the tables are not a stable contract yet.

## Reads

A field of `Query` becomes **one SQL statement**, whatever its depth. Relations are nested subqueries that build JSON in PostgreSQL:

```graphql
{ queryPublisher(order: {asc: name}, first: 10) { name books(filter: {title: {eq: "Kindred"}}) { title authors { name } } } }
```
```sql
SELECT json_build_array(t1."name",
  (SELECT json_agg(t4.j) FROM (
    SELECT json_build_array(t3."title",
      (SELECT json_agg(t6.j) FROM (SELECT json_build_array(t5."name") AS j FROM "Author" t5, "Author.books" t7
        WHERE t7.dst = t3.uid AND t5.uid = t7.src ORDER BY t5.uid) t6)) AS j
    FROM "Book" t3 WHERE t3."publisher" = t1.uid AND t3."title" = $1::text ORDER BY t3.uid) t4)) AS j
FROM (SELECT t8.uid, t8."name" FROM "Publisher" t8 ORDER BY t8."name" NULLS LAST, t8.uid LIMIT $2) t1
ORDER BY t1."name" NULLS LAST, t1.uid
```

- **Arrays, not objects.** PostgreSQL returns the values without their names, and Go writes the keys. It was measurably faster than `row_to_json`.
- **Pages first.** The page is chosen with the few columns that it needs, before relations are read.
- **Streaming.** The root list comes one row at a time, so a large answer is never whole in the memory of PostgreSQL.
- **Descending pages.** An index read backwards starts with the missing values, which these pages want last. The statement reads the values first, and the nodes without one only if the page is not full. It needs the index of `@search` on the first key.
- **Aggregates together.** When a query counts one relation in several ways, and one of them takes all its nodes, one read gives them all.
- **Fields at once.** The fields of one request run on up to 4 connections, as long as less than half of the pool is in use.
- **JIT is off.** Its compilation takes longer than these queries. `jit=on` in the URL turns it on again.
- **Dates are in UTC**, whatever the time zone of PostgreSQL.

## Writes

A field of `Mutation` is one transaction.

1. The input is read into nodes and references, and the nodes that exist are locked, always in the same order, so that two mutations rarely block each other.
2. The rules of `@auth` are checked on what was found, then on what was created.
3. Rows and links are written in batches: 100 objects take a few statements, not hundreds.
4. A row that already has the right values is left alone.
5. The last writes, the read of the payload and the commit go to PostgreSQL together, so a small mutation takes two exchanges. A rule on the new nodes takes more: it is checked before the commit.

As in Dgraph, a payload that cannot be given, because it is too large, does not undo the mutation: its error says that the mutation is done.

A conflict (deadlock, the same new `@id` twice at once) or a lost connection is tried again by the server, when nothing can have been written twice.

## Schema changes

The new schema is compiled first: an error there changes nothing. Then one transaction moves the tables from the old layout to the new one, and records the schema.

- What the schema no longer has is **set aside**, under a name that GraphQL cannot produce, and is found again if it comes back.
- A change of type converts the values, or refuses if one does not convert.
- Indexes that only serve speed are created afterwards, `CONCURRENTLY`, by one replica. Filters already give the same answers meanwhile.
- The other replicas see the new version, and load it before they answer again.

## Security

- **`@auth`** becomes conditions in the SQL statement itself. There is no second pass that could be forgotten, and nothing is read that may not be shown.
- **No injection.** Every value is a parameter. Names come from the schema, which GraphQL limits to letters, digits and underscores, and are quoted.
- **Administration** needs an allowed address *and* the token, like Dgraph.
- **Limits**: time of a request, size of the body and of the answer, all the answers together, nodes estimated before the query runs, 500 levels.
- **Logs** never hold variables, values or tokens. The image has no shell, and runs without rights.

## When something breaks

| What happens | What clients see |
|---|---|
| PostgreSQL restarts, or fails over | Requests wait up to 15 seconds, then go on. The ones that might have written answer with an error that says so |
| Kumigraph stops | The other replicas go on. A mutation in progress is undone by PostgreSQL |
| The disk of PostgreSQL is full | Writes are refused, reads go on |
| A query is too large | It is refused, before or while it runs. Others are not affected. A mutation is done, without its answer |

`compat/faults/faults.py` provokes these failures while clients write, then counts what is lost, doubled or half done.

## The relay

For the time of a migration, `relay` stands between the application and both databases.

```mermaid
flowchart LR
  A[Application] --> R[relay]
  R -->|every request| D[(active:<br/>Dgraph)]
  R -->|1. write to disk| Q[[queue]]
  Q -->|2. same writes, same order| K[(other:<br/>Kumigraph)]
  R -.->|compare the answers,<br/>read the written nodes again| K
```

The active database answers. The other one gets the same writes from a queue on disk, so it can be down without consequence. Reads are compared on the side, and written nodes are read again in both databases.
Roles can be switched at any time, in both directions, so going back stays possible after the move. See [MIGRATION.md](MIGRATION.md).

## Decisions

| Decision | Alternative | Why |
|---|---|---|
| Reuse the schema package of Dgraph | Write it again | The generated API must be identical |
| A table for each type | One table of triples | Typed columns, real statistics, indexes that PostgreSQL knows how to use, data that people can read |
| One SQL statement for each query field | A loader that batches | One moment in time, one round trip, no N+1 by construction |
| Words cut in Go | Text search of PostgreSQL | It must find what Dgraph finds |
| A relay outside the server | Double writes in the server | It disappears after the migration, and the server stays simple |
| Refuse what is not supported | Accept and ignore | A schema that loads is a schema that works |
| Only PostgreSQL | Several engines | `plan` would allow another one; nobody needs it yet |
