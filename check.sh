#!/bin/sh
# Checks the quality of the code: format, linter, tests with the race detector on a real PostgreSQL, and coverage.
# usage: ./check.sh [full]    full also looks for known vulnerabilities in the dependencies (needs the network)
# TEST_DATABASE_URL names a PostgreSQL server where databases can be created; without it, a container is started.
set -e
cd "$(dirname "$0")"
export GOMAXPROCS="${GOMAXPROCS:-4}"
bin=.bin
[ -x $bin/golangci-lint ] && [ $bin/golangci-lint -nt tools/go.mod ] || (cd tools && go build -o ../$bin/ tool)
# on the side of the tests, that start meanwhile
{ $bin/golangci-lint run ./... && $bin/golangci-lint fmt --diff ./... && go mod tidy -diff; } >$bin/lint.log 2>&1 &
lint=$!

if [ -z "$TEST_DATABASE_URL" ]; then
  if ! docker start kumigraph-test >/dev/null 2>&1; then
    docker run -d --name kumigraph-test --cpus=2 --memory=2g --shm-size=1g --tmpfs /var/lib/postgresql \
      -e POSTGRES_HOST_AUTH_METHOD=trust -p 127.0.0.1:5547:5432 postgres:18-alpine -c fsync=off >/dev/null
  fi
  trap 'docker stop -t 2 kumigraph-test >/dev/null' EXIT
  until docker exec kumigraph-test pg_isready -q -h 127.0.0.1; do sleep 0.3; done
  TEST_DATABASE_URL=postgres://postgres@127.0.0.1:5547/postgres
fi
export TEST_DATABASE_URL CI=1

profile=$bin/cover.out
packages=$(go list ./...)
covered=$(echo "$packages" | grep -vE '/(compat|compat/auth|compat/rdf|compat/subscription|testdb|testoidc|bench)$' | paste -sd, -)
tests=0
# shellcheck disable=SC2086 # a list
go test -race -count=1 -p 2 -timeout 5m -coverpkg="$covered" -coverprofile="$profile" $packages || tests=$?
wait $lint || tests=$?
cat $bin/lint.log
[ $tests = 0 ] || exit $tests

# The least coverage of each package, in %. It only goes up.
awk '
  FNR == NR { least[$1] = $2; next }
  /^mode/ { next }
  { split($1, at, ":"); name = at[1]; sub(/\/[^\/]*$/, "", name); sub(/^github.com\/livetocode\/kumigraph\//, "", name)
    size[$1] = $2; pkg[$1] = name; if ($3 > 0) hit[$1] = 1 }
  END {
    for (b in size) { all[pkg[b]] += size[b]; if (b in hit) done[pkg[b]] += size[b] }
    for (p in all) {
      got = 100 * done[p] / all[p]; ok = got >= least[p]
      printf "%-18s %5.1f %%  (at least %d)%s\n", p, got, least[p], ok ? "" : "  TOO LOW"
      if (!ok) bad = 1
    }
    exit bad
  }' coverage.txt "$profile"

if [ "$1" = full ]; then
  # the programs, and not their sources: govulncheck cannot read the ones of this version of Go
  mkdir -p $bin/scan && go build -o $bin/scan/ ./cmd/...
  for program in $bin/scan/*; do $bin/govulncheck -mode=binary "$program"; done
fi
