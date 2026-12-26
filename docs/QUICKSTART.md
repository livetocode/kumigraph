# Quick start

Five minutes, with Docker. You get a GraphQL API with filters, relations and mutations from a file of types.

## 1. Start

```bash
git clone https://github.com/livetocode/kumigraph.git && cd kumigraph
docker compose up -d
```

This starts PostgreSQL 18, and Kumigraph from [Docker Hub](https://hub.docker.com/r/livetocode/kumigraph), on `http://localhost:8080` with the schema [`examples/bookshop.graphql`](../examples/bookshop.graphql).
Is the port taken, by a Dgraph for example? Use `KUMIGRAPH_PORT=8090 docker compose up -d`, and that port below.

```bash
curl -s localhost:8080/health
```

## 2. Write

Nested objects are created and linked in one transaction.

```bash
curl -s localhost:8080/graphql -H 'Content-Type: application/graphql' -d '
mutation {
  addBook(input: [
    { isbn: "9780061054884", title: "The Dispossessed", price: 12.5, authors: [{ handle: "leguin", name: "Ursula K. Le Guin" }],
      reviews: [{ stars: 5, text: "Two worlds, one wall" }, { stars: 3, text: "Slow at first" }] }
    { isbn: "9780807083697", title: "Kindred", price: 9, authors: [{ handle: "butler", name: "Octavia E. Butler" }] }
  ]) { numUids book { title } }
}'
```

## 3. Read

```bash
curl -s localhost:8080/graphql -H 'Content-Type: application/graphql' -d '
{
  queryAuthor(filter: { name: { anyofterms: "guin butler" } }) {
    name
    books(filter: { price: { lt: 20 } }, order: { asc: title }) {
      title
      reviews(filter: { stars: { ge: 4 } }) { stars text }
      reviewsAggregate { count starsAvg }
    }
  }
}'
```

Any GraphQL client works: point it at `http://localhost:8080/graphql`, and introspection lists what you can do.

## 4. Look

- `http://localhost:8080/dashboard`: requests, times, errors, connections, data, live.
- `http://localhost:8080/openapi.json`: every HTTP address.
- The data is in plain tables, one for each type:

```bash
docker compose exec postgres psql -U postgres kumigraph -c 'select uid, isbn, title, price from "Book"'
```

## 5. Change the schema

Add a field to a copy of the file, and send the whole file. The token is the one of `compose.yaml`.

```bash
sed 's/price: Float @search/price: Float @search\n  pages: Int @search/' examples/bookshop.graphql |
  curl -s localhost:8080/admin/schema -H 'X-Dgraph-AuthToken: quickstart' --data-binary @-
```

`pages` is in the API at once, and the data did not move. The database now keeps this schema: the file only serves an empty database.

## 6. Stop

`docker compose down` keeps the data, `docker compose down -v` deletes it.

## Without Docker

With Go 1.27 and a PostgreSQL (17 or later) that you already have:

```bash
go run ./cmd/kumigraph -db postgres://user:password@localhost/mydb -schema examples/bookshop.graphql -addr 127.0.0.1:8080
```

## Next

- Coming from Dgraph: [MIGRATION.md](MIGRATION.md).
- Every directive, filter and mutation: [GRAPHQL.md](GRAPHQL.md).
- For production, with Kubernetes, backups and monitoring: [OPERATIONS.md](OPERATIONS.md).
