"""Two-client handoff acceptance trial. Start it with run.sh.

Runs the scenario once per direction (Python writes and TypeScript reads, then the reverse) against
a throwaway container on an internal Docker network with its own volume. Prints one JSON evidence
line per check and exits non-zero on the first failed check. Tokens are kept in memory only and
handed to child processes on stdin.

With CELLAR_TRIAL_MODE=recovery (run.sh recovery) the recovery trial runs the same scenario,
but step 6 replaces the plain restart: hot backup, stop, restore from a read-only backup volume into
an empty volume and continue on a new container. It adds artifacts with several revisions, checks
their SHA-256 and historical bytes after the restore, and after step 11 exports the project, verifies
the bundle and imports it twice into a separate project.
"""

import asyncio
import hashlib
import io
import json
import os
import secrets
import subprocess
import sys
import tarfile
import time
from contextlib import AsyncExitStack
from datetime import UTC, datetime
from pathlib import Path
from urllib.parse import urlsplit

import httpx2
import tiktoken
from mcp import ClientSession
from mcp.client.streamable_http import streamable_http_client

HERE = Path(__file__).resolve().parent
ROOT = HERE.parents[1]
IMAGE = os.environ["CELLAR_IMAGE"]  # the per-run tag run.sh builds
RUN_LABEL = f"cellar.acceptance.run={IMAGE}"  # run.sh removes whatever still carries it on exit
RECOVERY = os.environ.get("CELLAR_TRIAL_MODE") == "recovery"
ENC = tiktoken.get_encoding("cl100k_base")
PRIVATE = ("Marisol", "555-0147", "ferry contact")
PROJECT = "harbor-survey"
R1 = "## Findings\n\nGauge G-7 drifts 4 mm per month.\n\n## Method\n\nReadings taken hourly.\n"
R2 = "## Findings\n\nGauge G-7 drifts 9 mm per month.\n\n## Method\n\nReadings taken hourly.\n"

seen: list[str] = []  # every text an MCP client received, checked for private content at the end


def now() -> str:
    return datetime.now(UTC).isoformat(timespec="seconds")


def record(step: str, **observed) -> None:
    print(json.dumps({"step": step, "at": now(), **observed}, ensure_ascii=False), flush=True)


def check(cond: bool, what: str) -> None:
    if not cond:
        raise AssertionError(what)


def docker(*args: str) -> str:
    return subprocess.run(["docker", *args], check=True, capture_output=True, text=True).stdout.strip()


class Container:
    """Throwaway network, volumes and containers, all labelled with this trial's unique name.
    close() removes only those: every container with the label, then the volumes and network it made."""

    def __init__(self, tag: str):
        self.base = name = f"cellar-acc-{tag}-{secrets.token_hex(6)}"
        self.net, self.vol, self.name = name + "-net", name + "-data", name
        self.label = f"cellar.acceptance={name}"
        self.made: list[tuple[str, ...]] = []  # volume and network removal commands, in creation order

    def labels(self) -> list[str]:
        return ["--label", self.label, "--label", RUN_LABEL]

    def create(self, mounts=(), env=()) -> None:
        docker("network", "create", "--internal", *self.labels(), self.net)
        self.made.append(("network", "rm", self.net))
        self.volume("data")
        self.start(self.name, self.vol, mounts, env)

    def volume(self, suffix: str) -> str:
        vol = f"{self.base}-{suffix}"
        docker("volume", "create", *self.labels(), vol)
        self.made.append(("volume", "rm", vol))
        return vol

    def start(self, name: str, vol: str, mounts=(), env=()) -> None:
        """Runs the image's supervisor with vol as /data on the internal network only."""
        self.name = name
        extra = [a for v, at in mounts for a in ("-v", f"{v}:{at}")] + [a for e in env for a in ("-e", e)]
        docker("run", "-d", "--name", name, *self.labels(), "--network", self.net, "-v", f"{vol}:/data", *extra, IMAGE)

    def mount_root(self, path: str) -> str:
        """Mode and owner of a mount point in the current container, read from the archive docker cp streams."""
        data = subprocess.check_output(["docker", "cp", f"{self.name}:{path}", "-"])
        with tarfile.open(fileobj=io.BytesIO(data), mode="r|") as archive:
            m = archive.next()
            check(m is not None and m.isdir(), f"missing mount directory {path}")
        return f"{m.mode:04o} {m.uid}:{m.gid}"

    def fresh_mounts(self, *paths: str) -> dict:
        """New named volumes must reach uid 1000 as the image's empty 0700 directories, with no preparation step."""
        roots = {p: self.mount_root(p) for p in paths}
        check(all(r == "0700 1000:1000" for r in roots.values()), f"mount points {roots}")
        return roots

    def cellar(self, *args: str, mounts=()) -> subprocess.CompletedProcess:
        """One-off `cellar` command as the service user, read-only root, no capabilities, no network."""
        extra = [a for m in mounts for a in ("-v", m)]
        return subprocess.run(["docker", "run", "--rm", *self.labels(), "--network", "none", "--read-only", "--cap-drop", "ALL",
                               "--user", "1000:1000", "--entrypoint", "/usr/bin/cellar", *extra, IMAGE, *args],
                              capture_output=True, text=True)

    def url(self) -> str:
        ip = docker("inspect", "-f", f'{{{{(index .NetworkSettings.Networks "{self.net}").IPAddress}}}}', self.name)
        return f"http://{ip}:8080"

    def close(self) -> None:
        # A failed run can still leave a created container; the label matches only this trial's.
        ids = subprocess.run(["docker", "ps", "-aq", "--filter", f"label={self.label}"], capture_output=True, text=True).stdout.split()
        for args in [("rm", "-f", i) for i in ids] + list(reversed(self.made)):
            res = subprocess.run(["docker", *args], capture_output=True, text=True)
            if res.returncode:
                print(f"cleanup: docker {' '.join(args)} failed: {res.stderr.strip()}", file=sys.stderr)
        self.made.clear()


async def healthy(url: str) -> None:
    async with httpx2.AsyncClient(timeout=2) as http:
        for _ in range(150):
            try:
                if (await http.get(url + "/health")).status_code == 200:
                    return
            except httpx2.HTTPError:
                pass
            await asyncio.sleep(0.2)
    raise AssertionError("container did not become healthy")


class Owner:
    def __init__(self, url: str, token: str):
        self.http = httpx2.AsyncClient(base_url=url + "/api/v1", headers={"Authorization": f"Bearer {token}"}, timeout=10)

    async def __call__(self, method: str, path: str, body=None, status: int = 200):
        res = await self.http.request(method, path, json=body)
        check(res.status_code == status, f"owner {method} {path}: {res.status_code} {res.text[:200]}")
        return res.json() if res.content else None

    async def upload(self, path: str, data: bytes, media: str, key: str, status: int = 201):
        res = await self.http.post(path, content=data, headers={"Content-Type": media, "Idempotency-Key": key})
        check(res.status_code == status, f"owner upload {path}: {res.status_code} {res.text[:200]}")
        return res.json()


class PyClient:
    """Python MCP SDK client: one session until close()."""

    kind = "Python MCP SDK"

    async def open(self, url: str, token: str):
        self.stack = AsyncExitStack()
        try:
            http = await self.stack.enter_async_context(
                httpx2.AsyncClient(headers={"Authorization": f"Bearer {token}"}, timeout=30))
            read, write = await self.stack.enter_async_context(streamable_http_client(url + "/mcp", http_client=http))
            self.session = await self.stack.enter_async_context(ClientSession(read, write))
            await self.session.initialize()
        except BaseException as err:
            await self.stack.aclose()
            raise ConnectionError(repr(err)) from None
        return self

    async def call(self, tool: str, args: dict) -> dict:
        result = await self.session.call_tool(tool, args)
        seen.append(result.content[0].text)
        return {"isError": bool(result.is_error), "text": result.content[0].text}

    async def close(self):
        await self.stack.aclose()


class TsClient:
    """TypeScript MCP SDK client in a Node child process (ts_client.mjs)."""

    kind = "TypeScript MCP SDK"

    async def open(self, url: str, token: str):
        self.proc = await asyncio.create_subprocess_exec(
            "node", str(HERE / "ts_client.mjs"), stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE)
        first = await self._send({"url": url + "/mcp", "token": token})
        if "error" in first:
            await self.close()
            raise ConnectionError(first["error"])
        return self

    async def _send(self, msg: dict) -> dict:
        self.proc.stdin.write((json.dumps(msg) + "\n").encode())
        await self.proc.stdin.drain()
        return json.loads(await self.proc.stdout.readline())

    async def call(self, tool: str, args: dict) -> dict:
        out = await self._send({"tool": tool, "arguments": args})
        check("error" not in out, f"TypeScript client error: {out.get('error')}")
        seen.append(out["text"])
        return out

    async def close(self):
        self.proc.stdin.close()
        await self.proc.wait()


async def ok(client, tool: str, args: dict):
    out = await client.call(tool, args)
    check(not out["isError"], f"{tool} {args} failed: {out['text'][:200]}")
    return json.loads(out["text"])


def refs_to(payload, title: str) -> list[dict]:
    """Every reference to the titled object anywhere in a context payload."""
    found = []
    def walk(x):
        if isinstance(x, dict):
            if x.get("title") == title and "cited_revision" in x:
                found.append(x)
            for v in x.values():
                walk(v)
        elif isinstance(x, list):
            for v in x:
                walk(v)
    walk(payload)
    return found


def by_title(items, title):
    return next((x for x in items if x["title"] == title), None)


async def owner_view_toggle(url: str, token: str, title: str) -> dict:
    proc = await asyncio.create_subprocess_exec(
        "node", str(HERE / "owner_view.mjs"), stdin=asyncio.subprocess.PIPE, stdout=asyncio.subprocess.PIPE)
    out, _ = await proc.communicate(json.dumps({"base": url, "token": token, "title": title}).encode())
    check(proc.returncode == 0, "owner view run failed")
    return json.loads(out)


async def trial(writer_cls, reader_cls) -> None:
    A, B = writer_cls(), reader_cls()
    seen.clear()
    direction = f"A={A.kind}, B={B.kind}"
    record("direction", clients=direction)
    box = Container(("rec-" if RECOVERY else "") + ("py-ts" if writer_cls is PyClient else "ts-py"))
    try:
        if RECOVERY:
            box.backups = box.volume("backup")
            box.create(mounts=[(box.backups, "/backup")], env=ARTIFACT_ENV)
        else:
            box.create()
        url = box.url()
        await healthy(url)
        net = json.loads(docker("network", "inspect", box.net))[0]
        nets = json.loads(docker("inspect", "-f", "{{json .NetworkSettings.Networks}}", box.name))
        check(net["Internal"] and list(nets) == [box.net], "container must be on the internal network only")
        roots = box.fresh_mounts("/data", *(["/backup"] if RECOVERY else []))
        record("setup", network_internal=net["Internal"], container_networks=list(nets), mount_points=roots)

        owner_token = docker("exec", box.name, "ct", "run", "cellar", "--", "cellar", "bootstrap").splitlines()[-1]
        owner = Owner(url, owner_token)
        made = {n: await owner("POST", "/clients", {"name": n, "access": "projects"}, 201) for n in ("Client A", "Client B")}
        tok = {n: m["token"] for n, m in made.items()}
        cid = {n: m["client"]["id"] for n, m in made.items()}
        check(tok["Client A"] != tok["Client B"] and cid["Client A"] != cid["Client B"], "credentials must differ")
        await owner("POST", "/projects", {"slug": PROJECT, "name": "Harbor survey"}, 201)
        report = (await owner("POST", f"/projects/{PROJECT}/objects",
                              {"type": "document", "title": "Tide gauge review", "body": R1}, 201))["id"]
        note = (await owner("POST", f"/projects/{PROJECT}/objects",
                            {"type": "note", "title": "Private: ferry contact", "body": "Call Marisol Quint at 555-0147"}, 201))["id"]
        cite = [{"object_id": report, "revision": 1, "section": "Findings"}]
        if RECOVERY:
            arts = await upload_artifacts(owner)

        # Step 1: both clients list the project and cannot find or read the note; the owner can.
        a = await A.open(url, tok["Client A"])
        b = await B.open(url, tok["Client B"])
        for name, c in (("A", a), ("B", b)):
            slugs = [p["slug"] for p in (await ok(c, "execute", {"name": "projects.list"}))["projects"]]
            check(slugs == [PROJECT], f"{name} projects: {slugs}")
            hits = {q: len((await ok(c, "search", {"project": PROJECT, "query": q}))["results"]) for q in PRIVATE}
            check(not any(hits.values()), f"{name} found private note: {hits}")
            ids = [o["object_id"] for o in (await ok(c, "execute", {"name": "objects.list", "arguments": {"project": PROJECT}}))["objects"]]
            check(note not in ids and report in ids, f"{name} listing: {ids}")
            by_id = await c.call("read", {"project": PROJECT, "object_id": note})
            check(by_id["isError"] and by_id["text"].startswith("not_found:"), f"{name} read note: {by_id}")
            titled = await c.call("read", {"project": PROJECT, "object_id": "Private: ferry contact"})
            check(titled["isError"], f"{name} read note by title: {titled}")
            record("1", client=name, projects=slugs, private_search_hits=hits, listing_has_note=False,
                   read_note_by_id=by_id["text"], read_note_by_title=titled["text"])
        owner_note = await owner("GET", f"/projects/{PROJECT}/objects/{note}")
        check(owner_note["title"] == "Private: ferry contact", "owner reads the note")
        record("1", client="Owner", reads_note=True)

        # Discovery, from A's session.
        ops = (await ok(a, "discover", {"query": "record decision"}))["operations"]
        schema = await ok(a, "describe", {"name": "decisions.record"})
        expected = json.loads((ROOT / "test/acceptance/decisions.record.json").read_text())
        check(ops[0]["name"] == "decisions.record" and schema == expected, "discover/describe")
        record("discovery", first=ops[0]["name"], describe_matches_fixture=True)

        # Steps 2 to 4: A records a finding, a decision and a handoff, then ends its session.
        finding = await ok(a, "execute", {"name": "findings.record", "arguments": {
            "project": PROJECT, "title": "G-7 drift is 4 mm per month", "references": cite, "idempotency_key": "a-finding-1"}})
        decision = await ok(a, "execute", {"name": "decisions.record", "arguments": {
            "project": PROJECT, "title": "Replace gauge G-7 before March", "references": cite, "idempotency_key": "a-decision-1"}})
        handoff = await ok(a, "execute", {"name": "handoffs.record", "arguments": {
            "project": PROJECT, "objective": "Decide G-7 replacement", "progress": "Finding and decision recorded",
            "next_action": "Request quote from Brightwater Marine", "references": cite, "idempotency_key": "a-handoff-1"}})
        history = (await owner("GET", f"/projects/{PROJECT}/history"))["changes"]
        for step, obj in (("2", finding), ("3", decision), ("4", handoff)):
            ref = obj["references"][0]
            check(obj["author"]["name"] == "Client A" and obj["created_at"], f"step {step} author")
            check((ref["object_id"], ref["cited_revision"], ref["section"]) == (report, 1, "Findings"), f"step {step} ref")
            check(any(h["object_id"] == obj["id"] and h["author"]["name"] == "Client A" for h in history), f"step {step} history")
            record(step, client="A", id=obj["id"], title=obj["title"], author=obj["author"]["name"],
                   created_at=obj["created_at"], reference={k: ref[k] for k in ("title", "section", "cited_revision", "current_revision")},
                   fields=obj["fields"] or None, in_owner_history=True)
        if RECOVERY:
            exp = await ok(a, "execute", {"name": "artifacts.export", "arguments": {"project": PROJECT, "idempotency_key": "a-export-1",
                "objects": [{"object_id": report, "revision": 1}, {"object_id": finding["id"], "revision": 1}]}})
            body = await download(owner, url, PROJECT, exp["artifact_id"], 1)
            check(hashlib.sha256(body).hexdigest() == exp["digest"] and len(body) == exp["size"], "A's export digest")
            arts[(exp["artifact_id"], 1)] = body
            record("4", client="A", artifact_export={"revision": exp["revision"], "size": exp["size"], "sha256": exp["digest"][:16]})
        await a.close()
        record("4", client="A", session="closed")

        # Step 5: the owner creates r2.
        await owner("POST", f"/projects/{PROJECT}/objects/{report}/revisions",
                    {"title": "Tide gauge review", "body": R2, "expected_revision": 1}, 201)
        revs = (await owner("GET", f"/projects/{PROJECT}/objects/{report}/revisions"))["revisions"]
        current = await owner("GET", f"/projects/{PROJECT}/objects/{report}")
        check([r["revision"] for r in revs] == [1, 2] and current["revision"] == 2, "step 5 revisions")
        record("5", revisions=[r["revision"] for r in revs], current=current["revision"])

        # Step 6: restart with the same volume on the internal network, or, in recovery mode,
        # hot backup, stop, restore into an empty volume and start a new container on it.
        await b.close()
        if RECOVERY:
            url = await recover(box, owner, url, arts)
        else:
            docker("restart", box.name)
            url = box.url()
            await healthy(url)
        await owner.http.aclose()
        owner = Owner(url, owner_token)
        objs = {o["object_id"]: o for o in (await owner("GET", f"/projects/{PROJECT}/objects"))["objects"]}
        check({report, note, finding["id"], decision["id"], handoff["id"]} <= objs.keys(), "step 6 objects")
        check(objs[report]["revision"] == 2 and len((await owner("GET", f"/projects/{PROJECT}/objects/{report}/revisions"))["revisions"]) == 2, "step 6 report")
        record("6", restarted=True, **({"volume_kept": False, "restored_from_backup": True} if RECOVERY else {"volume_kept": True}), objects_present=sorted(o["type"] for o in objs.values()),
               report_revision=objs[report]["revision"])
        b = await B.open(url, tok["Client B"])

        # Step 7: B's context, counted independently over the exact returned text.
        ctx_args = {"project": PROJECT, "max_tokens": 2000}
        text = (await b.call("context", ctx_args))["text"]
        ctx = json.loads(text)
        count = len(ENC.encode_ordinary(text))
        refs = refs_to(ctx, "Tide gauge review")
        check(count <= 2000 and ctx["tokens"] == count, f"step 7 tokens {count} vs {ctx['tokens']}")
        check(by_title(ctx["decisions"], "Replace gauge G-7 before March") is not None, "step 7 decision")
        check(ctx["handoffs"][0]["fields"]["next_action"] == "Request quote from Brightwater Marine", "step 7 next action")
        check(refs and all((r["cited_revision"], r["current_revision"], r["outdated"]) == (1, 2, True) for r in refs), f"step 7 refs {refs}")
        check(not any(p in text for p in PRIVATE), "step 7 private content")
        authors = {g: [x["author"] for x in ctx[g]] for g in ("handoffs", "decisions", "findings")}
        check(all(v == ["Client A"] for v in authors.values()), f"step 7 authors {authors}")
        check(ctx["search_modes"] == ["fts5"], "step 7 search modes")
        g7 = (await ok(b, "search", {"project": PROJECT, "query": "G-7"}))["results"]
        check(len(g7) >= 3, "step 7 local search")
        record("7", client="B", tiktoken_count=count, payload_tokens=ctx["tokens"], bytes=len(text.encode()),
               truncated=ctx["truncated"], omitted=ctx["omitted"], references=[{k: r[k] for k in ("section", "cited_revision", "current_revision", "outdated")} for r in refs],
               authors=authors, private_found=False, search_modes=ctx["search_modes"], search_g7_results=len(g7))

        # Steps 8 and 9: cited and current section.
        r1 = await ok(b, "read", {"project": PROJECT, "object_id": report, "revision": 1, "section": "Findings"})
        r2 = await ok(b, "read", {"project": PROJECT, "object_id": report, "section": "Findings"})
        check((r1["content"], r1["revision"]) == ("Gauge G-7 drifts 4 mm per month.", 1), f"step 8 {r1}")
        check((r2["content"], r2["revision"]) == ("Gauge G-7 drifts 9 mm per month.", 2), f"step 9 {r2}")
        record("8", client="B", content=r1["content"], revision=r1["revision"], current_revision=r1["current_revision"])
        record("9", client="B", content=r2["content"], revision=r2["revision"])

        # Step 10: make B read-only and restore it within B's open session, then revoke A.
        repeat = [("context", ctx_args), ("search", {"project": PROJECT, "query": "G-7"}),
                  ("search", {"project": PROJECT, "query": "drifts"}),
                  ("read", {"project": PROJECT, "object_id": handoff["id"]}),
                  ("read", {"project": PROJECT, "object_id": report, "revision": 1, "section": "Findings"})]
        before = [await ok(b, t, x) for t, x in repeat]
        check(before[1]["results"] and before[2]["results"], "step 10 results before the change")
        await owner("PUT", f"/clients/{cid['Client B']}/access", {"access": "read"}, 204)
        changed_at = now()
        check([await ok(b, t, x) for t, x in repeat[1:]] == before[1:], "step 10 read-only reads")
        refused = await b.call("execute", {"name": "findings.record", "arguments": {"project": PROJECT, "title": "Refused"}})
        check(refused["isError"] and refused["text"].startswith("forbidden:"), f"step 10 read-only write: {refused}")
        record("10", client="B", read_only_at=changed_at, write=refused["text"])
        await owner("PUT", f"/clients/{cid['Client B']}/access", {"access": "projects"}, 204)
        restored = [await ok(b, t, x) for t, x in repeat]
        check([len(r["results"]) for r in restored[1:3]] == [len(r["results"]) for r in before[1:3]], "step 10 restore search")
        check(by_title(restored[0]["decisions"], "Replace gauge G-7 before March") and restored[4]["content"] == r1["content"], "step 10 restore")
        record("10", client="B", restored_at=now(), restored_ok=True)

        await owner("DELETE", f"/clients/{cid['Client A']}", status=204)
        try:
            await A.__class__().open(url, tok["Client A"])
            check(False, "revoked A connected")
        except ConnectionError as err:
            sdk_error = str(err)[:160]
        raw = {}
        async with httpx2.AsyncClient(timeout=10, headers={
                "Authorization": f"Bearer {tok['Client A']}", "Accept": "application/json, text/event-stream",
                "MCP-Protocol-Version": "2025-06-18"}) as http:
            for i, (method, params) in enumerate((("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                                    "clientInfo": {"name": "raw", "version": "0"}}), ("tools/list", {}))):
                res = await http.post(url + "/mcp", json={"jsonrpc": "2.0", "id": i, "method": method, "params": params})
                raw[method] = [res.status_code, res.headers.get("www-authenticate")]
            raw["GET /api/v1/me"] = [(await http.get(url + "/api/v1/me")).status_code, None]
        check(all(v[0] == 401 for v in raw.values()), f"step 10 revoked A {raw}")
        record("10", client="A", revoked=True, sdk_connect_error=sdk_error, raw_status=raw)
        history = (await owner("GET", f"/projects/{PROJECT}/history"))["changes"]
        attributed = {h["title"]: h["author"]["name"] for h in history if h["object_id"] in (finding["id"], decision["id"], handoff["id"])}
        check(set(attributed.values()) == {"Client A"} and len(attributed) == 3, f"step 10 history {attributed}")
        record("10", client="Owner", history_attribution=attributed)

        # Step 11: delete the decision through the real owner view, then restore it from the entry itself.
        def keep(c):
            return {g: [{k: x[k] for k in ("id", "revision", "title", "fields", "author") if k in x} for x in c[g]] for g in ("handoffs", "findings")}
        pre = keep(restored[0])
        view = await owner_view_toggle(url, owner_token, "Replace gauge G-7 before March")
        check(view["list"] == "Memory" and view["did"] == "Move to trash" and "to the trash." in view["status"], f"step 11 view {view}")
        ctx = await ok(b, "context", ctx_args)
        check(by_title(ctx["decisions"], "Replace gauge G-7 before March") is None and keep(ctx) == pre, "step 11 context after the deletion")
        changes = [h for h in (await owner("GET", f"/projects/{PROJECT}/history"))["changes"] if h["object_id"] == decision["id"]]
        gone = changes[0]
        check((gone["action"], gone.get("undoes"), gone["removed"], gone["author"]["name"]) == ("delete", None, True, "Owner"), f"step 11 history {gone}")
        record("11", client="Owner view (jsdom)", view=view, history=[{k: h[k] for k in ("revision", "action", "removed", "created_at")} | {"author": h["author"]["name"]} for h in changes])
        record("11", client="B", decision_in_context=False, finding_and_handoff_unchanged=True)
        view = await owner_view_toggle(url, owner_token, "Replace gauge G-7 before March")
        check(view["list"] == "Activity" and view["did"] == "Restore" and view["status"] == "restored", f"step 11 restore {view}")
        ctx = await ok(b, "context", ctx_args)
        check(by_title(ctx["decisions"], "Replace gauge G-7 before March") is not None, "step 11 restored decision")
        record("11", client="Owner view (jsdom), B", restored_from_entry=True, view=view, decision_in_context=True)
        await b.close()
        if RECOVERY:
            await bundle_roundtrip(box, owner, owner_token, B, tok["Client B"], cid, report, finding["id"], note, arts)
        check(not any(p in t for t in seen for p in PRIVATE), "private content reached a client")
        record("privacy", client_responses=len(seen), private_found=False)
    finally:
        box.close()


ARTIFACT_ENV = ("CELLAR_PUBLIC_URL=http://cellar.localhost:8080", "CELLAR_ARTIFACT_PUBLIC_URL=http://artifacts.localhost:8081")
# Deterministic content, so the SHA-256 values repeat across runs: a CSV with three revisions, 256 KiB binaries with two.
ARTIFACTS = [("tides.csv", "text/csv", [b"time,level_m\n00:00,1.20\n", b"time,level_m\n00:00,1.20\n01:00,1.34\n",
                                         b"time,level_m\n00:00,1.21\n01:00,1.34\n02:00,1.52\n"]),
             ("gauge-g7.bin", "application/octet-stream", [hashlib.shake_256(b"g7-%d" % i).digest(256 << 10) for i in (1, 2)])]


async def upload_artifacts(owner) -> dict:
    """Uploads ARTIFACTS as the owner. Returns {(artifact_id, revision): bytes}."""
    arts = {}
    for name, media, revs in ARTIFACTS:
        aid = None
        for n, data in enumerate(revs, 1):
            path = (f"/projects/{PROJECT}/artifacts?filename={name}" if n == 1 else
                    f"/projects/{PROJECT}/artifacts/{aid}/revisions?filename={name}&expected_revision={n - 1}")
            meta = await owner.upload(path, data, media, f"{name}-{n}")
            aid = meta["id"]
            check((meta["revision"], meta["digest"], meta["size"]) == (n, hashlib.sha256(data).hexdigest(), len(data)), f"upload {name} r{n}")
            arts[(aid, n)] = data
    record("artifacts", uploaded=[{"filename": f, "revisions": len(r), "sha256": [hashlib.sha256(d).hexdigest()[:16] for d in r]}
                                  for f, _, r in ARTIFACTS])
    return arts


async def download(owner, url: str, project: str, aid: str, rev: int) -> bytes:
    """Fetches one artifact revision through a download grant on the artifact listener. The link is a
    bearer secret: it stays in this function and is never recorded."""
    link = urlsplit((await owner("POST", f"/projects/{project}/artifacts/{aid}/grants", {"mode": "download", "revision": rev}, 201))["url"])
    async with httpx2.AsyncClient(timeout=30) as http:
        res = await http.get(url.replace(":8080", ":8081") + link.path, headers={"Host": link.netloc})
    check(res.status_code == 200, f"download {aid} r{rev}: {res.status_code}")
    return res.content


async def verify_artifacts(owner, url: str, project: str, arts: dict, ids=None) -> int:
    """Checks metadata and downloaded bytes of every revision in arts; ids maps artifact IDs to another project's."""
    total = 0
    for (aid, rev), data in sorted(arts.items()):
        aid = (ids or {}).get(aid, aid)
        meta = await owner("GET", f"/projects/{project}/artifacts/{aid}?revision={rev}")
        got = await download(owner, url, project, aid, rev)
        sha = hashlib.sha256(data).hexdigest()
        check((meta["revision"], meta["digest"], meta["size"]) == (rev, sha, len(data)), f"{project} artifact {aid} r{rev} metadata")
        check(hashlib.sha256(got).hexdigest() == sha and got == data, f"{project} artifact {aid} r{rev} bytes")
        total += len(got)
    return total


async def state(owner, project: str = PROJECT, artifacts=()) -> dict:
    """Everything the owner can list about one project and the clients, to compare installations."""
    s = {k: await owner("GET", p) for k, p in (("clients", "/clients"), ("projects", "/projects"), ("objects", f"/projects/{project}/objects"), ("history", f"/projects/{project}/history"))}
    s["revisions"] = {o["object_id"]: [await owner("GET", f"/projects/{project}/objects/{o['object_id']}?revision={r}")
                                       for r in range(1, o["revision"] + 1)] for o in s["objects"]["objects"]}
    s["artifacts"] = [await owner("GET", f"/projects/{project}/artifacts/{aid}?revision={r}") for aid, r in sorted(artifacts)]
    return s


def cellar_out(res: subprocess.CompletedProcess, what: str) -> str:
    check(res.returncode == 0, f"{what}: exit {res.returncode}: {res.stderr.strip()[-300:]}")
    return res.stdout.strip()


async def recover(box, owner, url: str, arts: dict) -> str:
    """Step 6 in recovery mode. Returns the restored instance's URL."""
    before = await state(owner, artifacts=arts)
    # Hot backup while the owner keeps reading through the API.
    started = time.monotonic()
    job = asyncio.create_task(asyncio.to_thread(subprocess.run, ["docker", "exec", box.name, "ct", "run", "cellar", "--",
                                                                 "cellar", "backup", "-out", "/backup/hot"], capture_output=True, text=True))
    reads = 0
    while not job.done():
        await owner("GET", f"/projects/{PROJECT}/history")
        reads += 1
    backed = cellar_out(await job, "hot backup")
    backup_s = round(time.monotonic() - started, 2)
    await healthy(url)
    record("6", backup=backed, seconds=backup_s, owner_reads_during_backup=reads, server_running=True)

    docker("stop", box.name)
    restored = box.volume("restored")  # fresh: the offline restore below writes it as uid 1000 directly
    ro = f"{box.backups}:/backup:ro"
    started = time.monotonic()
    out = cellar_out(box.cellar("restore", "-in", "/backup/hot", "-data", "/data", mounts=[f"{restored}:/data", ro]), "restore")
    restore_s = round(time.monotonic() - started, 2)
    again = box.cellar("restore", "-in", "/backup/hot", "-data", "/data", mounts=[f"{restored}:/data", ro])
    check(again.returncode != 0, "a second restore into the now non-empty volume must be refused")
    record("6", restore=out, seconds=restore_s, backup_mount="read-only", second_restore_refused=again.stderr.strip()[-160:])

    old, box.restored, box.bundles = box.name, restored, box.volume("bundles")
    box.start(box.base + "-restored", restored, mounts=[(box.bundles, "/bundles")], env=ARTIFACT_ENV)
    mounts = {m["Destination"]: m.get("Name") for m in json.loads(docker("inspect", "-f", "{{json .Mounts}}", box.name))}
    check(mounts["/data"] == restored and box.vol not in mounts.values() and "/backup" not in mounts, f"restored mounts {mounts}")
    roots = box.fresh_mounts("/data", "/bundles")
    url = box.url()
    await healthy(url)
    owner = Owner(url, owner.http.headers["Authorization"].removeprefix("Bearer "))
    try:
        after = await state(owner, artifacts=arts)
        check(after == before, "restored state differs: " + ", ".join(k for k in before if before[k] != after[k]))
        total = await verify_artifacts(owner, url, PROJECT, arts)
    finally:
        await owner.http.aclose()
    record("6", restored_container=box.name, replaced=old, mount_points=roots, original_volume_mounted=False, same_owner_token=True,
           identical={"clients": len(before["clients"]["clients"]), "access": [c["access"] for c in before["clients"]["clients"]],
                      "objects": len(before["objects"]["objects"]), "object_revisions": sum(map(len, before["revisions"].values())),
                      "history_changes": len(before["history"]["changes"]), "artifact_revisions": len(before["artifacts"])},
           artifact_revisions_verified=len(arts), artifact_bytes=total)
    return url


def bundle_files(box, path: str) -> dict:
    """Reads a bundle directory out of the running container's volume, in memory."""
    tar = subprocess.run(["docker", "cp", f"{box.name}:{path}", "-"], check=True, capture_output=True).stdout
    root = path.rsplit("/", 1)[1] + "/"
    with tarfile.open(fileobj=io.BytesIO(tar)) as t:
        return {m.name.removeprefix(root): t.extractfile(m).read() for m in t.getmembers() if m.isfile()}


def bundle_view(files: dict) -> dict:
    """Checks every digest and size in a bundle and returns its content without IDs or principals."""
    man = json.loads(files["manifest.json"])
    def blob(f):
        data = files[f["path"]]
        check(hashlib.sha256(data).hexdigest() == f["sha256"] and len(data) == f["size"], f"bundle file {f['path']}")
        return data
    for f in man["blobs"]:
        blob(f)
    objs = {e["id"]: json.loads(files[e["path"]]) for e in man["objects"]}
    arts = {e["id"]: json.loads(files[e["path"]]) for e in man["artifacts"]}
    titles = {i: o["revisions"][0]["title"] for i, o in objs.items()}
    view = {"objects": sorted((o["type"], [(r["revision"], r["action"], r["removed"], r["title"], blob(r["body"]).decode(),
                                            [(titles[x["object_id"]], x["revision"], x["section"]) for x in r["references"]],
                                            r["author"]["name"], r["created_at"]) for r in o["revisions"]]) for o in objs.values()),
            "artifacts": sorted([(r["filename"], r["blob"]["sha256"]) for r in a["revisions"]] for a in arts.values())}
    return {"files": files, "manifest": man, "objects": objs, "artifacts": arts, "view": view}


async def bundle_roundtrip(box, owner, owner_token, B, b_token, cid, report, finding, note, arts) -> None:
    """After step 11: export, verify-bundle, then two offline imports into a separate project."""
    copy_slug = PROJECT + "-copy"
    ro = f"{box.bundles}:/bundles:ro"
    out = cellar_out(subprocess.run(["docker", "exec", box.name, "ct", "run", "cellar", "--", "cellar", "export", "-project", PROJECT,
                                     "-out", "/bundles/survey"], capture_output=True, text=True), "export")
    verified = cellar_out(box.cellar("verify-bundle", "-in", "/bundles/survey", mounts=[ro]), "verify-bundle")
    src = bundle_view(bundle_files(box, "/bundles/survey"))
    rep = src["objects"][report]
    check(src["manifest"]["include_notes"] is False and note not in src["objects"], "bundle holds the private note")
    check([src["files"][r["body"]["path"]].decode() for r in rep["revisions"]] == [R1, R2], "bundle report revisions")
    check([(x["object_id"], x["revision"], x["section"]) for x in src["objects"][finding]["revisions"][0]["references"]]
          == [(report, 1, "Findings")], "bundle finding reference")
    check({(a, r["revision"]): r["blob"]["sha256"] for a, x in src["artifacts"].items() for r in x["revisions"]}
          == {k: hashlib.sha256(v).hexdigest() for k, v in arts.items()}, "bundle artifact digests")
    record("bundle", export=out, verify=verified, private_note_exported=False, report_markdown_exact=True,
           files=len(src["manifest"]["blobs"]) + sum(len(o["revisions"]) for o in src["objects"].values()))

    snaps, outs = [], []
    for attempt in (1, 2):
        docker("stop", box.name)  # import is an offline tool
        outs.append(cellar_out(box.cellar("import", "-in", "/bundles/survey", "-project", copy_slug, "-data", "/data",
                                          mounts=[f"{box.restored}:/data", ro]), f"import {attempt}"))
        docker("start", box.name)
        url = box.url()
        await healthy(url)
        await owner.http.aclose()
        owner = Owner(url, owner_token)
        snaps.append(await state(owner, copy_slug))
    check(outs[0].startswith("Created project") and outs[1].startswith("Unchanged project"), f"imports {outs}")
    check(snaps[0] == snaps[1], "the second import changed something: " + ", ".join(k for k in snaps[0] if snaps[0][k] != snaps[1][k]))
    record("import", first=outs[0], second=outs[1], second_import_identical_state=True)

    copy = next(p for p in snaps[1]["projects"]["projects"] if p["slug"] == copy_slug)
    clients = snaps[1]["clients"]["clients"]
    provenance = [c for c in clients if c["id"] not in cid.values()]
    check(provenance and all(c.get("revoked_at") for c in provenance), f"provenance clients {provenance}")
    # Export the copy too: its IDs locate imported artifacts, and its content must equal the source's.
    cellar_out(subprocess.run(["docker", "exec", box.name, "ct", "run", "cellar", "--", "cellar", "export", "-project", copy_slug,
                               "-out", "/bundles/copy"], capture_output=True, text=True), "export copy")
    dst = bundle_view(bundle_files(box, "/bundles/copy"))
    check(dst["view"] == src["view"], "copy content differs from the source")
    check(not set(dst["objects"]) & set(src["objects"]) and not set(dst["artifacts"]) & set(src["artifacts"]), "copy reuses source IDs")
    authors = {r["author"]["id"] for o in dst["objects"].values() for r in o["revisions"]} | \
              {r["author"]["id"] for a in dst["artifacts"].values() for r in a["revisions"]}
    check(not authors & set(cid.values()), "copy attributed to a source client identity")
    ids = {s: d for s, d in zip(sorted(src["artifacts"], key=lambda i: src["artifacts"][i]["created_at"] + i),
                                sorted(dst["artifacts"], key=lambda i: dst["artifacts"][i]["created_at"] + i))}
    check(all([r["blob"]["sha256"] for r in src["artifacts"][s]["revisions"]] == [r["blob"]["sha256"] for r in dst["artifacts"][d]["revisions"]]
              for s, d in ids.items()), "artifact ID mapping")
    total = await verify_artifacts(owner, url, copy_slug, arts, ids)
    by_title = {o["title"]: o for o in snaps[1]["objects"]["objects"]}
    c_report, c_finding = by_title["Tide gauge review"]["object_id"], by_title["G-7 drift is 4 mm per month"]["object_id"]
    ref = (await owner("GET", f"/projects/{copy_slug}/objects/{c_finding}"))["references"][0]
    cited = await owner("GET", f"/projects/{copy_slug}/objects/{c_report}?revision=1")
    check((ref["object_id"], ref["cited_revision"], ref["section"], ref["current_revision"]) == (c_report, 1, "Findings", 2)
          and cited["body"] == R1, f"copy reference {ref}")
    record("import", project=copy_slug, project_id_differs=copy["id"] != src["manifest"]["project"]["id"],
           objects=len(by_title), artifact_revisions_verified=len(arts), artifact_bytes=total,
           provenance_clients=[{"name": c["name"], "revoked": True} for c in provenance],
           reference={"cited_revision": 1, "current_revision": 2, "section": "Findings", "points_to_copy": True})

    # Client B reaches the copy like any other project.
    b = await B.open(url, b_token)
    try:
        slugs = [p["slug"] for p in (await ok(b, "execute", {"name": "projects.list"}))["projects"]]
        found = await ok(b, "search", {"project": copy_slug, "query": "G-7"})
    finally:
        await b.close()
    check(sorted(slugs) == sorted([PROJECT, copy_slug]), f"B projects after import {slugs}")
    check(found["results"], "B searches the copy")
    record("import", client="B", projects=slugs, copy_results=len(found["results"]))
    await owner.http.aclose()


async def main():
    started = time.monotonic()
    for writer, reader in ((PyClient, TsClient), (TsClient, PyClient)):
        await trial(writer, reader)
    record("done", seconds=round(time.monotonic() - started, 1))


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except AssertionError as err:
        record("FAILED", error=str(err))
        sys.exit(1)
