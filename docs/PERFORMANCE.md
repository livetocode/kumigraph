# Performance

The same requests, on the same data, with the same resources: Dgraph, then Kumigraph with PostgreSQL. Everything here can be run again with one command.

**In short.** Kumigraph answered more requests per second in every case: from 2 to 343 times as many, with a median of 11.
The gap is smallest for counts and searches in long texts, and largest for regular expressions, which is one case that you may not have.

## Results

Requests answered per second, and time of a request in milliseconds. *Clients* is how many requests are in progress at once. Medians of 3 rounds.

| Case | Clients | Dgraph, req/s | Kumigraph, req/s | Ratio | Dgraph, p50 / p95 ms | Kumigraph, p50 / p95 ms |
|---|---:|---:|---:|---:|---:|---:|
| `get` | 1 | 1,573 | 6,433 | **4.1×** | 0.62 / 0.70 | 0.15 / 0.18 |
| `get` | 16 | 6,621 | 35,654 | **5.4×** | 2.3 / 3.9 | 0.42 / 0.73 |
| `list` | 1 | 85.6 | 1,658 | **19×** | 10.0 / 18.2 | 0.55 / 1.0 |
| `list` | 16 | 151 | 3,758 | **25×** | 106 / 157 | 2.8 / 5.1 |
| `regexp` | 1 | 4.5 | 1,040 | **233×** | 227 / 243 | 0.78 / 2.2 |
| `regexp` | 16 | 6.8 | 2,344 | **343×** | 2104 / 2819 | 4.1 / 43.0 |
| `terms` | 1 | 165 | 4,292 | **26×** | 5.2 / 9.2 | 0.23 / 0.27 |
| `terms` | 16 | 74.5 | 14,961 | **201×** | 211 / 342 | 0.82 / 1.3 |
| `fulltext` | 1 | 103 | 372 | **3.6×** | 9.2 / 13.0 | 2.2 / 7.8 |
| `fulltext` | 16 | 293 | 752 | **2.6×** | 52.9 / 86.7 | 12.2 / 62.8 |
| `nest2` | 1 | 1,431 | 5,191 | **3.6×** | 0.66 / 0.85 | 0.19 / 0.23 |
| `nest2` | 16 | 4,737 | 21,968 | **4.6×** | 3.0 / 6.3 | 0.59 / 1.0 |
| `nest4` | 1 | 202 | 4,455 | **22×** | 4.1 / 9.1 | 0.21 / 0.30 |
| `nest4` | 16 | 79.9 | 16,245 | **203×** | 177 / 363 | 0.78 / 1.3 |
| `nest6` | 1 | 46.1 | 419 | **9.1×** | 15.9 / 48.7 | 2.3 / 3.7 |
| `nest6` | 16 | 29.3 | 800 | **27×** | 546 / 738 | 11.0 / 58.5 |
| `fanout` | 1 | 9.6 | 44.2 | **4.6×** | 98.1 / 169 | 21.9 / 27.5 |
| `fanout` | 16 | 11.0 | 85.2 | **7.8×** | 1432 / 1659 | 192 / 213 |
| `cascade` | 1 | 17.2 | 688 | **40×** | 47.4 / 111 | 1.4 / 2.1 |
| `cascade` | 16 | 19.1 | 1,591 | **83×** | 782 / 1233 | 5.9 / 48.4 |
| `count` | 1 | 208 | 415 | **2.0×** | 3.6 / 10.4 | 1.0 / 7.8 |
| `count` | 16 | 299 | 951 | **3.2×** | 37.1 / 130 | 7.9 / 59.3 |
| `aggregate` | 1 | 21.4 | 168 | **7.9×** | 31.2 / 174 | 3.3 / 17.7 |
| `aggregate` | 16 | 23.4 | 339 | **14×** | 666 / 1041 | 33.1 / 84.9 |
| `upsert` | 1 | 421 | 1,441 | **3.4×** | 2.0 / 4.0 | 0.67 / 0.85 |
| `upsert` | 16 | 927 | 3,470 | **3.7×** | 12.4 / 37.1 | 3.6 / 6.8 |
| `upsert100` | 1 | 14.6 | 126 | **8.6×** | 52.4 / 107 | 7.7 / 8.9 |
| `upsert100` | 4 | 17.3 | 230 | **13×** | 189 / 413 | 12.7 / 43.8 |
| `resend100` | 1 | 15.3 | 209 | **14×** | 51.7 / 115 | 4.6 / 5.5 |
| `resend100` | 4 | 16.6 | 387 | **23×** | 182 / 417 | 8.0 / 31.4 |

| Case | What it asks |
|---|---|
| `get` | One node by its `@id` |
| `list` | Two filters, a sort, a page of 50 |
| `regexp` | A regular expression, sorted, 50 nodes |
| `terms` | All of two words in a title |
| `fulltext` | All of two words in long texts |
| `nest2` | An author and the books |
| `nest4` | A customer, the orders, the lines, the books |
| `nest6` | Six levels, a page at each one |
| `fanout` | 100 publishers with all their books and reviews |
| `cascade` | Books that have a review of 1 star |
| `count` | Count the nodes of a filter |
| `aggregate` | Mean, minimum and maximum of a filter |
| `upsert` | Upsert an order with 3 new lines |
| `upsert100` | The same, 100 orders at a time |
| `resend100` | Send 100 orders again, unchanged |

The requests are in `bench/generate.py`.

### Are the answers the same?

The benchmark compares them: 1,404 of 1,406 read requests got the same answer from both. The two others are searches with `alloftext`, where Kumigraph finds a few more texts, because it also knows French stems (see [GRAPHQL.md](GRAPHQL.md#search)).

Kumigraph gave no error in 1.17 million requests. Dgraph gave 9 in 160,000: conflicts between upserts, that a client has to try again. Kumigraph does it by itself.

### Other numbers

| | Dgraph | Kumigraph and PostgreSQL |
|---|---:|---:|
| On disk, once loaded | 887 MB | 1,016 MB |

Some of the throughput of Dgraph falls when clients go from 1 to 16 (`terms`, `nest4`). We saw it in each round, with 2 CPUs set by a quota; we did not look for the reason, and whole CPUs may behave differently.

## Method

- **Data**: a bookshop that a script generates: publishers, authors, books, customers, orders and their lines, reviews. 736,898 nodes, 5.8 million triples. A few authors have most of the books and a few words make most of the texts, as in real life. The seed is fixed: you get the same files.
- **Schema**: [`bench/schema.graphql`](../bench/schema.graphql), the same file for both, with every index that it asks for.
- **Resources**: 2 CPUs and 4 GB for each database, one at a time. **Kumigraph runs in the container of PostgreSQL**, so that both share these limits. The load comes from another container.
- **Versions**: Dgraph v25.5.1 (`dgraph/standalone`, with a cache of 1 GB) and PostgreSQL 18 (`shared_buffers=1GB`, `effective_cache_size=3GB`, `random_page_cost=1.1`, `max_wal_size=4GB`).
- **Rounds**: 3, in turn. Each one starts from a fresh copy of the loaded database. For each case: every request once, 1 second of warm-up, 3 seconds of measure.
- **Machine**: a Mac laptop (Apple M3 Pro), Docker in a virtual machine with 4 CPUs and 12 GB. Other containers were present, and idle.

```bash
bench/run.sh 3 -warm 1s -measure 3s     # about 15 minutes, needs Docker, Go and Python 3
SIZE=0.1 bench/run.sh 1                 # smaller and faster; delete bench/data and the volumes kumi-bench-base-* when the size changes
```

## What these numbers do not say

- **Your queries are not these.** Collect yours with `record`, and compare on a copy of your data: see [MIGRATION.md](MIGRATION.md).
- **The data fits in memory.** A larger database depends on its disk.
- **One machine.** Dgraph can spread its data over several; Kumigraph cannot. Nor was a Dgraph cluster measured.
- **`dgraph/standalone` is not a production setup**, says its own documentation: Zero and Alpha share the container. Default options were used, except for the cache.
- **Durability differs, against Kumigraph.** PostgreSQL waits for the disk at each commit. Dgraph, by default, does not.
- **Written by the authors of Kumigraph.** The script is short: read it, change it, and tell us if something is unfair.

## Why it is fast

- A query is one SQL statement, so there is one round trip, and PostgreSQL plans the whole of it with the statistics of the data.
- For a filter with a sort and a page, PostgreSQL chooses, from these statistics, between walking an index in order until the page is full and sorting the matches.
- Fields of a node are in one row. Dgraph reads one key for each field of each node.
- A small mutation takes two exchanges with PostgreSQL: one that finds and locks the nodes, one that writes, reads the payload and commits.
- PostgreSQL builds arrays, and Go writes the names of the fields: less to build, less to send.
- Validated queries are cached by their text: use variables.

## Tuning

| You want | Try |
|---|---|
| Faster writes | `-indexes useful`, then batches of 100 objects in one mutation |
| Less waiting under load | A smaller `pool_max_conns` in the URL: fewer queries at once, each one faster |
| More simple queries | More replicas of Kumigraph: reading one node costs more in Go than in SQL |
| Faster reads on SSD, or when the data fits in memory | `random_page_cost=1.1` in PostgreSQL, or at the end of the URL: `&random_page_cost=1.1` |
| Many different queries | `&statement_cache_capacity=1024` in the URL: PostgreSQL plans each form of query once for each connection, which keeps the last 512 by default. Allow a few more MB for each connection |
| Faster searches | `X-Kumigraph-Explain: analyze` shows which index is used: see [OPERATIONS.md](OPERATIONS.md#diagnose) |
