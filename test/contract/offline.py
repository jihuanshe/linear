"""Public CLI contracts and actual HTTP faults, not a mocked Linear backend."""

from __future__ import annotations

import json
import subprocess
import threading
import time
from collections.abc import Callable
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from gateway import LinearGateway, operation_kind
from harness import (
    Case,
    ProtocolServer,
    Reply,
    Result,
    Scenario,
    connection,
    equal,
    request_body,
    require,
)

QUERY = "query Probe { viewer { id } }"
MUTATION = 'mutation Probe { issueDelete(id: "disposable-protocol-probe") { success } }'
PAGES = "query Pages($after: String) { picked: teams(first: 1, after: $after) { nodes { id } pageInfo { hasNextPage endCursor } } }"
REVERSE_PAGES = "query ReversePages($before: String) { picked: teams(last: 1, before: $before) { nodes { id } pageInfo { hasPreviousPage startCursor } } }"
RATE = {"errors": [{"message": "Slow down", "extensions": {"code": "RATELIMITED"}}]}


def cases(*, include_slow: bool = False) -> list[Case]:
    result: list[Case] = []

    def add(
        name: str, commands: tuple[str, ...], check: Callable[[Scenario], None]
    ) -> None:
        boundary = {
            "navigation": "offline-discovery",
            "validation": "offline-validation",
            "packaging": "offline-packaging",
            "local": "offline-local",
        }.get(name.split(".")[0], "offline-protocol")
        result.append(Case(name, commands, check, boundary=boundary))

    def discovery(s: Scenario) -> None:
        version = s.run("version", "--json").document()
        equal(version["distribution"], "jihuanshe/linear")
        equal(version["contract"], 2)
        require(
            isinstance(version["version"], str) and version["version"],
            "missing build version",
        )
        root = s.run("usage", "--json").document()
        equal(root["command"]["path"], "linear")
        require(root["subcommands"], "empty command discovery")
        pending = [root]
        visited: set[str] = set()
        while pending:
            doc = pending.pop()
            path = doc["command"]["path"]
            require(path not in visited, "cycle in command discovery")
            visited.add(path)
            require(doc["subcommands"], f"missing domain navigation: {path}")
            for command in doc["subcommands"]:
                for field in ("path", "writes", "interactive", "outputModes"):
                    require(field in command, f"discovery missing {field}")
                public_path = command["path"].removeprefix("linear ")
                if command["hasSubcommands"]:
                    if "json" in command["outputModes"]:
                        pending.append(
                            s.run("usage", *public_path.split(), "--json").document()
                        )
                    else:
                        s.discovery_gaps.append(public_path)
                else:
                    s.discovered_commands.append(public_path)

    add(
        "navigation.machine-discovery",
        (
            "version",
            "usage",
            "issue",
            "favorite",
            "project",
            "document",
            "issue comment",
        ),
        discovery,
    )

    def default_navigation(s: Scenario) -> None:
        for path in (
            (),
            ("auth",),
            ("team",),
            ("issue",),
            ("favorite",),
            ("project",),
            ("initiative",),
            ("document",),
            ("schema",),
            ("issue", "comment"),
        ):
            doc = s.run(*path, "-j").document()
            equal(doc["command"]["path"], " ".join(("linear", *path)))
            require(
                doc["subcommands"],
                "default domain JSON did not return command discovery",
            )

    add("navigation.default-domain-json", ("usage",), default_navigation)

    def packaged(s: Scenario) -> None:
        listed = s.run("guide", "--list")
        equal(listed.code, 0)
        require(listed.stdout.strip(), "empty guide --list output")
        guides = s.run("guide", "--json").array()
        require(guides, "missing bundled guides")
        names = {guide["name"] for guide in guides}
        require("doctor" not in names, "removed doctor guide still bundled")
        require(
            "issue-delivery" not in names, "removed issue-delivery guide still bundled"
        )
        for guide in guides:
            doc = s.run("guide", guide["name"], "--json").document()
            equal(doc["name"], guide["name"])
            require(doc["body"].strip(), "empty embedded guide")

    add("packaging.embedded-guides", ("guide",), packaged)

    def help_and_errors(s: Scenario) -> None:
        for args in (("--help",), ("issue", "update", "--help")):
            r = s.run(*args)
            equal(r.code, 0)
            require("Usage:" in r.stdout, "help missing usage")
            equal(r.stderr, "")
        for args in (("--unknown-contract-option",), ("unknown-contract-command",)):
            r = s.run(*args)
            require(r.code != 0, "unknown input accepted")
            equal(r.stdout, "")
            require(r.stderr.strip(), "missing usage diagnostic")

    add("navigation.streams-and-exits", ("help", "issue update"), help_and_errors)

    def chunked_request(s: Scenario) -> None:
        def check(server: ProtocolServer) -> None:
            with LinearGateway(upstream=server.endpoint, chunked=True) as gateway:
                doc = s.run("api", QUERY, endpoint=gateway.endpoint).document()
                equal(doc, {"data": {"viewer": {"id": "probe"}}})
            server.count(1)
            equal(server.requests[0]["transferEncoding"], "chunked")

        s.protocol([Reply()], check)

    add("transport.chunked-request-framing", ("api",), chunked_request)

    def guarded_batch(s: Scenario) -> None:
        def check(server: ProtocolServer) -> None:
            with LinearGateway(upstream=server.endpoint) as gateway:
                gateway.enable_mutations()
                doc = 'mutation Batch { a: issueDelete(id: "a") { success } b: issueDelete(id: "b") { success } }'
                with gateway.command(may_write=True) as endpoint:
                    failed = s.run("api", doc, "--unprotected", endpoint=endpoint)
                require(failed.code != 0, "live safety guard accepted a mutation batch")
                equal(len(gateway.requests), 1)
                equal(gateway.requests[0]["forwarded"], False)
                require(
                    gateway.requests[0].get("rejected"),
                    "missing safety refusal evidence",
                )
                require(
                    "one root mutation field" in gateway.requests[0]["rejected"],
                    "wrong batch refusal",
                )
            server.count(0)

        s.protocol([], check)

    add("transport.live-batch-guard-before-forwarding", ("api",), guarded_batch)

    def batch_flush_before_next_dispatch(s: Scenario) -> None:
        """Multi-ID batch writes must flush each NDJSON receipt before sending the next mutation."""
        first_line_seen = threading.Event()
        flushed_before_second: list[bool] = []
        mutation_count = 0
        lock = threading.Lock()
        issues = {
            "ENG-1": {
                "id": "00000000-0000-4000-8000-000000000001",
                "identifier": "ENG-1",
                "title": "old-1",
                "priority": 0,
                "archivedAt": None,
                "trashed": None,
                "updatedAt": "2026-01-01T00:00:00.000Z",
                "team": {"id": "0c000000-0000-4000-8000-000000000001", "key": "ENG"},
                "state": {
                    "id": "0d000000-0000-4000-8000-000000000001",
                    "name": "Backlog",
                    "type": "backlog",
                },
                "labels": {
                    "nodes": [],
                    "pageInfo": {"hasNextPage": False, "endCursor": None},
                },
            },
            "ENG-2": {
                "id": "00000000-0000-4000-8000-000000000002",
                "identifier": "ENG-2",
                "title": "old-2",
                "priority": 0,
                "archivedAt": None,
                "trashed": None,
                "updatedAt": "2026-01-01T00:00:00.000Z",
                "team": {"id": "0c000000-0000-4000-8000-000000000001", "key": "ENG"},
                "state": {
                    "id": "0d000000-0000-4000-8000-000000000001",
                    "name": "Backlog",
                    "type": "backlog",
                },
                "labels": {
                    "nodes": [],
                    "pageInfo": {"hasNextPage": False, "endCursor": None},
                },
            },
        }
        by_id = {v["id"]: v for v in issues.values()}
        org = {
            "id": "0a000000-0000-4000-8000-000000000001",
            "name": "Kadoraba",
            "urlKey": "kadoraba",
        }

        class BatchHandler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *_args: object) -> None:
                pass

            def do_POST(self) -> None:
                nonlocal mutation_count
                body = json.loads(request_body(self))
                variables = body.get("variables") or {}
                kind = operation_kind(body)
                if kind == "mutation":
                    with lock:
                        mutation_count += 1
                        seq = mutation_count
                    if seq == 2:
                        flushed_before_second.append(first_line_seen.wait(0.5))
                    target_id = str(variables.get("id", ""))
                    rec = issues.get(target_id) or by_id.get(target_id)
                    if rec is not None:
                        inp = variables.get("input") or {}
                        if "priority" in inp:
                            rec["priority"] = inp["priority"]
                    resp = {
                        "data": {
                            "issueUpdate": {
                                "success": True,
                                "issue": rec,
                            }
                        }
                    }
                else:
                    target_id = str(variables.get("id", ""))
                    rec = issues.get(target_id) or by_id.get(target_id)
                    resp = {"data": {"organization": org, "issue": rec}}
                payload = json.dumps(resp).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

        server = ThreadingHTTPServer(("127.0.0.1", 0), BatchHandler)
        server.daemon_threads = True
        thread = threading.Thread(
            target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True
        )
        thread.start()
        endpoint = f"http://127.0.0.1:{server.server_port}/graphql"
        args = [
            "issue",
            "update",
            "ENG-1",
            "ENG-2",
            "--priority",
            "high",
            "--jsonl",
        ]
        lines: list[str] = []
        stderr_chunks: list[str] = []
        start = time.monotonic()
        try:
            proc = subprocess.Popen(
                [str(s.binary), *args],
                cwd=s.cwd,
                env=s.env
                | {
                    "LINEAR_API_KEY": "offline-contract-key",
                    "LINEAR_GRAPHQL_ENDPOINT": endpoint,
                },
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                bufsize=1,
            )

            def read_stdout() -> None:
                assert proc.stdout is not None
                for raw_line in proc.stdout:
                    lines.append(raw_line)
                    if len(lines) == 1:
                        first_line_seen.set()

            def read_stderr() -> None:
                assert proc.stderr is not None
                stderr_chunks.append(proc.stderr.read())

            t_out = threading.Thread(target=read_stdout, daemon=True)
            t_err = threading.Thread(target=read_stderr, daemon=True)
            t_out.start()
            t_err.start()
            try:
                rc = proc.wait(timeout=15)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                raise AssertionError("batch update timed out") from None
            t_out.join(timeout=2)
            t_err.join(timeout=2)
            s.results.append(
                Result(
                    args,
                    rc,
                    "".join(lines),
                    "".join(stderr_chunks),
                    time.monotonic() - start,
                )
            )
            equal(rc, 0)
            equal(mutation_count, 2)
            equal(len(lines), 2)
            receipts = [json.loads(line) for line in lines]
            equal([r.get("status") for r in receipts], ["completed", "completed"])
            require(
                bool(flushed_before_second) and flushed_before_second[0],
                "first NDJSON batch receipt was not flushed before next mutation dispatch",
            )
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

    add(
        "batch.flush-receipt-before-next-dispatch",
        ("issue update",),
        batch_flush_before_next_dispatch,
    )

    invalid = [
        ("mutation-guard", ["api", MUTATION]),
        ("query-unprotected", ["api", QUERY, "--unprotected"]),
        ("subscription", ["api", "subscription Probe { viewer { id } }"]),
        ("missing-document", ["api"]),
        ("empty-document", ["api", ""]),
        ("bad-graphql", ["api", "query {"]),
        (
            "ambiguous-operation",
            ["api", QUERY + ' mutation Other { issueDelete(id: "x") { success } }'],
        ),
        ("unknown-operation", ["api", QUERY, "--operation-name", "Other"]),
        (
            "duplicate-operation",
            ["api", QUERY + " " + QUERY, "--operation-name", "Probe"],
        ),
        ("invalid-variables", ["api", QUERY, "--vars", "["]),
        ("array-variables", ["api", QUERY, "--vars", "[]"]),
        ("null-variables", ["api", QUERY, "--vars", "null"]),
        ("scalar-variables", ["api", QUERY, "--vars", "5"]),
        ("empty-variables", ["api", QUERY, "--vars", ""]),
        ("stdin-mutex-api", ["api", "-", "--vars", "-"]),
        (
            "stdin-mutex-issue",
            [
                "issue",
                "update",
                "ENG-1",
                "--body-file",
                "-",
                "--base-file",
                "-",
                "--json",
            ],
        ),
        ("mutation-pagination", ["api", MUTATION, "--unprotected", "--paginate"]),
        ("missing-after-definition", ["api", QUERY, "--paginate"]),
        ("required-after", ["api", PAGES.replace("String)", "String!)"), "--paginate"]),
        ("unsupported-json-before-write", ["auth", "key", "--json"]),
        (
            "issue-missing-basis",
            ["issue", "update", "ENG-1", "--body", "new", "--json"],
        ),
        (
            "issue-if-match-and-unprotected",
            [
                "issue",
                "update",
                "ENG-1",
                "--body",
                "new",
                "--if-match",
                "description=v2:abc",
                "--unprotected",
                "--json",
            ],
        ),
        (
            "issue-replace-unpaired",
            ["issue", "update", "ENG-1", "--replace-old", "a", "--json"],
        ),
        (
            "issue-yes-on-non-delete",
            ["issue", "update", "ENG-1", "--title", "x", "--yes", "--json"],
        ),
        (
            "issue-limit-zero",
            ["issue", "list", "--limit", "0", "--json"],
        ),
        (
            "issue-label-conflict",
            [
                "issue",
                "update",
                "ENG-1",
                "--label",
                "A",
                "--add-label",
                "B",
                "--unprotected",
                "--json",
            ],
        ),
        (
            "issue-priority-range",
            [
                "issue",
                "create",
                "--team",
                "ENG",
                "--title",
                "x",
                "--priority",
                "5",
                "--json",
            ],
        ),
        (
            "document-parent-conflict",
            [
                "document",
                "create",
                "--title",
                "x",
                "--project",
                "p",
                "--issue",
                "i",
                "--json",
            ],
        ),
    ]
    for name, args in invalid:

        def reject(s: Scenario, args: list[str] = args) -> None:
            s.file("variables.json", {})

            def check(server: ProtocolServer) -> None:
                r = s.run(*args, endpoint=server.endpoint)
                doc = r.write(effect="none", success=False)
                require(doc.get("error"), "missing machine error")
                server.count(0)

            s.protocol([], check)

        add(
            "validation." + name,
            (" ".join(args[:2]) if args[0] in ("issue", "document") else args[0],),
            reject,
        )

    def api_input(s: Scenario) -> None:
        variables = {
            "id": "中文/emoji 🧪",
            "empty": "",
            "boolean": False,
            "nested": {"list": [0, None]},
        }
        document = "query Probe($id: String!) { viewer { id } }"
        path = s.file("variables.json", variables)

        def check(server: ProtocolServer) -> None:
            equal(
                s.run(
                    "api",
                    "-",
                    "--vars",
                    f"@{path}",
                    stdin=document,
                    endpoint=server.endpoint,
                ).document(),
                {"data": {"viewer": {"id": "probe"}}},
            )
            equal(
                s.run(
                    "api",
                    document,
                    "--vars",
                    json.dumps(variables),
                    endpoint=server.endpoint,
                ).document(),
                {"data": {"viewer": {"id": "probe"}}},
            )
            equal(
                s.run(
                    "api",
                    document,
                    "--vars",
                    "-",
                    stdin=json.dumps(variables),
                    endpoint=server.endpoint,
                ).document(),
                {"data": {"viewer": {"id": "probe"}}},
            )
            server.count(3)
            for request in server.requests:
                equal(request["body"].get("variables"), variables)
                equal(request["body"]["query"], document)

        s.protocol([Reply(), Reply(), Reply()], check)

    add("api.stdin-and-variable-roundtrip", ("api",), api_input)

    def rate_limit_redacts_identifier(s: Scenario) -> None:
        reply = {
            "data": {
                "rateLimitStatus": {
                    "identifier": "offline-contract-key",
                    "kind": "api",
                    "limits": [
                        {
                            "type": "requests",
                            "allowedAmount": 5000,
                            "remainingAmount": 4999,
                            "requestedAmount": 1,
                            "period": 3600000,
                            "reset": 1796703600000,
                        }
                    ],
                }
            }
        }

        def check(server: ProtocolServer) -> None:
            r = s.run("rate-limit", "--json", endpoint=server.endpoint)
            doc = r.document()
            require("identifier" not in doc, "rate-limit exposed identifier field")
            require(
                "offline-contract-key" not in r.stdout
                and "offline-contract-key" not in r.stderr,
                "rate-limit leaked credential identifier",
            )
            equal(doc["kind"], "api")
            server.count(1)

        s.protocol([Reply(reply)], check)

    add(
        "rate-limit.redact-identifier",
        ("rate-limit",),
        rate_limit_redacts_identifier,
    )

    for status in (429, 502, 503, 504):

        def retries(s: Scenario, status: int = status) -> None:
            def check(server: ProtocolServer) -> None:
                equal(
                    s.run("api", QUERY, endpoint=server.endpoint).document(),
                    {"data": {"viewer": {"id": "probe"}}},
                )
                server.count(3)
                for request in server.requests:
                    equal(request["body"]["query"], QUERY)
                    equal(request["body"].get("variables") or {}, {})
                    equal(operation_kind(request["body"]), "query")

            s.protocol(
                [
                    Reply("gateway overloaded", status),
                    Reply("gateway overloaded", status),
                    Reply(),
                ],
                check,
            )

        add(f"transport.query-retry-{status}", ("api",), retries)

    for status in (200, 400):

        def graphql_rate(s: Scenario, status: int = status) -> None:
            def check(server: ProtocolServer) -> None:
                s.run("api", QUERY, endpoint=server.endpoint).document()
                server.count(2)

            s.protocol([Reply(RATE, status), Reply()], check)

        add(f"transport.graphql-rate-limit-{status}", ("api",), graphql_rate)

    def exhausted(s: Scenario) -> None:
        def check(server: ProtocolServer) -> None:
            equal(
                s.run("api", QUERY, endpoint=server.endpoint).document(success=False),
                RATE,
            )
            server.count(3)

        s.protocol([Reply(RATE, 429)] * 3, check)

    add("transport.query-attempt-budget", ("api",), exhausted)

    preserved = [
        ("partial-data", {"data": {"viewer": {"id": "keep-me"}}, **RATE}, 503),
        (
            "unauthenticated",
            {
                "errors": [
                    {
                        "message": "Unauthenticated",
                        "extensions": {"code": "AUTHENTICATION_ERROR"},
                    }
                ]
            },
            429,
        ),
        (
            "validation-error",
            {
                "errors": [
                    {
                        "message": "Bad input",
                        "extensions": {"code": "GRAPHQL_VALIDATION_FAILED"},
                    }
                ]
            },
            502,
        ),
        (
            "mixed-errors",
            {"errors": RATE["errors"] + [{"message": "different failure"}]},
            504,
        ),
    ]
    for name, envelope, status in preserved:

        def unchanged(
            s: Scenario, envelope: dict = envelope, status: int = status
        ) -> None:
            def check(server: ProtocolServer) -> None:
                equal(
                    s.run("api", QUERY, endpoint=server.endpoint).document(
                        success=False
                    ),
                    envelope,
                )
                server.count(1)

            s.protocol([Reply(envelope, status)], check)

        add("transport.preserve-" + name, ("api",), unchanged)

    for status in (307, 308):

        def no_redirect_replay(s: Scenario, status: int = status) -> None:
            def check(server: ProtocolServer) -> None:
                server.replies[0] = Reply("", status, {"Location": server.endpoint})
                r = s.run("api", MUTATION, "--unprotected", endpoint=server.endpoint)
                require(r.code != 0, f"HTTP {status} redirect succeeded unexpectedly")
                server.count(1)

            s.protocol([Reply("", status)], check)

        add(
            f"transport.mutation-no-redirect-replay-{status}",
            ("api",),
            no_redirect_replay,
        )

    for status in (429, 503):

        def mutation_once(s: Scenario, status: int = status) -> None:
            def check(server: ProtocolServer) -> None:
                equal(
                    s.run(
                        "api", MUTATION, "--unprotected", endpoint=server.endpoint
                    ).document(success=False),
                    RATE,
                )
                server.count(1)

            s.protocol([Reply(RATE, status)], check)

        add(f"transport.mutation-never-retried-{status}", ("api",), mutation_once)

    for name, reply in (
        ("disconnect", Reply(disconnect=True)),
        ("invalid-json", Reply("<html>upstream failed</html>")),
        ("invalid-envelope", Reply({"unexpected": True})),
    ):

        def unknown(s: Scenario, reply: Reply = reply) -> None:
            def check(server: ProtocolServer) -> None:
                s.run("api", MUTATION, "--unprotected", endpoint=server.endpoint).write(
                    effect="unknown", success=False
                )
                server.count(1)

            s.protocol([reply], check)

        add("transport.mutation-unknown-" + name, ("api",), unknown)

    def operation_selection(s: Scenario) -> None:
        doc = QUERY + " " + MUTATION.replace("Probe", "Write")

        def check(server: ProtocolServer) -> None:
            s.run(
                "api", doc, "--operation-name", "Probe", endpoint=server.endpoint
            ).document()
            server.count(2)
            equal(server.requests[0]["body"]["operationName"], "Probe")

        s.protocol([Reply(RATE, 429), Reply()], check)

    add("transport.selected-query-can-retry", ("api",), operation_selection)

    def selected_mutation(s: Scenario) -> None:
        doc = QUERY + " " + MUTATION.replace("Probe", "Write")

        def check(server: ProtocolServer) -> None:
            s.run(
                "api",
                doc,
                "--operation-name",
                "Write",
                "--unprotected",
                endpoint=server.endpoint,
            ).document(success=False)
            server.count(1)
            equal(server.requests[0]["body"]["operationName"], "Write")

        s.protocol([Reply(RATE, 503)], check)

    add("transport.selected-mutation-cannot-retry", ("api",), selected_mutation)

    def document_formats(s: Scenario) -> None:
        documents = [
            ("{ viewer { id } }", "query"),
            (
                "fragment mutation on User { id } query Read { viewer { ...mutation } }",
                "query",
            ),
            ('mutation{ issueDelete(id: "x") { success } }', "mutation"),
            (
                'mutation\nmutation { issueDelete(id: "query { fake }") { success } }',
                "mutation",
            ),
            (
                'fragment Fields on User { id } mutation Write { issueDelete(id: "x") { success } }',
                "mutation",
            ),
            ("# mutation Fake { ignored }\nquery Read { viewer { id } }", "query"),
        ]

        def check(server: ProtocolServer) -> None:
            for document, kind in documents:
                args = ("--unprotected",) if kind == "mutation" else ()
                s.run("api", document, *args, endpoint=server.endpoint).document()
                equal(operation_kind(server.requests[-1]["body"]), kind)
            server.count(len(documents))

        s.protocol([Reply() for _ in documents], check)

    add("transport.operation-document-formats", ("api",), document_formats)

    def retry_after(s: Scenario) -> None:
        def check(server: ProtocolServer) -> None:
            s.run("api", QUERY, endpoint=server.endpoint).document()
            server.count(2)
            require(
                server.requests[1]["at"] - server.requests[0]["at"] >= 0.95,
                "Retry-After was shortened",
            )

        s.protocol([Reply(RATE, 429, {"Retry-After": "1"}), Reply()], check)

    add("transport.retry-after-respected", ("api",), retry_after)

    def long_retry_after(s: Scenario) -> None:
        def check(server: ProtocolServer) -> None:
            r = s.run("api", QUERY, endpoint=server.endpoint)
            equal(r.document(success=False), RATE)
            server.count(1)
            require(r.seconds < 10, "waited past the request budget")

        s.protocol([Reply(RATE, 429, {"Retry-After": "120"})], check)

    add("transport.retry-after-exceeds-budget", ("api",), long_retry_after)

    receipts = [
        ("missing-payload", {"data": {}}, "unknown"),
        ("null-payload", {"data": {"documentCreate": None}}, "unknown"),
        ("unconfirmed", {"data": {"documentCreate": {"success": False}}}, "unknown"),
        (
            "missing-identity",
            {
                "data": {
                    "documentCreate": {
                        "success": True,
                        "document": {"title": "probe"},
                    }
                }
            },
            "applied",
        ),
        (
            "null-identity",
            {"data": {"documentCreate": {"success": True, "document": None}}},
            "applied",
        ),
        (
            "partial-confirmation",
            {
                "data": {
                    "documentCreate": {
                        "success": True,
                        "document": {"id": "00000000-0000-4000-8000-000000000001"},
                    }
                },
                "errors": [
                    {
                        "message": "receipt field unavailable",
                        "path": ["documentCreate", "document", "title"],
                    }
                ],
            },
            "applied",
        ),
    ]
    for name, envelope, effect in receipts:

        def receipt(
            s: Scenario, envelope: dict = envelope, effect: str = effect
        ) -> None:
            def check(server: ProtocolServer) -> None:
                doc = s.run(
                    "document",
                    "create",
                    "--title",
                    "probe",
                    "--json",
                    endpoint=server.endpoint,
                ).write(effect=effect, success=False)
                require(doc.get("error"), "missing receipt diagnostic")
                server.count(1)
                equal(operation_kind(server.requests[0]["body"]), "mutation")

            s.protocol([Reply(envelope)], check)

        add("receipts." + name, ("document create",), receipt)

    if include_slow:
        for kind, document, effect in (
            ("query", QUERY, "none"),
            ("mutation", MUTATION, "unknown"),
        ):

            def body_deadline(
                s: Scenario,
                document: str = document,
                effect: str = effect,
                kind: str = kind,
            ) -> None:
                def check(server: ProtocolServer) -> None:
                    args = ("--unprotected",) if kind == "mutation" else ()
                    r = s.run(
                        "api", document, *args, endpoint=server.endpoint, timeout=70
                    )
                    r.write(effect=effect, success=False)
                    server.count(1)
                    require(
                        r.seconds < 65, "body consumption exceeded the request deadline"
                    )

                s.protocol([Reply(body_delay=66)], check)

            add("transport.deadline-" + kind + "-body", ("api",), body_deadline)

    first = {
        "data": {"picked": connection([{"id": "one"}], after="cursor-1", more=True)},
        "extensions": {"trace": "keep"},
    }
    second = {
        "data": {"picked": connection([{"id": "two"}], after="cursor-2", more=True)}
    }
    third = {"data": {"picked": connection([{"id": "three"}], after="cursor-3")}}

    def pagination(s: Scenario) -> None:
        def check(server: ProtocolServer) -> None:
            doc = s.run("api", PAGES, "--paginate", endpoint=server.endpoint).document()
            equal(
                doc,
                {
                    "data": {
                        "picked": connection(
                            [{"id": "one"}, {"id": "two"}, {"id": "three"}],
                            after="cursor-3",
                        )
                    },
                    "extensions": {"trace": "keep"},
                },
            )
            server.count(3)
            equal(
                [r["body"]["variables"]["after"] for r in server.requests],
                [None, "cursor-1", "cursor-2"],
            )

        s.protocol([Reply(first), Reply(second), Reply(third)], check)

    add("pagination.all-pages-and-api-shape", ("api",), pagination)

    def resume_and_reverse_pagination(s: Scenario) -> None:
        def check_resume(server: ProtocolServer) -> None:
            doc = s.run(
                "api",
                PAGES,
                "--paginate",
                "--vars",
                '{"after":"cursor-1"}',
                endpoint=server.endpoint,
            ).document()
            equal(
                doc["data"]["picked"]["nodes"],
                [{"id": "two"}, {"id": "three"}],
            )
            equal(
                [r["body"]["variables"]["after"] for r in server.requests],
                ["cursor-1", "cursor-2"],
            )

        s.protocol([Reply(second), Reply(third)], check_resume)

        rev_first = {
            "data": {
                "picked": {
                    "nodes": [{"id": "two"}],
                    "pageInfo": {
                        "hasPreviousPage": True,
                        "startCursor": "cursor-2",
                    },
                }
            }
        }
        rev_second = {
            "data": {
                "picked": {
                    "nodes": [{"id": "one"}],
                    "pageInfo": {
                        "hasPreviousPage": False,
                        "startCursor": "cursor-1",
                    },
                }
            }
        }

        def check_reverse(server: ProtocolServer) -> None:
            doc = s.run(
                "api", REVERSE_PAGES, "--paginate", endpoint=server.endpoint
            ).document()
            equal(
                doc["data"]["picked"]["nodes"],
                [{"id": "two"}, {"id": "one"}],
            )
            equal(
                [r["body"]["variables"]["before"] for r in server.requests],
                [None, "cursor-2"],
            )

        s.protocol([Reply(rev_first), Reply(rev_second)], check_reverse)

    add(
        "pagination.reverse-and-resume-after",
        ("api",),
        resume_and_reverse_pagination,
    )

    def truncation(s: Scenario) -> None:
        def check(server: ProtocolServer) -> None:
            r = s.run("api", PAGES, endpoint=server.endpoint)
            equal(r.document(), first)
            require(
                "picked" in r.stderr and "more pages" in r.stderr, "silent truncation"
            )
            server.count(1)

        s.protocol([Reply(first)], check)

    add("pagination.truncation-only-on-stderr", ("api",), truncation)

    bad_pages = [
        ("repeated-cursor", [first, first], 2),
        (
            "empty-next-cursor",
            [{"data": {"picked": connection([], after="", more=True)}}],
            1,
        ),
        ("missing-page-info", [{"data": {"picked": {"nodes": []}}}], 1),
        (
            "nodes-not-array",
            [{"data": {"picked": {"nodes": {}, "pageInfo": {"hasNextPage": False}}}}],
            1,
        ),
        (
            "later-page-errors",
            [
                first,
                {
                    "data": {"picked": connection([])},
                    "errors": [{"message": "page two failed"}],
                },
            ],
            2,
        ),
    ]
    for name, pages, count in bad_pages:

        def incomplete(
            s: Scenario, pages: list[dict] = pages, count: int = count
        ) -> None:
            def check(server: ProtocolServer) -> None:
                r = s.run("api", PAGES, "--paginate", endpoint=server.endpoint)
                require(r.code != 0, "incomplete pagination reported success")
                r.document(success=False)
                server.count(count)

            s.protocol([Reply(page) for page in pages], check)

        add("pagination.reject-" + name, ("api",), incomplete)

    return result
