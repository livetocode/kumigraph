#!/bin/sh
# Fills a development database again from an anonymized export of production, and keeps the nodes that were made there.
# There are two databases, and the server uses one of them: the other one is emptied, filled and checked, and only then
# does the server change. When something fails before that, development goes on as it was.
#
# usage: refresh-dev.sh <directory>    the newest anonymized.r*/g01.rdf.gz in it
#        refresh-dev.sh --back         gives the server the other database again, until the next refresh
#
# It needs kumigraph, psql and kubectl, and the right to read the three secrets, to patch the active one, and to restart the
# server. The role of the databases needs no right to create or drop a database.
set -eu

ACTIVE=${ACTIVE:-kumigraph-active}         # the secret that the server reads: a copy of one of the two others
SECRET_A=${SECRET_A:-kumigraph-dev-a}      # the secrets of the two databases, that never change
SECRET_B=${SECRET_B:-kumigraph-dev-b}
KEY=${KEY:-uri}                            # the key of the URL in the three secrets
DEPLOYMENT=${DEPLOYMENT:-kumigraph}
KEEP=${KEEP:-yes}                          # no: do not keep the nodes that were made in development, as the first time
MIN_PERCENT=${MIN_PERCENT:-80}             # refuse a database that has fewer nodes than this share of the active one
CHECK=${CHECK:-}                           # a command of yours that fails when the new database, $DATABASE_URL, is not right

say() { echo "refresh-dev: $*" >&2; }
fail() { say "$*"; exit 1; }

secret() {
  value=$(kubectl get secret "$1" -o "jsonpath={.data.$KEY}")
  [ -n "$value" ] || fail "the secret $1 has no key $KEY"
  echo "$value"
}

# sql <url>: runs the input. The URL is an argument, that the other processes of the machine can see: run this in a pod.
sql() { psql -X -q -At -v ON_ERROR_STOP=1 "$1"; }

# which database it really is: two URLs may be the same one
identity() { echo "SELECT oid, pg_postmaster_start_time() FROM pg_database WHERE datname = current_database()" | sql "$1"; }

imported() { # the schema is the last thing that an import writes
  [ "$(echo "SELECT to_regclass('kumigraph.schema') IS NOT NULL" | sql "$1")" = t ]
}

nodes() {
  counts=$(sql "$1" <<'SQL'
SELECT format('SELECT count(*) FROM %I.%I', n.nspname, c.relname) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'public' AND c.relkind = 'r' AND EXISTS (SELECT FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'uid') \gexec
SQL
  )
  echo "$counts" | awk '{ n += $1 } END { printf "%d\n", n }'
}

unused() { # a connection that just ended may still show for a moment
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    others=$(echo "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND pid <> pg_backend_pid() AND usesysid IS NOT NULL" | sql "$1")
    [ "$others" != 0 ] || return 0
    sleep 1
  done
  return 1
}

empty() { # the tables one by one, and not the schema public: its owner may be somebody else. The first thing to go is what says that it is complete.
  sql "$1" <<'SQL'
SET client_min_messages = warning;
DROP SCHEMA IF EXISTS kumigraph CASCADE;
SELECT format('DROP TABLE %I.%I CASCADE', schemaname, tablename) FROM pg_tables WHERE schemaname = 'public' \gexec
DROP SEQUENCE IF EXISTS public.uid_seq;
SQL
}

give() { # give <secret in base64>: the server uses this database
  printf '{"data":{"%s":"%s"}}' "$KEY" "$1" | kubectl patch secret "$ACTIVE" --patch-file /dev/stdin >/dev/null || return 1
  kubectl rollout restart "deployment/$DEPLOYMENT" >/dev/null && kubectl rollout status "deployment/$DEPLOYMENT" --timeout=5m >/dev/null
}

switch() {
  if ! give "$other"; then
    say "the server does not start with $name: it gets $was again"
    give "$active" || fail "and it does not start with $was either: look at the deployment $DEPLOYMENT and at the secret $ACTIVE"
    exit 1
  fi
  say "the server uses $name"
}

[ $# = 1 ] || fail "usage: $0 <directory of the exports> | --back"
case $KEEP in yes | no) ;; *) fail "KEEP is yes or no, not $KEEP" ;; esac

# one by one: sh only sees the failure of the last one of a line
active=$(secret "$ACTIVE")
a=$(secret "$SECRET_A")
b=$(secret "$SECRET_B")
case $active in
"$a") was=$SECRET_A name=$SECRET_B other=$b ;;
"$b") was=$SECRET_B name=$SECRET_A other=$a ;;
*) fail "the secret $ACTIVE is neither $SECRET_A nor $SECRET_B: nothing says which database may be emptied" ;;
esac
old=$(echo "$active" | base64 -d)
new=$(echo "$other" | base64 -d)
used=$(identity "$old")
free=$(identity "$new")
[ -n "$used" ] && [ -n "$free" ] || fail "cannot tell the two databases apart"
[ "$used" != "$free" ] || fail "$SECRET_A and $SECRET_B are the same database"

if [ "$1" = --back ]; then
  imported "$new" || fail "$name is not complete: there is nothing to go back to"
  switch
  exit
fi

newest=
for f in "$1"/anonymized.r*/g01.rdf.gz; do # in the order of their dates
  [ ! -f "$f" ] || newest=$f
done
[ -n "$newest" ] || fail "there is no anonymized export in $1"
gzip -t "$newest" || fail "$newest is not complete"

unused "$new" || fail "somebody uses $name, that should be free: it is not emptied"
say "$newest goes to $name, and the server goes on with $was"
empty "$new"
if [ "$KEEP" = yes ]; then
  DATABASE_URL=$new KUMIGRAPH_KEEP_NEW_FROM=$old kumigraph -import "$newest"
else
  schema=$(mktemp)
  trap 'rm -f "$schema"' EXIT
  echo "SELECT input FROM kumigraph.schema ORDER BY version DESC LIMIT 1" | sql "$old" >"$schema"
  DATABASE_URL=$new KUMIGRAPH_KEEP_NEW_FROM='' kumigraph -schema "$schema" -import "$newest"
fi

before=$(nodes "$old")
after=$(nodes "$new")
say "$before nodes before, $after after"
if [ "$after" = 0 ] || [ $((after * 100)) -lt $((before * MIN_PERCENT)) ]; then
  empty "$new"
  fail "that is less than $MIN_PERCENT %: the server stays with $was"
fi
if [ -n "$CHECK" ] && ! DATABASE_URL=$new sh -c "$CHECK"; then
  empty "$new"
  fail "the check failed: the server stays with $was"
fi
switch
