<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/images/logo-dark.svg">
    <img src="docs/images/logo.svg" alt="Kumigraph" width="440">
  </picture>
</p>

<p align="center">
  <b>A drop-in replacement for the GraphQL API of Dgraph, backed by PostgreSQL.</b><br>
  Same schema, same queries, same administration. GraphQL only, no DQL.
</p>

<p align="center">
  <a href="docs/QUICKSTART.md">Quick start</a> ·
  <a href="docs/MIGRATION.md">Migrate from Dgraph</a> ·
  <a href="docs/GRAPHQL.md">GraphQL reference</a> ·
  <a href="docs/PERFORMANCE.md">Performance</a> ·
  <a href="docs/ARCHITECTURE.md">Architecture</a> ·
  <a href="docs/OPERATIONS.md">Operations</a>
</p>

---

Write the types of your application:

```graphql
type Author {
  handle: String! @id
  name: String! @search(by: [term])
  books: [Book] @hasInverse(field: authors)
}

type Book {
  isbn: String! @id
  title: String! @search(by: [term, exact])
  price: Float @search
  authors: [Author]
}
```

Get a complete API: nested mutations, filters, sorting, pages, aggregates and access rules.

```graphql
query {
  queryAuthor(filter: { name: { anyofterms: "guin butler" } }) {
    name
    books(filter: { price: { lt: 20 } }, order: { asc: title }) { title price }
    booksAggregate { count priceAvg }
  }
}
```

That is what [Dgraph](https://github.com/dgraph-io/dgraph) does, and it is a very good idea. Kumigraph gives you the same API with PostgreSQL underneath, in tables that you can read.

## Why

Many teams chose Dgraph for its GraphQL API, not for its distributed graph engine. They still have to operate that engine: its own backups, memory, upgrades and failures.
PostgreSQL is already there, already backed up, and offered by every cloud. If your data fits on one machine, and most does, you can keep the first and drop the second.

- **Your clients do not change.** The generated API is the same, down to the names of the inputs, because it comes from the code of Dgraph. All its end-to-end GraphQL tests that are in scope pass.
- **It is faster.** With the same data, CPUs and memory, it answers from 2 to more than 100 times as many requests as Dgraph v25.5, depending on the query; the median of our cases is 11 times. See [the method and all the numbers](docs/PERFORMANCE.md).
- **It is simpler to run.** One 20 MB program without state, and one PostgreSQL. Backups, replicas and failover are the ones that you know.
- **Data stays correct.** Both sides of a relation are one row. Mutations are durable before they are answered. Conflicts are tried again for you. A schema change happens completely, or not at all. And some [answers that Dgraph gets wrong](docs/COMPATIBILITY.md#what-dgraph-gets-wrong) are right.
- **You can move safely.** [One command](docs/MIGRATION.md#1-check-that-it-fits) reads your Dgraph and reports what would work and what would not. Then a relay runs Dgraph and Kumigraph side by side on your real traffic, reports each difference, and switches in both directions.
- **You can see what happens.** A live dashboard, Prometheus metrics, slow requests in the log, and the SQL plan of any request.

<img src="docs/images/dashboard.png" alt="The dashboard of Kumigraph">

## Start

```bash
git clone https://github.com/livetocode/kumigraph.git && cd kumigraph
docker compose up -d
curl -s localhost:8080/graphql -H 'Content-Type: application/graphql' -d '{ queryBook { title } }'
```

The image is [`livetocode/kumigraph`](https://hub.docker.com/r/livetocode/kumigraph) on Docker Hub, for amd64 and arm64.

Then follow the [quick start](docs/QUICKSTART.md): five minutes, from an empty database to a schema change.

## Is it for you?

| Yes, if | No, if |
|---|---|
| Your applications use the GraphQL API of Dgraph | They use DQL, or a Dgraph client library |
| You start a project, and want an API from a schema of types | You need `@custom`, `@lambda` or federation |
| Your data fits in one PostgreSQL | You need to shard writes across machines |
| | You need vector search in the API |

**And PostGraphile, or Hasura?** They start from the tables that you already have, and make an API from them. Kumigraph starts from a GraphQL schema, and makes the tables: the API is the one of Dgraph, and it does not read existing tables.

A schema that asks for something that is not supported is refused, with its name. Nothing is accepted and then ignored.

**Maturity.** Kumigraph is young. It has been compared with Dgraph on thousands of requests, and tested through provoked failures, but it does not have years of production behind it. The relay is there so that you do not have to take our word for it.

## Documentation

| | |
|---|---|
| [Quick start](docs/QUICKSTART.md) | From nothing to a first query |
| [GraphQL reference](docs/GRAPHQL.md) | Schema, queries, mutations and security, with every difference from Dgraph |
| [Authentication](docs/AUTHENTICATION.md) | API keys, OpenID Connect and Microsoft Entra ID, and who may administer |
| [Migrating from Dgraph](docs/MIGRATION.md) | Check, copy, compare, switch, with a way back at each step |
| [Day 2 operations](docs/OPERATIONS.md) | Install, configure, secure, watch, diagnose, back up, export, anonymize, upgrade |
| [Architecture](docs/ARCHITECTURE.md) | How it is made, and why |
| [Performance](docs/PERFORMANCE.md) | A benchmark that you can run again |
| [Compatibility](docs/COMPATIBILITY.md) | How it is tested against Dgraph |
| [Roadmap](docs/ROADMAP.md) · [Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) | |

## Thanks

Kumigraph stands on [Dgraph](https://github.com/dgraph-io/dgraph). Its authors designed the API, and the packages that read a schema and generate it here derive from theirs, as does the test suite. [NOTICE](NOTICE) says which files. Thank you.

The rest was written by **Claude Opus 5.6** and reviewed by **Gemini Neon**, under human direction.

*Kumi* (組) is Japanese for putting together, as in *kumihimo*, braided cord. The two strands of the logo are GraphQL and PostgreSQL.

## License

[Apache License 2.0](LICENSE). Kumigraph is an independent project, neither affiliated with nor endorsed by Dgraph, whose name is a trademark of its owner.
