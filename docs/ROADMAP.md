# Roadmap

Ideas, in the order in which they seem useful. All are options: behaving like Dgraph stays the default. Open an issue to say which one you need.

1. **Rename without losing data.** `@renamedFrom(name: "...")`, clearer than `@dgraph(pred: ...)`, and a dry run that shows what a new schema would rename, set aside or refuse.
2. **SQL in the schema, to read.** A query field backed by a statement or a function, checked by PostgreSQL when the schema loads, with bound parameters, in a read-only transaction. With `@auth`, an explicit rule would be required.
3. **Pages by cursor.** `after: "..."` next to `first`: a far page would cost as much as the first one, and writes would not shift the pages.
4. **Cascading deletes**, declared relation by relation, in one transaction, with a limit and a dry run.
5. **A `JSON` scalar.** Real objects in answers instead of escaped text, a path to read a part, a GIN index to search.
6. **`@default`**, which Dgraph has and Kumigraph refuses today.
7. **SQL functions as mutations**, once reading has proved itself.
8. **More in `@auth`**: rules on a field, a log of the writes, quotas.
9. **Lighter subscriptions**, if there is a demand. Today each replica asks its queries again every second when anything was written on the PostgreSQL server ([what it costs](OPERATIONS.md#subscriptions)). Asking only the ones whose types were written, or being woken up by PostgreSQL, would help with many different queries, many replicas, or a shared PostgreSQL.
10. **An import with bounded memory.** Today it holds all the values, about 1.3 times the size of the uncompressed RDF. Importing one type after the other, with what waits on disk, would let a small container load a large export, and a limit given by an option would be respected instead of the program being killed.

Not planned: DQL, `@custom`, `@lambda`, federation, vector search, sharding, another database than PostgreSQL. A good reason may change that.
