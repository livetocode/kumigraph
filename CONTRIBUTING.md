# Contributing

Bug reports are the most useful contribution, above all this kind: *this query does not give the same answer in Dgraph*. Send the smallest schema, data and query that show it.

## Set up

You need Go 1.27, Docker, and Python 3 for the benchmark and the failure tests.

```bash
git config core.hooksPath .githooks   # format and linter before each commit
./check.sh                            # format, vet, linter, tests with the race detector, coverage
./check.sh full                       # and the known vulnerabilities of the dependencies
```

`check.sh` starts a PostgreSQL in a container called `kumigraph-test`, on the port 5547. `TEST_DATABASE_URL` replaces it. Before a commit, it must pass. `deploy/refresh-dev-test.sh` tests the script that refreshes a development database.

## Rules

- **Compatible first.** By default, the same schema gives the same API and the same answers as Dgraph. Something better but different is an option.
- **Refuse rather than ignore.** What is not supported gives a clear error, when the schema loads if possible.
- **An error is never dropped** without a written reason. Each write has a test that reads the database again.
- **A test checks something that could break.** Not coverage for itself; `coverage.txt` only goes up.
- **Small.** A dependency, an option or an abstraction needs a real use.
- **Stay close to Dgraph in `schema/`**, so that the files can be compared with a later version. Keep the copyright notices, and say in the header what you changed.
- Documentation changes with the code. The examples of `docs/GRAPHQL.md` marked `run` are executed by the tests.

[ARCHITECTURE.md](docs/ARCHITECTURE.md) explains how it is made, and [AGENTS.md](AGENTS.md) is the short version for coding agents.

## Continuous integration and releases

GitHub Actions runs `./check.sh full`, builds the image, tries the quick start and renders the chart, on each pull request and each push to `main` (`.github/workflows/ci.yml`).

A release is a tag. `release.yml` runs the same checks, then publishes the image on Docker Hub, for amd64 and arm64.

1. Once: in *Settings → Secrets and variables → Actions*, add the variable `DOCKERHUB_USERNAME` and the secret `DOCKERHUB_TOKEN`, an access token of Docker Hub that can read and write.
2. Put the version in `version` and `appVersion` of `deploy/helm/kumigraph/Chart.yaml`, and in the examples of `docs/OPERATIONS.md`, and commit.
3. `git tag v0.2.0 && git push origin v0.2.0`.

The site is `docs/`: in *Settings → Pages*, choose *Deploy from a branch*, `main`, `/docs`.

## License

Contributions are under the Apache License 2.0, like the project.
