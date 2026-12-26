#!/bin/sh
# Measures Dgraph, then Kumigraph with PostgreSQL, on the same data and the same requests.
# usage: bench/run.sh [rounds] [options of bench/main.go]        needs Docker, Go and Python 3
#
# Each database is alone, with 2 CPUs and 4 GB. Kumigraph runs in the container of PostgreSQL, so that both share these
# limits. The load comes from another container, with 2 other CPUs. Each round starts from a fresh copy of the same data.
# Everything it makes in Docker is called kumi-bench-*. CLEAN=1 removes it at the end; without it, the next run is faster.
set -e
cd "$(dirname "$0")/.."
ROUNDS=${1:-3}; [ $# -gt 0 ] && shift
DATA=bench/data; OUT=bench/results; NET=kumi-bench
DGRAPH=${DGRAPH_IMAGE:-dgraph/standalone:v25.5.1}; POSTGRES=${POSTGRES_IMAGE:-postgres:18-alpine}
mkdir -p "$OUT"
[ -f "$DATA/data.rdf.gz" ] || python3 bench/generate.py "$DATA" "${SIZE:-1}"
docker network inspect $NET >/dev/null 2>&1 || docker network create $NET >/dev/null
arch=$(docker version --format '{{.Server.Arch}}')
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o $DATA/bench.linux ./bench
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o $DATA/kumigraph.linux ./cmd/kumigraph

dgraph() { # volume
  docker rm -f kumi-bench-dgraph >/dev/null 2>&1 || true
  docker run -d --name kumi-bench-dgraph --network $NET --cpus=2 --memory=4g -e DGRAPH_ALPHA_CACHE="size-mb=1024" \
    -e DGRAPH_ALPHA_SECURITY="whitelist=0.0.0.0/0" -v "$1":/dgraph "$DGRAPH" >/dev/null
}
postgres() { # volume
  docker rm -f kumi-bench-pg >/dev/null 2>&1 || true
  docker create --name kumi-bench-pg --network $NET --cpus=2 --memory=4g --shm-size=1g -e POSTGRES_HOST_AUTH_METHOD=trust -v "$1":/var/lib/postgresql \
    "$POSTGRES" -c shared_buffers=1GB -c effective_cache_size=3GB -c random_page_cost=1.1 -c max_wal_size=4GB >/dev/null
  docker cp -q $DATA/kumigraph.linux kumi-bench-pg:/kumigraph
  docker cp -q bench/schema.graphql kumi-bench-pg:/schema.graphql
  docker start kumi-bench-pg >/dev/null
  until docker exec kumi-bench-pg pg_isready -q -h 127.0.0.1 -U postgres; do sleep 1; done
}
URL='postgres://postgres@/postgres?host=/var/run/postgresql'
serve() { docker exec -d kumi-bench-pg sh -c "/kumigraph -db '$URL' -addr 0.0.0.0:8080 >/kumigraph.log 2>&1"; }
ask() { docker run --rm --network $NET --entrypoint wget "$POSTGRES" -qO- "$@" 2>/dev/null; }
ready() { # container
  i=0
  until ask --header 'Content-Type: application/json' --post-data '{"query":"{aggregateBook{count}}"}' "http://$1:8080/graphql" | grep -q '"count": *[1-9]'; do
    i=$((i + 1)); [ $i -lt 90 ] || { echo "$1 does not answer"; docker logs --tail 20 "$1"; exit 1; }; sleep 1
  done
}
halt() { # the image of Dgraph does not pass the signal of docker stop on
  docker exec kumi-bench-dgraph pkill -TERM dgraph || true
  docker wait kumi-bench-dgraph >/dev/null; docker rm kumi-bench-dgraph >/dev/null
}
size() { docker run --rm --network none -v "$1":/v:ro --entrypoint du "$POSTGRES" -sm /v | cut -f1; }

if ! docker volume inspect kumi-bench-base-dgraph >/dev/null 2>&1; then
  echo "== loading Dgraph"
  docker rm -f kumi-bench-dgraph >/dev/null 2>&1 || true; docker volume rm kumi-bench-new-dgraph >/dev/null 2>&1 || true
  docker volume create kumi-bench-new-dgraph >/dev/null; dgraph kumi-bench-new-dgraph
  docker cp -q bench/schema.graphql kumi-bench-dgraph:/tmp/schema.graphql
  until docker exec kumi-bench-dgraph curl -s --data-binary @/tmp/schema.graphql localhost:8080/admin/schema | grep -q Success; do sleep 2; done
  start=$(date +%s)
  # few requests at once: with the default, Dgraph runs out of its 4 GB
  docker rm -f kumi-bench-live >/dev/null 2>&1 || true
  docker create --name kumi-bench-live --network $NET --cpus=2 --memory=2g --entrypoint dgraph "$DGRAPH" live --new_uids -c 2 \
    -f /tmp/data.rdf.gz --alpha kumi-bench-dgraph:9080 --zero kumi-bench-dgraph:5080 >/dev/null
  docker cp -q $DATA/data.rdf.gz kumi-bench-live:/tmp/data.rdf.gz
  docker start -a kumi-bench-live >"$OUT/load-dgraph.txt" 2>&1 || { tail -5 "$OUT/load-dgraph.txt"; exit 1; }
  docker rm kumi-bench-live >/dev/null
  echo "loaded in $(($(date +%s) - start)) s"; ready kumi-bench-dgraph
  halt
  docker volume create kumi-bench-base-dgraph >/dev/null
  docker run --rm --network none -v kumi-bench-new-dgraph:/from:ro -v kumi-bench-base-dgraph:/to --entrypoint sh "$POSTGRES" -c 'cp -a /from/. /to/ && sync'
  docker volume rm kumi-bench-new-dgraph >/dev/null
fi
if ! docker volume inspect kumi-bench-base-pg >/dev/null 2>&1; then
  echo "== loading Kumigraph"
  docker rm -f kumi-bench-pg >/dev/null 2>&1 || true; docker volume rm kumi-bench-new-pg >/dev/null 2>&1 || true
  docker volume create kumi-bench-new-pg >/dev/null; postgres kumi-bench-new-pg
  docker cp -q $DATA/data.rdf.gz kumi-bench-pg:/tmp/data.rdf.gz
  start=$(date +%s)
  docker exec kumi-bench-pg /kumigraph -db "$URL" -schema /schema.graphql -import /tmp/data.rdf.gz >"$OUT/load-pg.txt" 2>&1
  echo "loaded in $(($(date +%s) - start)) s"
  docker stop -t 90 kumi-bench-pg >/dev/null
  docker volume create kumi-bench-base-pg >/dev/null
  docker run --rm --network none -v kumi-bench-new-pg:/from:ro -v kumi-bench-base-pg:/to --entrypoint sh "$POSTGRES" -c 'cp -a /from/. /to/ && sync'
  docker rm kumi-bench-pg >/dev/null; docker volume rm kumi-bench-new-pg >/dev/null
fi
echo "on disk, in MB: Dgraph $(size kumi-bench-base-dgraph), PostgreSQL $(size kumi-bench-base-pg)" | tee "$OUT/size.txt"

fresh() { # base: a copy of its volume
  docker volume rm "kumi-bench-run-$1" >/dev/null 2>&1 || true
  docker volume create "kumi-bench-run-$1" >/dev/null
  docker run --rm --network none -v "kumi-bench-base-$1":/from:ro -v "kumi-bench-run-$1":/to --entrypoint sh "$POSTGRES" -c 'cp -a /from/. /to/ && sync'
}
load() { # base round options...
  base=$1; round=$2; shift 2
  docker rm -f kumi-bench-load >/dev/null 2>&1 || true
  docker create --name kumi-bench-load --network $NET --cpus=2 --memory=2g --entrypoint /bench "$POSTGRES" \
    -url "http://kumi-bench-$base:8080/graphql" -cases /cases.json -out /out.json -run "$round" "$@" >/dev/null
  docker cp -q $DATA/bench.linux kumi-bench-load:/bench; docker cp -q $DATA/cases.json kumi-bench-load:/cases.json
  docker start -a kumi-bench-load | tee "$OUT/$base-$round.txt"
  docker cp -q kumi-bench-load:/out.json "$OUT/$base-$round.json"; docker rm kumi-bench-load >/dev/null
  docker exec "kumi-bench-$base" cat /sys/fs/cgroup/memory.stat | awk '/^(anon|shmem) /{n += $2} END {printf "memory, without the cache of the files: %d MB\n", n/1048576}' | tee -a "$OUT/$base-$round.txt"
}
for round in $(seq 1 "$ROUNDS"); do
  echo "== Dgraph, round $round"
  fresh dgraph; dgraph kumi-bench-run-dgraph; ready kumi-bench-dgraph; load dgraph "$round" "$@"
  halt
  echo "== Kumigraph, round $round"
  fresh pg; postgres kumi-bench-run-pg; serve; ready kumi-bench-pg; load pg "$round" "$@"
  docker stop -t 90 kumi-bench-pg >/dev/null; docker rm kumi-bench-pg >/dev/null
done
docker volume rm kumi-bench-run-dgraph kumi-bench-run-pg >/dev/null
if [ -n "$CLEAN" ]; then docker volume rm kumi-bench-base-dgraph kumi-bench-base-pg >/dev/null; docker network rm $NET >/dev/null; fi
python3 bench/summary.py $DATA/cases.json "$OUT"
