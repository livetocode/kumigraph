#!/usr/bin/env python3
"""Writes the Grafana dashboards: kumigraph.json, and relay.json for the relay. Usage: python3 build.py"""
import json, pathlib

DS = {"type": "prometheus", "uid": "${datasource}"}
SEL = 'instance=~"$instance"'
panels, y, ids = [], 0, iter(range(1, 1000))


def row(title):
    global y
    panels.append({"id": next(ids), "type": "row", "title": title, "collapsed": False, "gridPos": {"h": 1, "w": 24, "x": 0, "y": y}, "panels": []})
    y += 1


def line(height, *cells):
    global y
    x = 0
    for width, panel in cells:
        panel.update(id=next(ids), datasource=DS, gridPos={"h": height, "w": width, "x": x, "y": y})
        panels.append(panel)
        x += width
    y += height


def targets(queries, instant=False):
    return [{"refId": chr(65 + i), "datasource": DS, "expr": q, "legendFormat": name, **({"instant": True, "range": False} if instant else {})}
            for i, (name, q) in enumerate(queries)]


def stat(title, query, unit="short", steps=None, help="", decimals=None, mappings=None):
    steps = steps or [(None, "text")]
    defaults = {"unit": unit, "color": {"mode": "thresholds"}, "noValue": "0", "mappings": mappings or [],
                "thresholds": {"mode": "absolute", "steps": [{"value": v, "color": c} for v, c in steps]}}
    if decimals is not None:
        defaults["decimals"] = decimals
    return {"type": "stat", "title": title, "description": help, "targets": targets([("", query)]), "fieldConfig": {"defaults": defaults, "overrides": []},
            "options": {"colorMode": "value", "graphMode": "area", "reduceOptions": {"calcs": ["lastNotNull"]}}}


def active():
    """The name of the active database, now: over the period there may be both."""
    p = stat("Active", f"kumigraph_relay_active{{{SEL}}} == 1", help="The database that answers the application")
    p["targets"] = [{**one, "instant": True, "range": False} for one in targets([("{{database}}", f"kumigraph_relay_active{{{SEL}}} == 1")])]
    p["options"].update(textMode="name", graphMode="none")
    return p


def series(title, queries, unit="short", help="", stack=False, table=True, colors=None):
    custom = {"lineWidth": 2, "fillOpacity": 25 if stack else 5, "showPoints": "never", "stacking": {"mode": "normal" if stack else "none"}}
    overrides = [{"matcher": {"id": "byName", "options": n}, "properties": [{"id": "color", "value": {"mode": "fixed", "fixedColor": c}}]}
                 for n, c in (colors or {}).items()]
    legend = {"displayMode": "table" if table else "list", "placement": "right" if table else "bottom", "calcs": ["mean", "max"] if table else [],
              "sortBy": "Mean", "sortDesc": True}
    return {"type": "timeseries", "title": title, "description": help, "targets": targets(queries),
            "fieldConfig": {"defaults": {"unit": unit, "min": 0, "custom": custom}, "overrides": overrides},
            "options": {"legend": legend, "tooltip": {"mode": "multi", "sort": "desc"}}}


def bars(title, query, legend, unit="short", help=""):
    return {"type": "bargauge", "title": title, "description": help, "targets": targets([(legend, query)], instant=True),
            "fieldConfig": {"defaults": {"unit": unit, "min": 0, "color": {"mode": "fixed", "fixedColor": "blue"}}, "overrides": []},
            "options": {"orientation": "horizontal", "displayMode": "basic", "showUnfilled": False, "reduceOptions": {"calcs": ["lastNotNull"]}}}


def rate(metric, labels="", by=""):
    inside = ",".join(filter(None, [SEL, labels]))
    return f"sum{f' by ({by})' if by else ''} (rate(kumigraph_{metric}{{{inside}}}[$__rate_interval]))"


def quantile(q, labels=""):
    return f"histogram_quantile({q}, {rate('request_duration_seconds_bucket', labels, 'le')})"


UP = [{"type": "value", "options": {"0": {"text": "DOWN"}, "1": {"text": "UP"}}}]
row("Overview")
line(4,
     (3, stat("PostgreSQL", f"min(kumigraph_postgres_up{{{SEL}}})", steps=[(None, "red"), (1, "green")], mappings=UP)),
     (4, stat("Requests/s", rate("requests_total"), "reqps", decimals=1)),
     (3, stat("Errors", f"{rate('requests_total', 'result=\"error\"')} / {rate('requests_total')}", "percentunit",
              [(None, "green"), (.01, "orange"), (.05, "red")], decimals=1)),
     (4, stat("Queries, p95", quantile(.95, 'kind="query"'), "s", [(None, "green"), (.25, "orange"), (1, "red")])),
     (4, stat("Mutations, p95", quantile(.95, 'kind="mutation"'), "s", [(None, "green"), (.5, "orange"), (2, "red")])),
     (3, stat("Nodes", f"sum(max by (type) (kumigraph_nodes{{{SEL}}}))", help="Estimated by PostgreSQL")),
     (3, stat("Database", f"max(kumigraph_database_bytes{{{SEL}}})", "bytes")))
row("Requests")
line(8,
     (12, series("Requests per second", [("{{kind}} {{result}}", rate("requests_total", by="kind, result"))], "reqps", stack=True)),
     (12, series("Time to answer", [("median", quantile(.5)), ("95 %", quantile(.95)), ("99 %", quantile(.99))], "s",
                 colors={"median": "green", "95 %": "orange", "99 %": "red"})))
line(8,
     (8, series("Requests in progress", [("{{instance}}", f"kumigraph_requests_in_flight{{{SEL}}}")], table=False)),
     (8, series("Slow requests per minute", [("slow", f"60 * {rate('slow_requests_total')}")], help="They are in the log of the server, with their SQL", table=False)),
     (8, series("Size of the answers", [("bytes", rate("response_bytes_total"))], "Bps", table=False)))
row("Queries and mutations of the API")
line(10,
     (12, bars("The ones that take the most time in all", f"topk(12, sum by (operation) (increase(kumigraph_operation_seconds_total{{{SEL}}}[$__range])))", "{{operation}}", "s",
               "Total time over the period: the first ones are the ones to improve")),
     (12, bars("The slowest on average", f"topk(12, sum by (operation) (increase(kumigraph_operation_seconds_total{{{SEL}}}[$__range])) / "
               f"(sum by (operation) (increase(kumigraph_operations_total{{{SEL}}}[$__range])) > 0))", "{{operation}}", "s")))
line(8,
     (12, series("The most frequent, per second", [("{{operation}}", f"topk(8, {rate('operations_total', by='operation')})")], "ops")),
     (12, series("With errors, per minute", [("{{operation}}", f"topk(8, 60 * {rate('operations_total', 'result=\"error\"', 'operation')} > 0)")])))
row("Subscriptions")
line(8,
     (8, series("Open subscriptions", [("{{instance}}", f"kumigraph_subscriptions{{{SEL}}}")], stack=True, table=False)),
     (8, series("Queries behind them", [("different queries", f"sum(kumigraph_subscription_queries{{{SEL}}})"), ("asked per second", rate("requests_total", 'kind="subscription"'))],
                help="Each server asks its different queries again at each -poll-interval (1 s by default), but only if something was written in PostgreSQL. "
                     "Far below the different queries: little is written. Close to them: something is always written",
                table=False, colors={"different queries": "gray", "asked per second": "blue"})),
     (8, series("Time to ask one", [("median", quantile(.5, 'kind="subscription"')), ("95 %", quantile(.95, 'kind="subscription"'))], "s",
                table=False, colors={"median": "green", "95 %": "orange"})))
row("PostgreSQL")
line(8,
     (8, series("Connections", [("used", f"sum(kumigraph_pool_connections{{{SEL},state=\"used\"}})"), ("idle", f"sum(kumigraph_pool_connections{{{SEL},state=\"idle\"}})"),
                                ("max", f"sum(kumigraph_pool_connections{{{SEL},state=\"max\"}})")], table=False, colors={"max": "red"})),
     (8, series("Requests waiting", [("for PostgreSQL", rate("sql_seconds_total")), ("for a connection", rate("pool_wait_seconds_total"))],
                help="Seconds of waiting per second, that is the average number of requests that wait", table=False)),
     (8, series("Transactions run again, per minute", [("{{reason}}", f"60 * {rate('retries_total', by='reason')}")],
                help="Two writes of the same nodes at once, or a lost connection. The client does not see it", table=False)))
row("Contents")
line(10,
     (12, bars("The largest types", f"topk(15, max by (type) (kumigraph_nodes{{{SEL}}}))", "{{type}}", help="Number of nodes, estimated by PostgreSQL")),
     (12, series("What grows the most", [("{{type}}", f"topk(8, max by (type) (delta(kumigraph_nodes{{{SEL}}}[$__range])) > 0)")], help="New nodes over the period")))
line(8,
     (12, series("Size of the database", [("size", f"max(kumigraph_database_bytes{{{SEL}}})")], "bytes", table=False)),
     (6, series("Version of the schema", [("{{instance}}", f"kumigraph_schema_version{{{SEL}}}")], help="All the servers must have the same", table=False)),
     (6, series("Indexes to make", [("{{instance}}", f"kumigraph_indexes_to_build{{{SEL}}}")], help="After a change of schema", table=False)))
row("Program")
line(7,
     (8, series("CPU", [("{{instance}}", f"rate(process_cpu_seconds_total{{{SEL},job=~\"$job\"}}[$__rate_interval])")], help="Cores", table=False)),
     (8, series("Memory", [("{{instance}}", f"process_resident_memory_bytes{{{SEL},job=~\"$job\"}}")], "bytes", table=False)),
     (8, series("Goroutines", [("{{instance}}", f"go_goroutines{{{SEL},job=~\"$job\"}}")], table=False)))


def variable(name, label, query):
    return {"name": name, "label": label, "type": "query", "datasource": DS, "query": {"query": query, "refId": name}, "definition": query,
            "refresh": 2, "includeAll": True, "multi": True, "allValue": ".*", "current": {"text": "All", "value": "$__all"}}


def write(uid, title, metric):
    dashboard = {"uid": uid, "title": title, "tags": ["kumigraph"], "schemaVersion": 39, "editable": True, "refresh": "30s",
                 "time": {"from": "now-1h", "to": "now"}, "graphTooltip": 1, "panels": panels,
                 "templating": {"list": [{"name": "datasource", "label": "Prometheus", "type": "datasource", "query": "prometheus", "current": {}},
                                         variable("job", "Job", f"label_values({metric}, job)"),
                                         variable("instance", "Server", f'label_values({metric}{{job=~"$job"}}, instance)')]}}
    pathlib.Path(__file__).with_name(uid.removeprefix("kumigraph-") + ".json").write_text(json.dumps(dashboard, indent=1) + "\n")


write("kumigraph", "Kumigraph", "kumigraph_postgres_up")

panels, y, ids = [], 0, iter(range(1, 1000))
PAUSED = [{"type": "value", "options": {"0": {"text": "NO"}, "1": {"text": "YES"}}}]


def wrong(metric, results):
    return f"sum(increase(kumigraph_relay_{metric}{{{SEL},result=~\"{results}\"}}[$__range]))"


def slowness(q, kind):
    return (f"histogram_quantile({q}, sum by (le, database) (rate(kumigraph_relay_request_duration_seconds_bucket{{{SEL},kind=\"{kind}\"}}[$__rate_interval])))")


row("Can the other database take over?")
line(4,
     (4, active()),
     (4, stat("Other is up", f"min(kumigraph_relay_other_reachable{{{SEL}}})", steps=[(None, "red"), (1, "green")], mappings=PAUSED)),
     (4, stat("Paused", f"max(kumigraph_relay_paused{{{SEL}}})", steps=[(None, "green"), (1, "orange")], mappings=PAUSED)),
     (4, stat("Queue", f"sum(kumigraph_relay_queue_entries{{{SEL}}})", steps=[(None, "green"), (100, "orange"), (10000, "red")])),
     (4, stat("Bad writes", wrong("writes_total", "different|refused|unknown|twice"), steps=[(None, "green"), (1, "red")], decimals=0,
              help="Writes that the other database refused, or whose nodes differ, over the period. They are on /relay/problems")),
     (4, stat("Bad answers", wrong("queries_compared_total", "different"), steps=[(None, "green"), (1, "red")], decimals=0,
              help="Queries with another answer, over the period. They are on /relay/problems")))
line(8,
     (12, series("Writes in the queue", [("writes", f"sum(kumigraph_relay_queue_entries{{{SEL}}})")], table=False)),
     (12, series("Age of the oldest", [("age", f"max(kumigraph_relay_queue_age_seconds{{{SEL}}})")], "s", table=False)))
row("Comparison")
line(8,
     (12, series("Writes copied, per second", [("{{result}}", rate("relay_writes_total", by="result"))], help="same: the nodes were read in both and are equal", stack=True,
                 colors={"same": "green", "different": "red", "refused": "red", "unknown": "orange", "twice": "orange", "suspect": "orange"})),
     (12, series("Queries compared, per second", [("{{result}}", rate("relay_queries_compared_total", by="result"))], stack=True,
                 help="skipped: the other database was late, or the relay busy. page: a page without a whole order", colors={"same": "green", "different": "red", "skipped": "gray"})))
row("Speed of both databases")
line(8,
     (12, series("Queries, 95 %", [("{{database}}", slowness(.95, "query"))], "s", help="Only the active one answers the application")),
     (12, series("Mutations, 95 %", [("{{database}}", slowness(.95, "mutation"))], "s")))
write("kumigraph-relay", "Kumigraph relay", "kumigraph_relay_queue_entries")
