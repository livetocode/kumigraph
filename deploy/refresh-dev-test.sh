#!/bin/sh
# Tests refresh-dev.sh on real databases, in a container of PostgreSQL. Only kubectl is a false one, that keeps the secrets in files.
# usage: refresh-dev-test.sh [image]
set -eu
if [ "${1:-}" != inside ]; then
  cd "$(dirname "$0")/.."
  mkdir -p .bin/refresh
  CGO_ENABLED=0 GOOS=linux go build -o .bin/refresh/ ./cmd/kumigraph
  name=refresh-dev-test-$$
  trap 'docker rm -f -v $name >/dev/null' EXIT
  docker run -d --name $name --cpus=2 --memory=2g -e POSTGRES_HOST_AUTH_METHOD=trust "${1:-postgres:18-alpine}" -c fsync=off >/dev/null
  docker cp -q .bin/refresh/kumigraph $name:/usr/local/bin/kumigraph
  docker exec $name mkdir /test
  for f in deploy/refresh-dev.sh deploy/refresh-dev-test.sh examples/bookshop.graphql; do docker cp -q $f $name:/test/; done
  until docker exec $name pg_isready -q -h 127.0.0.1; do sleep 0.3; done
  docker exec $name /test/refresh-dev-test.sh inside
  exit
fi

cd /test
export K=/test/k8s
mkdir -p $K exports bin
cat >bin/kubectl <<'FAKE'
#!/bin/sh
set -eu
case "$1 $2" in
"get secret") cat "$K/$3" ;;
"patch secret") sed -n 's/^{"data":{"uri":"\(.*\)"}}$/\1/p' "$5" >"$K/$3.next"; [ -s "$K/$3.next" ]; mv "$K/$3.next" "$K/$3" ;;
"rollout restart") echo "$3" >>"$K/restarts" ;;
"rollout status") [ ! -f "$K/broken" ] || ! cmp -s "$K/broken" "$K/kumigraph-active" ;;
*) echo "kubectl $*" >&2; exit 2 ;;
esac
FAKE
chmod +x bin/kubectl
export PATH=/test/bin:$PATH

url() { echo "postgres://$1@127.0.0.1/$2"; }
psql -X -q -v ON_ERROR_STOP=1 -U postgres <<'SQL'
CREATE ROLE app LOGIN; CREATE ROLE guest LOGIN;
CREATE DATABASE prod;
CREATE DATABASE a OWNER app;
CREATE DATABASE b; GRANT CREATE ON DATABASE b TO guest;
\c b
GRANT CREATE, USAGE ON SCHEMA public TO guest;
SQL
A=$(url app a) B=$(url guest b) # a role that owns its database, and one that may only create in it
put() { printf %s "$2" | base64 | tr -d '\n' >$K/"$1"; }
put kumigraph-dev-a "$A"; put kumigraph-dev-b "$B"; put kumigraph-active "$A"

# ask <url> <query>: a server on this database answers
ask() {
  kumigraph -db "$1" -schema bookshop.graphql -addr 127.0.0.1:8080 2>server.log & server=$!
  answer=
  for _ in $(seq 50); do
    if answer=$(wget -qO- --header 'Content-Type: application/graphql' --post-data "$2" http://127.0.0.1:8080/graphql 2>/dev/null); then break; fi
    sleep 0.2
  done
  kill $server; wait $server || true
  echo "$answer"
}
wrong() { echo "FAIL: $*"; exit 1; }
books() { # books <url> <isbn...>: the database has these ones
  db=$1; shift
  got=$(psql -X -At "$db" -c 'SELECT isbn FROM "Book" ORDER BY isbn' | xargs)
  [ "$got" = "$*" ] || wrong "$db has the books $got, and not $*"
}
active() { cmp -s $K/kumigraph-active $K/kumigraph-dev-"$1" || wrong "the active database is not $1"; }
refuses() { # refuses <text of the error> <arguments...>
  text=$1; shift
  if ./refresh-dev.sh "$@" >out 2>&1; then cat out; wrong "it accepts: $text"; fi
  grep -q "$text" out || { cat out; wrong "no error with: $text"; }
}
passes() { ./refresh-dev.sh "$@" >out 2>&1 || { cat out; wrong "$*"; }; }
exported() { # a new export of prod
  kumigraph -db "$(url postgres prod)" -export exports -anonymize rules.yaml 2>/dev/null
  sleep 1 # the name has the time in seconds
}
book() { echo "mutation { addBook(input: [{ isbn: \"$1\", title: \"T\", authors: [{ handle: \"$2\", name: \"N\" }] }]) { numUids } }"; }

cat >rules.yaml <<'YAML'
keep: {Book: [isbn, title], Author: [handle]}
replace: {"*": [name]}
drop: {Review: ["*"]}
YAML
ask "$(url postgres prod)" "$(book p1 ann)" >/dev/null
ask "$A" "$(book old bob)" >/dev/null # a development database from before all this
exported

echo "- what is not clear changes nothing"
refuses 'no anonymized export' /test/bin
refuses 'not complete: there is nothing to go back to' --back
refuses 'was not made by an import' exports
KEEP=maybe refuses 'KEEP is yes or no' exports
put kumigraph-active "$(url app c)"; refuses 'nothing says which database' exports; put kumigraph-active "$A"
put kumigraph-dev-b "$A?application_name=x"; refuses 'are the same database' exports; put kumigraph-dev-b "$B"
active a; books "$A" old; [ ! -f $K/restarts ] || wrong "a restart"

echo "- the first time"
KEEP=no passes exports
active b; books "$B" p1; books "$A" old

echo "- the next ones keep the new nodes, in both directions"
ask "$B" "$(book d1 ann)" >/dev/null
ask "$(url postgres prod)" "$(book p2 ann)" >/dev/null
exported
passes exports
active a; books "$A" d1 p1 p2; books "$B" d1 p1
passes exports
active b; books "$B" d1 p1 p2

echo "- a failure leaves the server alone"
restarts=$(wc -l <$K/restarts)
last=$(ls -d exports/anonymized.* | tail -1)
mkdir exports/anonymized.r9999999999.u0
head -c 100 "$last/g01.rdf.gz" >exports/anonymized.r9999999999.u0/g01.rdf.gz
refuses 'is not complete' exports
books "$A" d1 p1 p2 # not even emptied
echo '<0x1> <dgraph.type> "Bo' | gzip >exports/anonymized.r9999999999.u0/g01.rdf.gz
refuses 'cannot read' exports
refuses 'nothing to go back to' --back # to a half
rm -r exports/anonymized.r9999999999.u0
MIN_PERCENT=101 refuses 'less than 101 %' exports
CHECK='test "$(psql -At "$DATABASE_URL" -c "SELECT count(*) FROM \"Book\"")" = 4' refuses 'the check failed' exports
psql -X -q "$A" -c 'SELECT pg_sleep(60)' >/dev/null 2>&1 & busy=$!
sleep 1; refuses 'somebody uses' exports; kill $busy; wait $busy 2>/dev/null || true
psql -X -q -U postgres -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = 'a'" >/dev/null
active b; books "$B" d1 p1 p2
[ "$(wc -l <$K/restarts)" = "$restarts" ] || wrong "a restart"

echo "- a server that does not start gets its database again"
cp $K/kumigraph-dev-a $K/broken
refuses 'gets kumigraph-dev-b again' exports
rm $K/broken
active b

echo "- a good check, and back"
CHECK='test "$(psql -At "$DATABASE_URL" -c "SELECT count(*) FROM \"Book\"")" = 3' passes exports
active a
passes --back
active b; books "$B" d1 p1 p2
ask "$B" '{ getBook(isbn: "d1") { authors { handle books(order: {asc: isbn}) { isbn } } } }' >out
grep -q '"handle":"ann","books":\[{"isbn":"d1"},{"isbn":"p1"},{"isbn":"p2"}\]' out || { cat out; wrong "the links"; }
echo "refresh-dev: all is well on $(psql -At -U postgres -c 'SHOW server_version')"
