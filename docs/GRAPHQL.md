# GraphQL reference

Kumigraph takes a GraphQL schema with the directives of Dgraph, and generates the same API as Dgraph: the same queries, mutations, filters and
inputs, with the same names. This page describes that API in full. If you know Dgraph, only read the notes, which say where Kumigraph differs:

> **= Same** as Dgraph, worth knowing. &nbsp; **+ Better**: more than Dgraph does. &nbsp; **! Different**: check your application. &nbsp; **– Not supported**: refused with a clear message.

Anything without a note behaves like Dgraph. The reference version is v25.5; [COMPATIBILITY.md](COMPATIBILITY.md) says how this is tested.
Every example marked `run` on this page is executed by the test suite, in order, on the schema below.

- [Schema](#schema): [types](#types-and-scalars), [`@id`](#id-and-id), [`@search`](#search), [relations](#relations-and-hasinverse), [interfaces and unions](#interfaces-and-unions), [`@dgraph`](#dgraph-names-in-storage), [`@generate`](#generate), [`@secret`](#secret), [languages](#languages)
- [Queries](#queries): [get](#get-one-node), [query](#query-many), [filters](#filters), [sort and page](#sort-and-page), [`@cascade`](#cascade), [aggregates](#aggregates)
- [Mutations](#mutations): [add](#add), [upsert](#upsert), [update](#update), [delete](#delete), [transactions](#transactions-and-conflicts)
- [Security](#security-auth)
- [Requests over HTTP](#requests-over-http)
- [Changing the schema](#changing-the-schema)
- [Summary of the differences](#summary-of-the-differences)

## Schema

```graphql schema
enum Status { AVAILABLE BACKORDER OUT_OF_PRINT }

type Author {
  id: ID!
  handle: String! @id
  name: String! @search(by: [term, exact])
  born: Int @search
  books: [Book] @hasInverse(field: authors)
}

interface Product {
  sku: String! @id(interface: true)
  title: String! @search(by: [exact, term, regexp])
  price: Float @search
}

type Book implements Product {
  summary: String @search(by: [fulltext])
  status: Status @search
  tags: [String] @search(by: [hash])
  published: DateTime @search(by: [month])
  inStock: Boolean @search
  authors: [Author]
  reviews: [Review] @hasInverse(field: book)
}

type Game implements Product {
  players: Int
}

type Review {
  id: ID!
  stars: Int! @search
  text: String
  book: Book!
}

union Found = Book | Author

type Shelf {
  name: String! @id
  holds: [Found]
}

type Shop {
  name: String! @id
  at: Point @search
}

type Member @secret(field: "password") {
  email: String! @id
}

type Page {
  slug: String! @id
  title: String @dgraph(pred: "Page.title@en") @search(by: [exact])
  titleFr: String @dgraph(pred: "Page.title@fr")
}
```

You only write types. Dgraph and Kumigraph generate `Query`, `Mutation`, and the inputs: `getBook`, `queryBook`, `aggregateBook`, `addBook`,
`updateBook`, `deleteBook`, `AddBookInput`, `BookFilter`, `BookOrder`, `BookPatch`, `BookRef`, and so on. Read them with introspection.

### Types and scalars

| GraphQL | Column in PostgreSQL | Notes |
|---|---|---|
| `ID` | `bigint` | a `uid`, shown as `0x1a` |
| `String` | `text` | |
| `Int`, `Int64` | `integer`, `bigint` | |
| `Float` | `double precision` | |
| `Boolean` | `boolean` | |
| `DateTime` | `timestamptz` | RFC 3339 |
| `Point`, `Polygon`, `MultiPolygon` | `jsonb` | |
| an enum | `text` | |
| `[Float!] @embedding` | `real[]` | stored and read; no vector search |
| a list of scalars | an array | |

> **! Different.** Dates keep microseconds, and are read in UTC: `20:00:00-05:00` comes back as `01:00:00Z`, the same instant. Dgraph keeps nanoseconds, and the offset that was written.
>
> **+ Better.** A list of scalars keeps the order in which it was written. Dgraph sorts it by a hash.

### `ID` and `@id`

`id: ID!` is a number that the server gives. `@id` marks a field of your own that identifies a node: it is unique, and `getBook(sku: ...)` uses it.
A type may have both, and several `@id` fields. An `@id` field can be `String`, `Int` or `Int64`.

`@id(interface: true)`, on a field of an interface, makes the value unique among all the types that implement it, and adds `getProduct(sku: ...)`.

> **= Same.** The `ID` values of a database that you import are kept: links in your clients go on working.
>
> **+ Better.** Uniqueness is guaranteed by an index of PostgreSQL, not only by a check of the transaction.
>
> **+ Better.** Two types that take their `@id` from the same interface can hold the same value, and be linked. Dgraph may [link the node to itself](COMPATIBILITY.md#what-dgraph-gets-wrong).

### `@search`

`@search` makes a field usable in filters. The index decides which operators exist:

| `by` | Fields | Operators |
|---|---|---|
| `hash` | `String`, enum | `eq`, `in` |
| `exact` | `String`, enum | `eq`, `in`, `lt`, `le`, `gt`, `ge`, `between` |
| `term` (the default of `String`) | `String` | `allofterms`, `anyofterms` |
| `fulltext` | `String` | `alloftext`, `anyoftext` |
| `regexp` or `trigram` | `String`, enum | `regexp` |
| `ngram` | `String`, enum | `ngram` |
| none to give | `Int`, `Int64`, `Float` | `eq`, `in`, `lt`, `le`, `gt`, `ge`, `between` |
| none to give | `Boolean`, enum | the value itself; an enum also has `eq` and `in` |
| `year` (default), `month`, `day`, `hour` | `DateTime` | `eq`, `in`, `lt`, `le`, `gt`, `ge`, `between` |
| none to give | `Point` | `near`, `within` |

As in Dgraph, a filter on a field without `@search` does not exist in the API: the schema stays the place where you decide what is searchable.

> **+ Better.** An index only makes a filter faster: the answers do not depend on it. With `-indexes useful`, Kumigraph leaves out the indexes that small or
> empty tables do not need, and writes are faster.
>
> **+ Better.** `term` and `fulltext` cut words with the library that Dgraph uses, and find at least what Dgraph finds. They also find a word without its accents
> (`securite` finds `Sécurité`), the parts of a compound (`example` finds `www.example.com`), and French plurals as well as English ones.
>
> **! Different.** The four indexes of `DateTime` make one index of PostgreSQL. A longer interval is not slower.
>
> **– Not supported.** `hnsw` and the queries `querySimilar...`. Filters on `Polygon` and `MultiPolygon`. `near` and `within` work, without an index: they read the table.

### Relations and `@hasInverse`

A field whose type is another type is a relation. `@hasInverse(field: ...)`, on either side, ties two fields together: writing one side writes the other.

> **+ Better.** Kumigraph stores a pair once, so both sides always agree. Dgraph stores two links, and some mutations leave one of them behind
> (`remove: {book: null}`, or a delete), so you may see fewer dangling links than before.

### Interfaces and unions

A type gets the fields of its interfaces: do not repeat them. An interface has `query`, `get` (with an `ID` or an `@id(interface: true)`), `aggregate`,
`update` and `delete`, but no `add`. Give the fields of one type with a fragment. A union can be the type of a relation. Its filter chooses members with `memberTypes`.

> **+ Better.** An interface finds all the nodes of its types. In Dgraph, the nodes that are older than the interface [are missing](COMPATIBILITY.md#what-dgraph-gets-wrong).

```graphql run
mutation {
  addAuthor(input: [{ handle: "leguin", name: "Ursula K. Le Guin", born: 1929 }, { handle: "butler", name: "Octavia E. Butler", born: 1947 }]) { numUids }
  addBook(input: [
    { sku: "b1", title: "The Dispossessed", price: 12.5, status: AVAILABLE, tags: ["novel", "classic"], published: "1974-05-01T00:00:00Z", inStock: true,
      summary: "A physicist travels between two worlds", authors: [{ handle: "leguin" }], reviews: [{ stars: 5, text: "Superb" }, { stars: 3 }] }
    { sku: "b2", title: "Kindred", price: 9, status: BACKORDER, tags: ["novel"], published: "1979-06-01T00:00:00Z", inStock: false,
      summary: "A writer is pulled back in time", authors: [{ handle: "butler" }] }
  ]) { numUids }
  addGame(input: [{ sku: "g1", title: "Go", price: 30, players: 2 }]) { numUids }
  addShelf(input: [{ name: "front", holds: [{ bookRef: { sku: "b1" } }, { authorRef: { handle: "leguin" } }] }]) { numUids }
}
```
```graphql run
{
  queryProduct(order: { asc: title }) {
    __typename
    title
    ... on Book { status }
    ... on Game { players }
  }
  getShelf(name: "front") {
    holds(filter: { memberTypes: [Book], bookFilter: { inStock: true } }) {
      ... on Book { title }
    }
  }
}
```

### `@dgraph`: names in storage

`@dgraph(type: "...")` and `@dgraph(pred: "...")` give the names that a type or a field has in the database, when it is not `Type` or `Type.field`.
Use them to rename a type or a field without losing its data, and to read a database that was made with other names.

> **! Different.** Two types cannot share one Dgraph type.

### `@generate`

`@generate(query: { get: false, aggregate: false }, mutation: { delete: false })` leaves out parts of the API of a type.

### `@secret`

`@secret(field: "password")` adds a field that is hashed (bcrypt), that can be written and never read. `checkMemberPassword` tells whether a password is right.

```graphql run
mutation { addMember(input: [{ email: "ann@example.com", password: "correct horse" }]) { numUids } }
```
```graphql run
{ checkMemberPassword(email: "ann@example.com", password: "correct horse") { email } }
```

> **= Same.** The hashes of Dgraph are imported as they are: nobody has to change a password.

### Languages

Several fields can hold one text in several languages, with `@dgraph(pred: "Page.title@en")`. A field may also ask for the first language that has a value, `Page.title@fr:en`: it is read-only.

### Directives that are refused

> **– Not supported.** `@custom`, `@remote`, `@lambda`, `@lambdaOnMutate`, `@default`, and the ones of Apollo Federation (`@key`, `@extends`, `@external`, `@requires`,
> `@provides`). The schema is refused, with the name of the directive: nothing is accepted and then ignored.

## Queries

### Get one node

By `ID` or by an `@id` field. The answer is `null` when there is none. With several `@id` arguments, the node must match them all.

```graphql run
{ getBook(sku: "b1") { title authors { name } } }
```

### Query many

```graphql run
{
  queryBook(filter: { status: { eq: AVAILABLE }, price: { lt: 20 } }, order: { asc: title }, first: 10) {
    title
    reviews(filter: { stars: { ge: 4 } }) { stars text }
  }
}
```

Every relation takes `filter`, `order`, `first` and `offset`, at any depth. Aliases, fragments, variables, `@skip` and `@include` work everywhere.

> **+ Better.** One field of `Query` is one SQL statement, whatever its depth: no N+1 queries, and all that is below it shows the database at one moment.

### Filters

Fields side by side are combined with *and*. `and`, `or` and `not` combine filters; `has` asks that a field has a value; `id: [...]` lists nodes.

> **= Same.** `or` next to other fields is an *or* with them too: `{ inStock: true, or: [{ a }, { b }] }` means `inStock or a or b`.
> For `inStock and (a or b)`, write `{ inStock: true, and: [{ or: [{ a }, { b }] }] }`.

```graphql run
{
  queryBook(filter: {
    title: { regexp: "/^the/i" }
    and: [{ or: [{ tags: { eq: "classic" } }, { published: { between: { min: "1975-01-01", max: "1980-01-01" } } }] }]
    not: { inStock: false }
    has: [summary, authors]
  }) { sku }
  words: queryBook(filter: { summary: { alloftext: "worlds travel" } }) { sku }
  terms: queryAuthor(filter: { name: { anyofterms: "butler guin" }, born: { in: [1929, 1947] } }) { name }
}
```

> **! Different.** Two operators on one field are always refused, with the message of Dgraph: *expects only one filter function*. Dgraph only refuses the ones written directly in a query
> on a field with one index. Given in a variable, or on a field with several indexes, Dgraph applies one of them, picked at random.
> Write `day: { ge: "..." }, and: [{ day: { lt: "..." } }]`, or use `between`. **Look for these filters before you migrate**: the relay finds them (see [MIGRATION.md](MIGRATION.md)).
>
> **+ Better.** `in: []`, `not: {}` and an empty object in `or` have an answer. Dgraph fails on them.

Geography, with distances in meters:

```graphql run
mutation { addShop(input: [{ name: "Harbor", at: { latitude: 45.50, longitude: -73.55 } }]) { numUids } }
```
```graphql run
{ queryShop(filter: { at: { near: { coordinate: { latitude: 45.51, longitude: -73.56 }, distance: 2000 } } }) { name } }
```

### Sort and page

`order: { desc: price, then: { asc: title } }`, `first` and `offset`. Without `order`, nodes come in the order of their `uid`.

```graphql run
{ queryProduct(order: { desc: price, then: { asc: title } }, first: 2, offset: 1) { title price } }
```

> **= Same.** A node without the value that you sort by comes last. A negative `first` takes the last nodes, and is refused with an `order`.
>
> **! Different.** Nodes with equal values come in the order of their `uid`. Dgraph may choose another one: end your `order` with a unique field when you page and the choice matters.

### `@cascade`

`@cascade` removes the nodes that miss one of the requested fields, or whose relation is empty after its filter. `@cascade(fields: ["reviews"])` only looks at some fields.

```graphql run
{ queryBook @cascade(fields: ["reviews"]) { title reviews(filter: { stars: { eq: 5 } }) { stars } } }
```

### Aggregates

`aggregateBook` counts and computes over the nodes of a filter. Each list also has its own: `reviewsAggregate`. Numbers have `Min`, `Max`, `Sum` and `Avg`; texts and dates have `Min` and `Max`.

```graphql run
{
  aggregateBook(filter: { inStock: true }) { count priceAvg titleMin publishedMax }
  queryBook { title reviewsAggregate { count starsAvg } }
}
```

> **+ Better.** Aggregates can be asked under several nested relations. Dgraph fails on some of these queries (*Some variables are declared multiple times*).

### Subscriptions

A type with `@withSubscription` can be watched: the client gets the answer of its query, then a new one each time that its data changes.

```graphql
type Order @withSubscription { number: String! @id  status: String @search(by: [hash]) }
```

```graphql
subscription { queryOrder(filter: { status: { eq: "open" } }) { number status } }
```

A subscription has one field: `getOrder`, `queryOrder` or `aggregateOrder`. It goes through a WebSocket on `/graphql`, with one of these protocols:

| Protocol | Libraries |
|---|---|
| `graphql-transport-ws` | [graphql-ws](https://github.com/enisdenjo/graphql-ws), and the recent versions of Apollo, urql and Relay |
| `graphql-ws` | the older `subscriptions-transport-ws`: the only one that Dgraph has |

```js
import { createClient } from "graphql-ws";

const client = createClient({ url: "ws://localhost:8080/graphql", connectionParams: { "X-Auth-Token": token } });
client.subscribe({ query: "subscription { queryOrder { number status } }" }, { next: console.log, error: console.error, complete: () => {} });
```

A browser cannot send headers with a WebSocket: the token goes in `connectionParams`, under the name of its header. The rules of `@auth` apply to each answer.

> **= Same.** The server asks the query again every second (`-poll-interval`), and sends the answer when the data changed. Each replica does it for its own clients: see [what it costs](OPERATIONS.md#subscriptions). Changes that follow each other within a second give one answer. The subscription ends with `complete` when the
> token expires and when the schema changes: the client subscribes again.
>
> **+ Better.** Nothing is asked again while nothing is written. The current protocol is accepted too. The number of subscriptions has a limit, `-max-subscriptions`. With `Dgraph.Allow-Origin`, a page of another site cannot open a WebSocket.

## Mutations

### Add

`addBook(input: [...])` creates nodes, and the nodes below them. An object that gives the `ID` or the `@id` of an existing node links to it; its other fields are ignored. The answer can read the nodes back, and `numUids` counts the new ones.

### Upsert

With `upsert: true`, a node whose `@id` exists is updated instead of refused.

```graphql run
mutation { addBook(input: [{ sku: "b2", title: "Kindred", price: 8.5 }], upsert: true) { numUids book { price status } } }
```

> **+ Better.** Upserting a node with the values that it already has writes nothing: a job that sends everything again each night mostly reads.
>
> **+ Better.** A node can link to one that comes later in the same upsert. Dgraph [refuses the mutation](COMPATIBILITY.md#what-dgraph-gets-wrong).

### Update

A filter, then `set`, `remove` or both. `set` replaces a value and adds to a list or to a relation. `remove` takes away a value (`null`: whatever it is), an item, or a link.

```graphql run
mutation {
  updateBook(input: {
    filter: { sku: { eq: "b1" } }
    set: { price: 11, tags: ["award"] }
    remove: { tags: ["classic"], summary: null }
  }) { numUids book { price tags summary } }
}
```

### Delete

```graphql run
mutation { deleteReview(filter: { stars: { lt: 4 } }) { numUids msg review { stars } } }
```

> **= Same.** Deleting a node removes its links, not the nodes at the other end.

### Transactions and conflicts

> **= Same.** Each field of a mutation (`addBook`, then `updateAuthor`) is a transaction, and they run in order. When one fails, the next ones do not run, and the ones before stay.
>
> **+ Better.** Two mutations in conflict are run again by the server, up to 5 times. Dgraph gives the client the error *Transaction has been aborted. Please retry*.
>
> **+ Better.** A mutation is on disk before its answer is sent. With its default options, Dgraph survives a crash of its process, not always one of the machine.

## Security: `@auth`

`@auth` gives rules for `query`, `add`, `update` and `delete`. A rule is a GraphQL query that must find the node, or a comparison with a claim of the token. Rules combine with `and`, `or` and `not`.

```graphql
type Note @auth(
  query: { or: [
    { rule: "{$ROLE: { eq: \"ADMIN\" } }" }
    { rule: "query($USER: String!) { queryNote(filter: { owner: { eq: $USER } }) { id } }" }
  ]}
  add: { rule: "query($USER: String!) { queryNote(filter: { owner: { eq: $USER } }) { id } }" }
) {
  id: ID!
  owner: String! @search(by: [hash])
  text: String
}

# Dgraph.Authorization {"VerificationKey":"...","Header":"X-Auth-Token","Namespace":"https://example.com/claims","Algo":"RS256","Audience":["my-app"],"ClosedByDefault":true}
```

The last line, a comment at the end of the schema, says how to check the tokens: `VerificationKey` and `Algo` (`HS256/384/512`, `RS256/384/512`), or `JWKUrl` / `JWKUrls` for the keys of an identity provider.
`Header` names the HTTP header of the token and `Namespace` the claim that holds the variables. With `ClosedByDefault`, a request without a token is refused everywhere.

As in Dgraph, `queryNote` hides what it may not show, `update` and `delete` leave alone what they may not touch, and `add` fails as a whole when a new node breaks its rule.

> **! Different, always stricter.**
> - `not` on a combined rule (`not: { or: [...] }`) means what it says.
> - The rules of a type also apply when it is reached through a relation to its interface or its union. Dgraph then only applies the rules of the interface.
> - `first` and `offset` at the top of a rule are refused.
> - `-require-audience` refuses a token without an audience, when the schema gives one. Dgraph accepts it, so this is an option.
>
> **+ Better.** Rules are part of the SQL statement: they are evaluated with the query, on the same data.
>
> **– Not supported.** Rules that use DQL. The ACL and the tenants of Dgraph: they belong to its engine.

## Requests over HTTP

`POST /graphql` with `application/json` (`query`, `variables`, `operationName`) or `application/graphql`, or `GET /graphql?query=...`. The body may be compressed with gzip, and the answer is when the client accepts it.
`/openapi.json` describes all the addresses. Administration is in [OPERATIONS.md](OPERATIONS.md).

- **CORS**: open by default, or limited by lines `# Dgraph.Allow-Origin "https://example.com"` in the schema.
- **Caching**: `query @cacheControl(maxAge: 15) { ... }` sets the header `Cache-Control`.
- **Persisted queries**: the protocol of Apollo. They are kept in memory: a client sends a query again after a restart, which the protocol plans for.

> **+ Better.** With the header `X-Kumigraph-Explain: sql`, `plan` or `analyze`, an administrator gets the SQL of a request, and how PostgreSQL runs it, in `extensions`.
>
> **! Different.** `extensions.touched_uids` and `extensions.tracing` are not sent: they count the work of the engine of Dgraph.
>
> **+ Better.** Limits protect the server: the time of a request, the size of a body and of an answer, and the number of nodes that a query could give, estimated before it runs. All can be changed.

**DQL is not supported**, in any form: `/query`, `/mutate` and `/commit` do not exist.

## Changing the schema

Send the whole new schema to `/admin/schema`, or use `updateGQLSchema` on `/admin`. The requests wait while the tables change, usually for a fraction of a second, then go on. New indexes are made in the background, and filters already work meanwhile.

> **= Same.** Removing a field or a type keeps its data. It is there again when the field comes back. `/alter` with `{"drop_attr": "Book.price"}` deletes it for good.
>
> **+ Better.** The change is one transaction: it happens completely, or not at all. A change that the data does not allow (a value that is not a number, two nodes with the same new `@id`) is refused, and says why.
>
> **+ Better.** With `-follow-fields`, values follow a field that moves between a type and its interface. Dgraph leaves them behind. See [OPERATIONS.md](OPERATIONS.md#moving-a-field-to-an-interface).

## Summary of the differences

| | Kumigraph |
|---|---|
| **Look at these before migrating** | two operators on one field are refused; dates keep microseconds and come back in UTC; some `@auth` rules are stricter |
| **Better** | consistent inverse links; wider word search; conflicts retried; one SQL statement for each query; durable writes; transactional schema changes; [answers that Dgraph gets wrong](COMPATIBILITY.md#what-dgraph-gets-wrong) |
| **Not supported** | DQL, `@custom`, `@lambda`, `@default`, federation, vector search, filters on polygons, ACL and tenants |
| **Limits of PostgreSQL** | `@search(by: [exact])` refuses a text above about 2,700 bytes once compressed; names of types have 63 characters at most, and cannot be `uid_seq` nor start with `pg_` |
