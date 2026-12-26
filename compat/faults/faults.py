#!/usr/bin/env python3
"""Breaks things while writes go on, then counts the writes that are lost, done twice, or done by half.

usage: compat/faults/faults.py server|relay [scenario...]     KUMIGRAPH_IMAGE names the image, kumigraph:faults by default

It only uses its own containers, network and volumes, called kumi-fault-*, and removes them at the end (KEEP=1 keeps them).
What a client learns of each write: ok, refused (an answer of GraphQL with an error) or unknown (no answer, or a status of 5xx).
What must be true afterwards: ok is there once, refused is not there, unknown is there once or not at all, nothing is there
by half. With the relay both databases have the same; a write whose answer was lost may differ, if the relay says so.
"""
import collections, http.client, json, os, re, subprocess, sys, threading, time, urllib.request

IMAGE = os.environ.get("KUMIGRAPH_IMAGE", "kumigraph:faults")
SCHEMA = """
type Item { code: String! @id n: Int @search parts: [Part] @hasInverse(field: item) }
type Part { code: String! @id item: Item }
type Event { text: String! @search(by: [hash]) }
"""


def sh(*args, check=True):
    r = subprocess.run(args, capture_output=True, text=True)
    if check and r.returncode:
        raise RuntimeError(f"{' '.join(args)}: {r.stderr.strip()}")
    return r.stdout.strip()


def docker(*args, check=True):
    return sh("docker", *args, check=check)


kept = threading.local()  # one connection for each thread and port: a Mac runs out of ports with one for each request


def post(port, body, path="/graphql", kind="application/json", timeout=100):
    if not hasattr(kept, "to"):
        kept.to = {}
    c = kept.to.get(port) or http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    kept.to[port] = c
    try:
        c.request("POST", path, body if isinstance(body, str) else json.dumps(body), {"Content-Type": kind})
        r = c.getresponse()
        return r.status, r.read().decode()
    except (OSError, http.client.HTTPException):
        c.close()
        del kept.to[port]
        raise


def wait(what, ready, seconds=90):
    end, last = time.time() + seconds, "not ready"
    while time.time() < end:
        try:
            if ready():
                return
        except (OSError, http.client.HTTPException, ValueError, KeyError, RuntimeError) as err:
            last = f"{type(err).__name__} {err}"
        time.sleep(0.3)
    raise TimeoutError(f"{what}: {last}")


class Stack:
    def __init__(self, name, base, relay):
        self.name, self.relay = "kumi-fault-" + name, relay
        self.kumi, self.dgraph, self.front = base, base + 1, base + 2 if relay else base
        self.port = self.front

    def c(self, what):
        return f"{self.name}-{what}"

    def run(self, what, *args, cpus="2", memory="2g"):
        docker("run", "-d", "--name", self.c(what), "--network", self.name, "--network-alias", what, f"--cpus={cpus}", f"--memory={memory}", *args)

    def volume(self, what, size, uid):
        # its own small disk, that can be filled; the holder keeps it when the others stop
        docker("volume", "create", "--driver", "local", "--opt", "type=tmpfs", "--opt", "device=tmpfs", "--opt", f"o=size={size}m,uid={uid}", self.c(what))
        self.run(what + "-holder", "-v", f"{self.c(what)}:/v", "--entrypoint", "sleep", "postgres:18-alpine", "infinity", cpus="1", memory="1g")

    def start(self):
        self.stop()
        docker("network", "create", self.name)
        self.volume("pgdata", 700, 70)
        self.run("pg", "-v", f"{self.c('pgdata')}:/var/lib/postgresql", "-e", "POSTGRES_HOST_AUTH_METHOD=trust", "--shm-size=256m", "--restart", "unless-stopped",
                 "postgres:18-alpine", "-c", "max_wal_size=128MB")
        wait("PostgreSQL", lambda: docker("exec", self.c("pg"), "pg_isready", "-h", "127.0.0.1"))
        self.run("server", "-p", f"127.0.0.1:{self.kumi}:8080", "--restart", "unless-stopped", IMAGE, "-addr", ":8080", "-db", "postgres://postgres@pg/postgres",
                 "-whitelist", "0.0.0.0/0", memory="1g")
        if self.relay:
            self.run("dgraph", "-p", f"127.0.0.1:{self.dgraph}:8080", "-e", "DGRAPH_ALPHA_SECURITY=whitelist=0.0.0.0/0", "dgraph/standalone:v25.5.1", memory="3g")  # with 2, it may be killed in the middle
            self.volume("queue", 64, 65532)
            self.run("relay", "-v", f"{self.c('queue')}:/data", "-p", f"127.0.0.1:{self.front}:8080", "--restart", "unless-stopped", "--entrypoint", "/relay", IMAGE,
                     "-addr", ":8080", "-dgraph", "http://dgraph:8080", "-kumigraph", "http://server:8080", "-file", "/data/relay.db", "-whitelist", "0.0.0.0/0",
                     memory="1g")
            wait("Dgraph", lambda: '"healthy"' in urllib.request.urlopen(f"http://127.0.0.1:{self.dgraph}/health", timeout=3).read().decode())
        wait("the schema", lambda: "Success" in post(self.front, SCHEMA, "/admin/schema", "text/plain")[1], 60)
        for p in self.bases().values():
            wait("the types", lambda: '"data"' in post(p, {"query": "{ queryItem { code } }"})[1] and "errors" not in post(p, {"query": "{ queryItem { code } }"})[1])

    def stop(self):
        for c in docker("ps", "-aq", "--filter", f"name=^{self.name}-").split():
            docker("rm", "-f", c)
        for v in docker("volume", "ls", "-q", "--filter", f"name={self.name}-").split():
            docker("volume", "rm", v)
        docker("network", "rm", self.name, check=False)

    def bases(self):
        return {"kumigraph": self.kumi, "dgraph": self.dgraph} if self.relay else {"kumigraph": self.kumi}

    def status(self):
        return json.loads(urllib.request.urlopen(f"http://127.0.0.1:{self.front}/relay/status", timeout=5).read())

    # The faults

    def crash(self, what, down=2):
        docker("kill", self.c(what))
        time.sleep(down)
        docker("start", self.c(what))

    def restart(self, what):
        docker("restart", self.c(what))

    def freeze(self, what, seconds):
        docker("pause", self.c(what))
        time.sleep(seconds)
        docker("unpause", self.c(what))

    def cut(self, what, seconds):
        docker("network", "disconnect", "-f", self.name, self.c(what))
        time.sleep(seconds)
        docker("network", "connect", "--alias", what, self.name, self.c(what))

    def fill(self, what, seconds):
        docker("exec", self.c(what + "-holder"), "sh", "-c", "dd if=/dev/zero of=/v/fill bs=1M 2>/dev/null; dd if=/dev/zero of=/v/fill2 bs=1k 2>/dev/null; true")
        time.sleep(seconds)
        docker("exec", self.c(what + "-holder"), "rm", "/v/fill", "/v/fill2")

    def terminate(self, times):
        for _ in range(times):
            docker("exec", self.c("pg"), "psql", "-U", "postgres", "-qc", "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE pid <> pg_backend_pid() AND backend_type = 'client backend'")
            time.sleep(0.05)


class Writers:
    """Six clients that write all the time, and remember what they were told."""

    def __init__(self, stack, run):
        self.stack, self.run, self.over = stack, run, False
        self.said = {"item": {}, "event": {}, "counter": {}}
        self.messages, self.slowest = collections.Counter(), 0
        self.threads = [threading.Thread(target=self.write, args=(w,)) for w in range(6)]
        for t in self.threads:
            t.start()

    def ask(self, kind, key, query):
        start = time.time()
        try:
            code, body = post(self.stack.port, {"query": query})
            a = json.loads(body) if code < 500 else {}
            said = "unknown" if code >= 500 or "may be done or not" in body else "refused" if a.get("errors") else "ok"
            if said != "ok":
                self.messages[f"{said} {code}: {(a.get('errors') or [{'message': body}])[0]['message'][:150]}"] += 1
        except (OSError, http.client.HTTPException, ValueError) as err:
            said = "unknown"
            self.messages[f"unknown: {type(err).__name__}"] += 1
        self.slowest = max(self.slowest, time.time() - start)
        self.said[kind][key] = said

    def write(self, w):
        i = 0
        while not self.over:
            i += 1
            k = f"{self.run}-{w}-{i}"
            self.ask("item", k, f'mutation {{ addItem(input: [{{code: "{k}", n: {i}, parts: [{{code: "{k}-a"}}, {{code: "{k}-b"}}]}}]) {{ numUids }} }}')
            self.ask("event", k, f'mutation {{ addEvent(input: [{{text: "{k}"}}]) {{ numUids }} }}')
            self.ask("counter", (w, i), f'mutation {{ addItem(input: [{{code: "{self.run}-c{w}", n: {i}}}], upsert: true) {{ numUids }} }}')
            time.sleep(0.05)

    def finish(self):
        self.over = True
        for t in self.threads:
            t.join()


def contents(port, run):
    code, body = post(port, {"query": "{ queryItem { code n parts { code } } queryPart { code } queryEvent { text } }"})
    a = json.loads(body)
    if code != 200 or a.get("errors"):
        raise ValueError(body[:300])
    d = a["data"]
    return ({i["code"]: (i["n"], sorted(p["code"] for p in i["parts"])) for i in d["queryItem"] if i["code"].startswith(run + "-")},
            collections.Counter(e["text"] for e in d["queryEvent"] if e["text"].startswith(run + "-")),
            {p["code"] for p in d["queryPart"] if p["code"].startswith(run + "-")})


def check(said, items, events, parts, run):
    bad = collections.Counter()
    for k, s in said["item"].items():
        there = k in items
        bad["LOST: a node that was accepted"] += s == "ok" and not there
        bad["a refused node is there"] += s == "refused" and there
        bad["HALF: a node without its links"] += there and items[k][1] != [k + "-a", k + "-b"]
        bad["HALF: links without their node"] += not there and (k + "-a" in parts or k + "-b" in parts)
    for k, s in said["event"].items():
        bad["LOST: an event that was accepted"] += s == "ok" and not events[k]
        bad["a refused event is there"] += s == "refused" and events[k] > 0
        bad["TWICE: an event"] += events[k] > 1
    for w in {w for w, _ in said["counter"]}:
        kept = max((i for (v, i), s in said["counter"].items() if v == w and s == "ok"), default=0)
        bad["LOST: the last value"] += items.get(f"{run}-c{w}", (0,))[0] < kept
    return {k: n for k, n in bad.items() if n}


def scenario(stack, name, fault, before=3, after=5):
    run = f"{name}{int(time.time()) % 100000}"
    writers = Writers(stack, run)
    start = time.time()
    try:
        time.sleep(before)
        fault(stack)
        time.sleep(after)
    finally:
        writers.finish()
    found = {}
    for p in stack.bases().values():
        wait("the database after " + name, lambda: contents(p, run))
    notes = ""
    if stack.relay:
        try:
            wait("the queue", lambda: stack.status()["queue"] + stack.status()["suspects"] == 0, 60)
        except TimeoutError:
            found["STUCK: the queue does not get empty"] = 1
        s = stack.status()
        problems = json.loads(urllib.request.urlopen(f"http://127.0.0.1:{stack.front}/relay/problems").read()) or []
        kinds = collections.Counter(p["kind"] for p in problems)
        notes = f" problems {dict(kinds)}" if kinds else ""
        for p in problems[-2:]:
            notes += f"\n      {p['kind']}: {p['detail'][:220]}"
        both = {n: contents(p, run) for n, p in stack.bases().items()}
        for i, what in enumerate(("items", "events", "parts")):
            a, b = both["kumigraph"][i], both["dgraph"][i]
            if a != b:
                keys = [k for k in set(a) | set(b) if (a[k] if k in a else None) != (b[k] if k in b else None)] if i < 2 else list(a ^ b)
                told = " ".join(p["detail"] + p.get("query", "") for p in problems)
                for k in keys:
                    w = "-".join(k.split("-")[:-1] if i == 2 else k.split("-"))
                    tries = {t for (c, _), t in writers.said["counter"].items() if w == f"{run}-c{c}"}
                    said = "unknown" if "unknown" in tries else writers.said["event" if i == 1 else "item"].get(w, "ok")
                    how = "twice" if i == 1 and max(a[k], b[k]) > 1 else "one has it"
                    signaled = any(q in told for q in (f'"{w}"', f'\\"{w}\\"', f" {k},", f" {w},"))
                    fine = signaled and (said == "unknown" or how == "twice")
                    kind = "different, and the relay says so" if fine else "DIFFERENT" if signaled else "SILENT"
                    found[f"{kind}: {what}, {how}, the client learned {said}"] = found.get(f"{kind}: {what}, {how}, the client learned {said}", 0) + 1
        urllib.request.urlopen(urllib.request.Request(f"http://127.0.0.1:{stack.front}/relay/clear-problems", method="POST")).read()
        found.update({"active: " + k: v for k, v in check(writers.said, *both[s["active"]], run).items()})
    else:
        found = check(writers.said, *contents(stack.kumi, run), run)
    said = collections.Counter(s for kind in writers.said.values() for s in kind.values())
    serious = any(re.search(r"\b[A-Z]{4,}:", k) and "TWICE" not in k for k in found)
    print(f"{'FAIL' if serious else 'ok  '} {name:28} {time.time() - start:4.0f} s, {dict(said)}, slowest {writers.slowest:.1f} s{notes}", flush=True)
    for k, n in found.items():
        print(f"      {n} x {k}")
    for m, n in writers.messages.most_common(5):
        print(f"      {n} x said {m}")
    sys.stdout.flush()
    return not serious


SERVER = {
    "nothing": lambda s: None,
    "pg-crash": lambda s: s.crash("pg"),
    "pg-restart": lambda s: s.restart("pg"),
    "pg-down-40s": lambda s: s.crash("pg", 40),
    "pg-frozen": lambda s: s.freeze("pg", 15),
    "pg-cut": lambda s: s.cut("pg", 10),
    "pg-sessions-killed": lambda s: s.terminate(40),
    "pg-disk-full": lambda s: s.fill("pgdata", 12),
    "server-crash": lambda s: s.crash("server"),
    "server-restart": lambda s: s.restart("server"),
}
RELAY = {
    "nothing": lambda s: None,
    "server-crash": lambda s: s.crash("server", 5),
    "server-cut": lambda s: s.cut("server", 10),
    "pg-crash": lambda s: s.crash("pg"),
    "pg-down-40s": lambda s: s.crash("pg", 40),
    "pg-disk-full": lambda s: s.fill("pgdata", 12),
    "pg-sessions-killed": lambda s: s.terminate(40),
    "relay-crash": lambda s: [s.crash("relay", 1) or time.sleep(2) for _ in range(3)],
    "relay-restart": lambda s: s.restart("relay"),
    "relay-disk-full": lambda s: [docker("kill", s.c("server")), s.fill("queue", 10), docker("start", s.c("server"))],
    "dgraph-crash": lambda s: s.crash("dgraph", 3),
}


def main():
    which, only = sys.argv[1], sys.argv[2:]
    lane = int(os.environ.get("LANE", "0"))  # several can run side by side
    stack = Stack(f"{which}{lane}", 18200 + 10 * lane + (5 if which == "relay" else 0), which == "relay")
    good = True
    try:
        stack.start()
        todo = {n: f for n, f in (SERVER if which == "server" else RELAY).items() if not only or n in only}
        for n, f in todo.items():
            good &= scenario(stack, n, f)
        if which == "relay":  # the other way round: Kumigraph answers, Dgraph follows
            urllib.request.urlopen(urllib.request.Request(f"http://127.0.0.1:{stack.front}/relay/switch?to=kumigraph&force=true", method="POST")).read()
            for n, f in todo.items():
                good &= scenario(stack, "active-" + n, f)
    except TimeoutError as err:
        good = False
        print(f"FAIL {err}")
        for c in docker("ps", "-a", "--filter", f"name=^{stack.name}-", "--format", "{{.Names}} {{.Status}}").splitlines():
            log = subprocess.run(["docker", "logs", "--tail", "12", c.split()[0]], capture_output=True, text=True)
            print(c, (log.stdout + log.stderr)[-2500:], sep="\n")
    finally:
        if not os.environ.get("KEEP"):
            stack.stop()
    sys.exit(0 if good else 1)


main()
