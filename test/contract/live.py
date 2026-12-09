"""Disposable real-API workflows for v2 (contract: 2), independently verified via read-only HTTP."""

from __future__ import annotations

import getpass
import json
import os
import time
import uuid
from collections.abc import Callable
from dataclasses import asdict
from pathlib import Path
from typing import TypeVar
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from gateway import LinearGateway, mutations, operation_kind, single_mutation_root
from harness import Scenario, equal, require

ENDPOINT = "https://api.linear.app/graphql"
T = TypeVar("T")
READ_FIELDS = {
    "issue": "id identifier title description priority estimate dueDate trashed parent { id } project { id } assignee { id } labels { nodes { id name } pageInfo { hasNextPage endCursor } } comments { nodes { id body } pageInfo { hasNextPage endCursor } } relations { nodes { id type relatedIssue { id } } pageInfo { hasNextPage endCursor } }",
    "comment": "id body issue { id } parent { id } resolvedAt",
    "project": "id name description content archivedAt trashed teams { nodes { id } pageInfo { hasNextPage endCursor } }",
    "document": "id title content trashed project { id } initiative { id } issue { id }",
    "favorite": "id issue { id }",
    "issueRelation": "id issue { id } relatedIssue { id }",
    "initiative": "id name description content archivedAt trashed projects { nodes { id } pageInfo { hasNextPage endCursor } }",
    "issueLabel": "id name description color team { id }",
}
ENTITY_NAMES = {
    "issue": "Issue",
    "comment": "Comment",
    "project": "Project",
    "document": "Document",
    "favorite": "Favorite",
    "issueRelation": "IssueRelation",
    "initiative": "Initiative",
    "issueLabel": "IssueLabel",
}
CREATIONS = {
    "issueCreate": ("issue", "issue"),
    "commentCreate": ("comment", "comment"),
    "projectCreate": ("project", "project"),
    "issueLabelCreate": ("label", "issueLabel"),
    "documentCreate": ("document", "document"),
    "favoriteCreate": ("favorite", "favorite"),
    "issueRelationCreate": ("relation", "issueRelation"),
    "initiativeCreate": ("initiative", "initiative"),
}
API_DELETIONS = {
    "project": "mutation DeleteProject($id: String!) { projectDelete(id: $id) { success } }",
    "document": "mutation DeleteDocument($id: String!) { documentDelete(id: $id) { success } }",
    "favorite": "mutation DeleteFavorite($id: String!) { favoriteDelete(id: $id) { success } }",
    "relation": "mutation DeleteRelation($id: String!) { issueRelationDelete(id: $id) { success } }",
    "initiative": "mutation DeleteInitiative($id: String!) { initiativeDelete(id: $id) { success } }",
    "label": "mutation DeleteLabel($id: String!) { issueLabelDelete(id: $id) { success } }",
}


def wait_for_visible_state(
    check: Callable[[], bool], message: str, *, consecutive: int = 1
) -> None:
    streak = 0
    max_attempts = 5 + (consecutive - 1) * 3
    for attempt in range(max_attempts):
        if check():
            streak += 1
            if streak >= consecutive:
                return
        else:
            streak = 0
        if attempt < max_attempts - 1:
            time.sleep(0.5)
    raise AssertionError(message)


class LiveRun:
    def __init__(
        self,
        binary: Path,
        key: str,
        progress: Path | None = None,
        *,
        oracle_endpoint: str = ENDPOINT,
    ):
        self.scenario = Scenario(binary, key=key)
        self.key = key
        self.prefix = "cli-contract-" + uuid.uuid4().hex[:12]
        self.steps: list[dict] = []
        self.oracle_reads: list[dict] = []
        self.resources: list[dict] = []
        self.cleanup_results: list[dict] = []
        self.workspace: dict = {}
        self.requests: list[dict] = []
        self.progress = progress
        self.intents: list[dict] = []
        self.file_evidence: dict = {}
        self.catalog_user_ids: set[str] = set()
        self.oracle_endpoint = oracle_endpoint

    def save_progress(self) -> None:
        if self.progress is None:
            return
        self.progress.parent.mkdir(parents=True, exist_ok=True)
        temporary = self.progress.with_name(
            self.progress.name + "." + uuid.uuid4().hex + ".tmp"
        )
        temporary.write_text(
            json.dumps(
                {
                    "prefix": self.prefix,
                    "workspace": self.workspace,
                    "steps": self.steps,
                    "resources": self.resources,
                    "cleanup": self.cleanup_results,
                    "intents": self.intents,
                },
                indent=2,
                ensure_ascii=False,
            )
            + "\n",
            encoding="utf-8",
        )
        temporary.replace(self.progress)

    def reconcile_creations(self, start: int) -> None:
        """Retain every known create receipt, including duplicates rejected by an oracle."""
        for index, request in enumerate(self.requests[start:], start):
            if (
                not request.get("forwarded")
                or operation_kind(request["body"]) != "mutation"
            ):
                continue
            alias, field = single_mutation_root(request["body"])
            if field not in CREATIONS:
                continue
            domain, kind = CREATIONS[field]
            data = request.get("response", {}).get("data")
            payload = data.get(alias) if isinstance(data, dict) else None
            entity = payload.get(kind) if isinstance(payload, dict) else None
            if (
                isinstance(entity, dict)
                and isinstance(entity.get("id"), str)
                and entity["id"]
            ):
                if not any(
                    resource["kind"] == kind and resource["id"] == entity["id"]
                    for resource in self.resources
                ):
                    self.resources.append(
                        {
                            "domain": domain,
                            "kind": kind,
                            "id": entity["id"],
                            "name": self.prefix,
                            "requestIndex": index,
                        }
                    )
            else:
                self.intents.append(
                    {
                        "domain": domain,
                        "kind": kind,
                        "name": self.prefix,
                        "requestIndex": index,
                        "outcome": "unresolved-creation-receipt",
                    }
                )
        self.save_progress()

    def step(self, name: str, commands: list[str], check: Callable[[], T]) -> T:
        start = time.monotonic()
        before = len(self.requests)
        entry: dict = {
            "name": name,
            "commands": commands,
            "boundary": "live-kadoraba",
            "passed": False,
        }
        self.steps.append(entry)
        self.save_progress()
        try:
            value = check()
            require(
                not any(request.get("rejected") for request in self.requests[before:]),
                "live gateway refused command traffic",
            )
            expected_mutations = {
                "project-fixture-and-include-teams": 1,
                "team-label-fixture": 1,
                "issue-create-resolves-and-preserves-fields": 1,
                "protected-update-and-stdin": 1,
                "replace-old-new-unique-edit": 1,
                "explicit-clears-and-label-removal": 1,
                "issue-parent-identity": 1,
                "batch-issue-update-ndjson": 2,
                "favorite-unified-idempotent": 2,
                "comment-add-with-independent-read": 1,
                "comment-protection-and-list": 1,
                "comment-reply-resolve-and-reopen": 3,
                "relations-identity-idempotence-and-conflict": 2,
                "project-protected-update": 1,
                "document-markdown-and-protection": 2,
                "initiative-protected-update": 2,
            }.get(name, 0)
            equal(mutations(self.requests[before:]), expected_mutations)
            entry["passed"] = True
            return value
        except Exception as error:
            entry["error"] = f"{type(error).__name__}: {error}"
            raise
        finally:
            self.reconcile_creations(before)
            entry["seconds"] = time.monotonic() - start
            entry["requests"] = len(self.requests) - before
            entry["mutations"] = mutations(self.requests[before:])
            self.save_progress()
            print(
                f"{'PASS' if entry['passed'] else 'FAIL'} live.{name} ({entry['seconds']:.2f}s)",
                flush=True,
            )

    def read_query(self, query: str, variables: dict | None = None) -> dict:
        require(
            query.lstrip().startswith("query "), "oracle only permits explicit queries"
        )
        payload = {"query": query, "variables": variables or {}}
        request = Request(
            self.oracle_endpoint,
            data=json.dumps(payload).encode(),
            headers={
                "Content-Type": "application/json",
                "Authorization": self.key,
            },
            method="POST",
        )
        try:
            with urlopen(request, timeout=20) as response:
                data = json.load(response)
        except HTTPError as error:
            data = json.loads(error.read())
        self.oracle_reads.append({"request": payload, "response": data})
        require(isinstance(data, dict), "oracle received a non-object response")
        return data

    def read(self, kind: str, object_id: str) -> dict | None:
        data = self.read_query(
            f"query ContractOracle($id: String!) {{ {kind}(id: $id) {{ {READ_FIELDS[kind]} }} }}",
            {"id": object_id},
        )
        if data.get("errors"):
            if all(
                error.get("extensions", {}).get("code") == "INPUT_ERROR"
                and error.get("message") == "Entity not found: " + ENTITY_NAMES[kind]
                and error.get("path") == [kind]
                for error in data["errors"]
            ):
                return None
            raise AssertionError(f"independent read failed: {data['errors']!r}")
        require(kind in data.get("data", {}), f"oracle response omitted {kind}")
        return data["data"][kind]

    def verify(
        self, kind: str, object_id: str, expected: dict, *, consecutive: int = 1
    ) -> dict:
        actual = None
        streak = 0
        max_attempts = 4 + (consecutive - 1) * 3
        for attempt in range(max_attempts):
            actual = self.read(kind, object_id)
            if actual and all(
                actual.get(key) == value for key, value in expected.items()
            ):
                streak += 1
                if streak >= consecutive:
                    return actual
            else:
                streak = 0
            if attempt < max_attempts - 1:
                time.sleep(0.4 * min(attempt + 1, 3))
        raise AssertionError(
            f"{kind} {object_id}: expected {expected!r}, actual {actual!r}"
        )

    def present(self, kind: str, object_id: str) -> dict:
        actual = self.read(kind, object_id)
        if actual is None:
            raise AssertionError(f"{kind} {object_id} unexpectedly disappeared")
        return actual

    def create(self, domain: str, field: str, *args: str, name: str) -> dict:
        """Create via a dedicated v2 `<domain> create --json` command."""
        intent: dict = {
            "domain": domain,
            "kind": field,
            "name": name,
            "outcome": "unknown",
        }
        self.intents.append(intent)
        self.save_progress()
        result = self.scenario.run(
            domain, "create", *args, "--json", timeout=45, may_write=True
        )
        document = result.document(success=result.code == 0)
        data = document.get("data")
        entity = (
            data if isinstance(data, dict) and isinstance(data.get("id"), str) else None
        )
        if entity is not None and entity["id"]:
            self.resources.append(
                {"domain": domain, "kind": field, "id": entity["id"], "name": name}
            )
            intent.update({"id": entity["id"], "outcome": "identity-received"})
            self.save_progress()
        result.write()
        if entity is None or not entity.get("id"):
            raise AssertionError("created resource has no usable identity")
        return entity

    def api_create(
        self,
        domain: str,
        field: str,
        mutation_root: str,
        document: str,
        variables: dict,
        *,
        name: str,
    ) -> dict:
        """Create a disposable fixture whose dedicated `create` command was pruned in v2."""
        intent: dict = {
            "domain": domain,
            "kind": field,
            "name": name,
            "outcome": "unknown",
        }
        self.intents.append(intent)
        self.save_progress()
        result = self.scenario.run(
            "api",
            document,
            "--vars",
            json.dumps(variables),
            "--unprotected",
            timeout=45,
            may_write=True,
        )
        payload = result.document(success=True)["data"][mutation_root]
        require(payload.get("success") is True, f"{mutation_root} was not confirmed")
        entity = payload[field]
        self.resources.append(
            {"domain": domain, "kind": field, "id": entity["id"], "name": name}
        )
        intent.update({"id": entity["id"], "outcome": "identity-received"})
        self.save_progress()
        return entity

    def cleanup(self) -> None:
        for resource in reversed(self.resources):
            entry = dict(resource, passed=False)
            self.cleanup_results.append(entry)
            self.save_progress()
            try:
                current = self.read(resource["kind"], resource["id"])
                if current is None or current.get("trashed") is True:
                    entry.update(
                        {
                            "passed": True,
                            "state": "absent" if current is None else "trashed",
                        }
                    )
                    self.save_progress()
                    continue
                if resource["kind"] in ("comment", "favorite", "issueRelation"):
                    issue_ids = [current["issue"]["id"]]
                    if resource["kind"] == "issueRelation":
                        issue_ids.append(current["relatedIssue"]["id"])
                    owned_issue_ids = {
                        owned["id"]
                        for owned in self.resources
                        if owned["kind"] == "issue"
                    }
                    for issue_id in issue_ids:
                        require(
                            issue_id in owned_issue_ids,
                            "refusing cleanup of an object attached to an unowned issue",
                        )
                        require(
                            self.present("issue", issue_id)["title"].startswith(
                                self.prefix
                            ),
                            "parent issue is outside this run's unique namespace",
                        )
                else:
                    name = current.get("title", current.get("name", ""))
                    require(
                        name.startswith(self.prefix),
                        "refusing cleanup outside this run's unique namespace",
                    )
                domain = resource["domain"]
                if domain in ("issue", "comment"):
                    args = [domain, "delete", resource["id"], "--yes", "--json"]
                    if domain == "comment":
                        args = ["issue", *args]
                    result = self.scenario.run(*args, timeout=45, may_write=True)
                    if result.code == 0:
                        result.write()
                else:
                    self.scenario.run(
                        "api",
                        API_DELETIONS[domain],
                        "--vars",
                        json.dumps({"id": resource["id"]}),
                        "--unprotected",
                        timeout=45,
                        may_write=True,
                    )
                for attempt in range(5):
                    actual = self.read(resource["kind"], resource["id"])
                    deleted = actual is None or actual.get("trashed") is True
                    if deleted:
                        entry["passed"] = True
                        entry["state"] = "absent" if actual is None else "trashed"
                        break
                    if attempt < 4:
                        time.sleep(0.5)
                require(
                    entry["passed"], f"resource remains after cleanup: {resource!r}"
                )
            except Exception as error:  # noqa: BLE001 - cleanup must continue across resources
                entry["error"] = f"{type(error).__name__}: {error}"
            self.save_progress()
            print(
                f"{'PASS' if entry['passed'] else 'FAIL'} cleanup.{resource['domain']} {resource['id']}",
                flush=True,
            )

    def verify_identity(self, gateway: LinearGateway) -> dict:
        s = self.scenario

        def identity() -> dict:
            whoami = s.run("auth", "whoami", "--json", timeout=30).document()
            organization = whoami["organization"]
            require(
                organization.get("name") == "Kadoraba"
                or organization.get("urlKey") == "kadoraba",
                f"refusing live writes in workspace {organization.get('name')!r}",
            )
            independent = self.read_query(
                "query ContractIdentity { organization { id name urlKey } viewer { id } }"
            )
            require(not independent.get("errors"), "independent identity read failed")
            actual = independent["data"]["organization"]
            require(
                actual.get("name") == "Kadoraba" or actual.get("urlKey") == "kadoraba",
                "independent identity is not Kadoraba",
            )
            equal(actual["id"], organization["id"])
            raw_viewer = whoami.get("viewer")
            viewer: dict = raw_viewer if isinstance(raw_viewer, dict) else whoami
            equal(independent["data"]["viewer"]["id"], viewer["id"])
            self.workspace = actual
            return viewer

        viewer = self.step("workspace-identity", ["auth whoami"], identity)
        gateway.enable_mutations()
        return viewer

    def workflow(self, gateway: LinearGateway) -> None:
        s = self.scenario
        viewer = self.verify_identity(gateway)

        def catalog() -> dict:
            rl = s.run("rate-limit", "--json", timeout=30)
            rl_doc = rl.document()
            require("identifier" not in rl_doc, "live rate-limit exposed identifier")
            require(self.key not in rl.stdout, "live rate-limit leaked API key")
            teams = s.run("team", "list", "--all", "--json", timeout=30).document()
            equal(teams["pageInfo"]["hasNextPage"], False)
            require(teams["nodes"], "Kadoraba needs at least one team")
            team = teams["nodes"][0]
            states = s.run("team", "states", team["key"], "--json").document()
            require("pageInfo" in states, "team states missing pageInfo")
            require("team" in states.get("meta", {}), "team states missing meta.team")
            oracle = self.read_query(
                """query ContractCatalog($id: String!) {
                    team(id: $id) {
                        states { nodes { id name type position color description archivedAt } }
                    }
                    users(first: 250) { nodes { id name active } pageInfo { hasNextPage } }
                }""",
                {"id": team["id"]},
            )
            require(not oracle.get("errors"), "catalog oracle failed")
            catalog_data = oracle["data"]
            self.catalog_user_ids = {
                node["id"] for node in catalog_data["users"]["nodes"]
            }
            require(
                len(self.catalog_user_ids) >= 2,
                "Kadoraba needs at least two API-visible users for pagination acceptance",
            )
            equal(
                sorted(states["nodes"], key=lambda item: item["id"]),
                sorted(
                    catalog_data["team"]["states"]["nodes"], key=lambda item: item["id"]
                ),
            )
            users = s.run("user", "list", "--all", "--json").document()
            equal(catalog_data["users"]["pageInfo"]["hasNextPage"], False)
            equal(users["pageInfo"]["hasNextPage"], False)
            equal(
                sorted(
                    (node["id"], node["name"], node["active"])
                    for node in users["nodes"]
                ),
                sorted(
                    (node["id"], node["name"], node["active"])
                    for node in catalog_data["users"]["nodes"]
                    if node["active"]
                ),
            )
            return team

        team = self.step(
            "team-user-catalogs",
            ["rate-limit", "team list", "team states", "user list"],
            catalog,
        )
        body = f"Contract {self.prefix} 中文 🧪\n\nA second paragraph.\n\n```text\n$() `literal`\n```"

        def project_fixture() -> dict:
            project = self.api_create(
                "project",
                "project",
                "projectCreate",
                "mutation CreateProject($input: ProjectCreateInput!) { projectCreate(input: $input) { success project { id name } } }",
                {
                    "input": {
                        "name": self.prefix,
                        "teamIds": [team["id"]],
                        "description": "Disposable executable acceptance",
                        "content": body,
                    }
                },
                name=self.prefix,
            )
            remote = self.verify(
                "project", project["id"], {"name": self.prefix, "content": body}
            )
            displayed = s.run(
                "project", "get", project["id"], "--include", "teams", "--json"
            ).document()
            equal(displayed["data"]["id"], project["id"])
            equal(
                sorted(node["id"] for node in displayed["data"]["teams"]["nodes"]),
                sorted(node["id"] for node in remote["teams"]["nodes"]),
            )
            equal(displayed["data"]["teams"]["pageInfo"]["hasNextPage"], False)
            return project

        project = self.step(
            "project-fixture-and-include-teams",
            ["api", "project get"],
            project_fixture,
        )

        def label_fixture() -> dict:
            label = self.api_create(
                "label",
                "issueLabel",
                "issueLabelCreate",
                "mutation CreateLabel($input: IssueLabelCreateInput!) { issueLabelCreate(input: $input) { success issueLabel { id name } } }",
                {
                    "input": {
                        "teamId": team["id"],
                        "name": self.prefix,
                        "color": "#5E6AD2",
                    }
                },
                name=self.prefix,
            )
            self.verify(
                "issueLabel",
                label["id"],
                {"name": self.prefix, "team": {"id": team["id"]}},
            )
            return label

        label = self.step("team-label-fixture", ["api"], label_fixture)

        def issue_create() -> dict:
            issue = self.create(
                "issue",
                "issue",
                "--team",
                team["key"],
                "--title",
                self.prefix + " primary",
                "--project",
                project["id"],
                "--label",
                label["id"],
                "--priority",
                "HIGH",
                "--assignee",
                "self",
                "--due-date",
                "2030-01-10",
                "--no-use-default-template",
                "--body-file",
                str(s.file("create.md", body)),
                name=self.prefix + " primary",
            )
            remote = self.verify(
                "issue",
                issue["id"],
                {
                    "title": self.prefix + " primary",
                    "priority": 2,
                    "description": body,
                    "project": {"id": project["id"]},
                    "assignee": {"id": viewer["id"]},
                    "dueDate": "2030-01-10",
                },
            )
            equal([node["id"] for node in remote["labels"]["nodes"]], [label["id"]])
            return issue

        issue = self.step(
            "issue-create-resolves-and-preserves-fields", ["issue create"], issue_create
        )

        def reads() -> dict:
            compact = s.run("issue", "get", issue["id"], "--json").document()
            equal(compact["meta"]["organization"]["id"], self.workspace["id"])
            require(
                isinstance(compact["meta"]["hashes"].get("description"), str),
                "issue get missing meta.hashes.description",
            )
            require(compact["meta"].get("omitted"), "issue get should report omitted")
            equal(compact["data"]["id"], issue["id"])
            equal(compact["data"]["description"], body)
            for reference in (issue["identifier"], issue["url"]):
                read = s.run("issue", "get", reference, "-j").document()
                equal(read["data"]["id"], issue["id"])
            expanded = s.run(
                "issue",
                "get",
                issue["id"],
                "--include",
                "comments,attachments,documents",
                "--json",
            ).document()
            for field in ("comments", "attachments", "documents"):
                conn = expanded["data"][field]
                require(
                    "nodes" in conn and "pageInfo" in conn,
                    f"{field} lost connection shape",
                )
                equal(conn["pageInfo"]["hasNextPage"], False)
            return compact

        original = self.step("issue-identities-and-include", ["issue get"], reads)
        base = s.file("original.json", original)

        def protected_update() -> None:
            changed = body + "\n\nUpdated from stdin."
            r = s.run(
                "issue",
                "update",
                issue["id"],
                "--title",
                self.prefix + " updated",
                "--body-file",
                "-",
                "--priority",
                "low",
                "--base-file",
                str(base),
                "--json",
                stdin=changed,
                timeout=40,
                may_write=True,
            ).write()
            equal(r["verification"]["status"], "verified")
            self.verify(
                "issue",
                issue["id"],
                {
                    "title": self.prefix + " updated",
                    "priority": 4,
                    "description": changed,
                },
            )

        self.step("protected-update-and-stdin", ["issue update"], protected_update)

        def stale_conflict() -> None:
            r = s.run(
                "issue",
                "update",
                issue["id"],
                "--body",
                "rejected body",
                "--if-match",
                f"description={original['meta']['hashes']['description']}",
                "--json",
                may_write=True,
            )
            equal(r.code, 6)
            r.write(effect="none", success=False)

        self.step("stale-if-match-cannot-overwrite", ["issue update"], stale_conflict)

        def replace_unique() -> None:
            s.run(
                "issue",
                "update",
                issue["id"],
                "--replace-old",
                "Updated from stdin.",
                "--replace-new",
                "Patched locally.",
                "--json",
                may_write=True,
            ).write()
            self.verify(
                "issue",
                issue["id"],
                {"description": body + "\n\nPatched locally."},
            )

        self.step("replace-old-new-unique-edit", ["issue update"], replace_unique)

        def clear_fields() -> None:
            current = s.run("issue", "get", issue["id"], "--json").document()
            path = s.file("clear-base.json", current)
            s.run(
                "issue",
                "update",
                issue["id"],
                "--body",
                "",
                "--unassign",
                "--clear-project",
                "--remove-label",
                label["id"],
                "--base-file",
                str(path),
                "--json",
                timeout=40,
                may_write=True,
            ).write()
            remote = self.verify(
                "issue",
                issue["id"],
                {"description": "", "assignee": None, "project": None},
            )
            equal(remote["labels"]["nodes"], [])

        self.step("explicit-clears-and-label-removal", ["issue update"], clear_fields)

        def create_child() -> dict:
            child = self.create(
                "issue",
                "issue",
                "--team",
                team["key"],
                "--title",
                self.prefix + " child",
                "--parent",
                issue["identifier"],
                "--project",
                project["id"],
                name=self.prefix + " child",
            )
            self.verify("issue", child["id"], {"parent": {"id": issue["id"]}})
            return child

        child = self.step("issue-parent-identity", ["issue create"], create_child)

        def batch_update() -> None:
            r = s.run(
                "issue",
                "update",
                issue["identifier"],
                child["identifier"],
                "--priority",
                "medium",
                "--jsonl",
                timeout=60,
                may_write=True,
            )
            equal(r.code, 0)
            rows = [json.loads(line) for line in r.stdout.strip().splitlines()]
            equal(len(rows), 2)
            equal([row["status"] for row in rows], ["completed", "completed"])

        self.step("batch-issue-update-ndjson", ["issue update"], batch_update)

        def favorites() -> None:
            added = s.run(
                "favorite", "add", issue["identifier"], "--json", may_write=True
            ).write(effect="applied")
            wait_for_visible_state(
                lambda: any(
                    node.get("issue", {}).get("id") == issue["id"]
                    and node.get("createdAt")
                    for node in s.run(
                        "favorite", "list", "--type", "issue", "--json"
                    ).document()["nodes"]
                ),
                "favorited issue missing or lacks createdAt",
                consecutive=2,
            )
            s.run(
                "favorite", "add", issue["identifier"], "--json", may_write=True
            ).write(effect="none")
            s.run(
                "favorite", "remove", issue["identifier"], "--json", may_write=True
            ).write(effect="applied")
            wait_for_visible_state(
                lambda: self.read("favorite", added["data"]["id"]) is None,
                "removed favorite is still visible",
            )
            s.run(
                "favorite", "remove", issue["identifier"], "--json", may_write=True
            ).write(effect="none")

        self.step(
            "favorite-unified-idempotent",
            ["favorite add", "favorite list", "favorite remove"],
            favorites,
        )

        def comment_add() -> dict:
            comment_body = "Discussion 中文 🧪\n\nNo notifications or uploads."
            r = s.run(
                "issue",
                "comment",
                "add",
                issue["id"],
                "--body-file",
                "-",
                "--json",
                stdin=comment_body,
                may_write=True,
            ).write()
            comment = r["data"]
            self.resources.append(
                {
                    "domain": "comment",
                    "kind": "comment",
                    "id": comment["id"],
                    "name": self.prefix,
                }
            )
            self.verify(
                "comment",
                comment["id"],
                {"body": comment_body, "issue": {"id": issue["id"]}},
            )
            return comment

        comment = self.step(
            "comment-add-with-independent-read", ["issue comment add"], comment_add
        )

        def comment_update() -> None:
            original_comment = s.run(
                "issue", "comment", "get", comment["id"], "--json"
            ).document()
            base_comment = s.file("comment-base.json", original_comment)
            s.run(
                "issue",
                "comment",
                "update",
                comment["id"],
                "--body",
                "Updated discussion 中文",
                "--base-file",
                str(base_comment),
                "--json",
                may_write=True,
            ).write()
            self.verify("comment", comment["id"], {"body": "Updated discussion 中文"})
            s.run(
                "issue",
                "comment",
                "update",
                comment["id"],
                "--body",
                "stale",
                "--base-file",
                str(base_comment),
                "--json",
                may_write=True,
            ).write(effect="none", success=False)
            listing = s.run(
                "issue", "get", issue["id"], "--include", "comments", "--json"
            ).document()["data"]["comments"]
            require(
                comment["id"] in [node["id"] for node in listing["nodes"]],
                "created comment missing from list",
            )
            equal(listing["pageInfo"]["hasNextPage"], False)

        self.step(
            "comment-protection-and-list",
            ["issue comment get", "issue comment update", "issue get"],
            comment_update,
        )

        def comment_resolution() -> None:
            result = s.run(
                "issue",
                "comment",
                "add",
                issue["id"],
                "--parent",
                comment["id"],
                "--body",
                "Resolution " + self.prefix,
                "--json",
                may_write=True,
            ).write()
            reply = result["data"]
            self.resources.append(
                {
                    "domain": "comment",
                    "kind": "comment",
                    "id": reply["id"],
                    "name": self.prefix,
                }
            )
            s.run(
                "issue",
                "comment",
                "resolve",
                comment["id"],
                "--resolving-comment",
                reply["id"],
                "--json",
                may_write=True,
            ).write()
            resolved_actual = None
            for attempt in range(4):
                resolved_actual = self.read("comment", comment["id"])
                if resolved_actual and resolved_actual.get("resolvedAt"):
                    break
                if attempt < 3:
                    time.sleep(0.4 * (attempt + 1))
            require(
                bool(resolved_actual and resolved_actual.get("resolvedAt")),
                f"thread was not resolved: {resolved_actual!r}",
            )
            s.run(
                "issue",
                "comment",
                "resolve",
                comment["id"],
                "--reopen",
                "--json",
                may_write=True,
            ).write()
            self.verify("comment", comment["id"], {"resolvedAt": None})

        self.step(
            "comment-reply-resolve-and-reopen",
            ["issue comment add", "issue comment resolve"],
            comment_resolution,
        )

        def relations() -> None:
            added = s.run(
                "issue",
                "relation",
                "add",
                issue["id"],
                "related",
                child["id"],
                "--json",
                may_write=True,
            ).write()
            relation_id = added["data"]["id"]

            def relation_visible() -> bool:
                displayed = s.run(
                    "issue", "get", issue["id"], "--include", "relations", "--json"
                ).document()["data"]["relations"]
                require("pageInfo" in displayed, "bad relation list shape")
                return any(node["id"] == relation_id for node in displayed["nodes"])

            wait_for_visible_state(
                relation_visible, "created relation is missing from the issue"
            )
            s.run(
                "issue",
                "relation",
                "add",
                issue["id"],
                "related",
                child["id"],
                "--json",
                may_write=True,
            ).write(effect="none")
            s.run(
                "issue",
                "relation",
                "add",
                issue["id"],
                "blocks",
                child["id"],
                "--json",
                may_write=True,
            ).write(effect="none", success=False)
            s.run(
                "issue",
                "relation",
                "delete",
                issue["id"],
                "related",
                child["id"],
                "--json",
                may_write=True,
            ).write()
            wait_for_visible_state(
                lambda: (
                    self.read("issueRelation", relation_id) is None
                    and not relation_visible()
                ),
                "removed relation is still visible",
            )
            s.run(
                "issue",
                "relation",
                "delete",
                issue["id"],
                "related",
                child["id"],
                "--json",
                may_write=True,
            ).write(effect="none")

        self.step(
            "relations-identity-idempotence-and-conflict",
            ["issue relation add", "issue get", "issue relation delete"],
            relations,
        )

        def list_reconciliation() -> None:
            missing = team["key"] + "-999999999"
            listed = s.run(
                "issue",
                "list",
                "--id",
                child["identifier"],
                "--id",
                issue["identifier"],
                "--id",
                child["identifier"],
                "--id",
                missing,
                "--json",
            ).document()
            equal([node["id"] for node in listed["nodes"]], [child["id"], issue["id"]])
            equal(
                listed["reconciliation"],
                {"requested": 4, "uniqueFound": 2, "notFound": 1, "duplicates": 1},
            )
            equal(listed["pageInfo"]["hasNextPage"], False)

        self.step(
            "list-order-dedup-and-missing-accounting",
            ["issue list"],
            list_reconciliation,
        )

        def real_pagination() -> None:
            query = "query ContractPages($after: String) { users(first: 1, after: $after) { nodes { id } pageInfo { hasNextPage endCursor } } }"
            page = s.run("api", query)
            equal(page.document()["data"]["users"]["pageInfo"]["hasNextPage"], True)
            require("more pages" in page.stderr, "live API truncation was silent")
            document = s.run("api", query, "--paginate").document()
            equal(
                {node["id"] for node in document["data"]["users"]["nodes"]},
                self.catalog_user_ids,
            )
            equal(document["data"]["users"]["pageInfo"]["hasNextPage"], False)

        self.step("real-api-pagination", ["api"], real_pagination)

        def project_update() -> None:
            saved = s.run("project", "get", project["id"], "--json").document()
            path = s.file("project-base.json", saved)
            s.run(
                "project",
                "update",
                project["id"],
                "--content",
                body + "\n\nProject v2",
                "--base-file",
                str(path),
                "--json",
                may_write=True,
            ).write()
            self.verify(
                "project",
                project["id"],
                {"content": body + "\n\nProject v2"},
                consecutive=2,
            )
            s.run(
                "project",
                "update",
                project["id"],
                "--content",
                "stale",
                "--base-file",
                str(path),
                "--json",
                may_write=True,
            ).write(effect="none", success=False)

        self.step(
            "project-protected-update",
            ["project get", "project update"],
            project_update,
        )

        def documents() -> None:
            document = self.create(
                "document",
                "document",
                "--title",
                self.prefix,
                "--project",
                project["id"],
                "--body-file",
                str(s.file("document.md", body)),
                name=self.prefix,
            )
            saved = s.run("document", "get", document["id"], "--json").document()
            path = s.file("document-base.json", saved)
            s.run(
                "document",
                "update",
                document["id"],
                "--body",
                body + "\n\nDoc v2",
                "--base-file",
                str(path),
                "--json",
                may_write=True,
            ).write()
            self.verify("document", document["id"], {"content": body + "\n\nDoc v2"})
            s.run(
                "document",
                "update",
                document["id"],
                "--body",
                "stale",
                "--base-file",
                str(path),
                "--json",
                may_write=True,
            ).write(effect="none", success=False)

        self.step(
            "document-markdown-and-protection",
            ["document create", "document get", "document update"],
            documents,
        )

        def initiatives() -> None:
            initiative = self.api_create(
                "initiative",
                "initiative",
                "initiativeCreate",
                "mutation CreateInitiative($input: InitiativeCreateInput!) { initiativeCreate(input: $input) { success initiative { id name } } }",
                {"input": {"name": self.prefix, "content": body}},
                name=self.prefix,
            )
            saved = s.run("initiative", "get", initiative["id"], "--json").document()
            path = s.file("initiative-base.json", saved)
            s.run(
                "initiative",
                "update",
                initiative["id"],
                "--content",
                body + "\n\nInitiative v2",
                "--base-file",
                str(path),
                "--json",
                may_write=True,
            ).write()
            self.verify(
                "initiative", initiative["id"], {"content": body + "\n\nInitiative v2"}
            )
            s.run(
                "initiative",
                "update",
                initiative["id"],
                "--content",
                "stale",
                "--base-file",
                str(path),
                "--json",
                may_write=True,
            ).write(effect="none", success=False)

        self.step(
            "initiative-protected-update",
            ["api", "initiative get", "initiative update"],
            initiatives,
        )

        def schema_dump() -> None:
            path = s.cwd / "schema.graphql"
            r = s.run("schema", "--output", str(path), timeout=30)
            equal(r.code, 0)
            equal(r.stdout, "")
            require("type Query" in path.read_text(), "empty schema dump")

        self.step("schema-file-has-no-stdout-noise", ["schema"], schema_dump)


def run_live(binary: Path, *, progress: Path | None = None) -> dict:
    key = (
        os.environ["LINEAR_KADORABA_API_KEY"]
        if "LINEAR_KADORABA_API_KEY" in os.environ
        else getpass.getpass(
            "Kadoraba API key (hidden; disposable objects only): ",
        )
    )
    run = LiveRun(binary, key, progress)
    error = None
    started = time.monotonic()
    with LinearGateway() as gateway:
        run.requests = gateway.requests
        run.scenario.live_scope = lambda may_write: gateway.command(may_write=may_write)
        try:
            run.workflow(gateway)
        except Exception as exception:  # noqa: BLE001 - live harness records any failure before cleanup
            error = f"{type(exception).__name__}: {exception}"
        finally:
            if run.resources:
                run.cleanup()
        report = {
            "prefix": run.prefix,
            "workspace": run.workspace,
            "passed": error is None
            and not any(
                intent["outcome"] == "unresolved-creation-receipt"
                for intent in run.intents
            )
            and all(entry["passed"] for entry in run.cleanup_results),
            "error": error,
            "seconds": time.monotonic() - started,
            "steps": run.steps,
            "resources": run.resources,
            "intents": run.intents,
            "fileEvidence": run.file_evidence,
            "cleanup": run.cleanup_results,
            "processes": [asdict(result) for result in run.scenario.results],
            "oracleReads": run.oracle_reads,
            "requests": run.requests,
            "behaviorCommands": sorted(
                {
                    command
                    for step in run.steps
                    if step["passed"]
                    for command in step["commands"]
                }
            ),
        }
    run.scenario.close()
    run.key = ""
    if error:
        print(f"Live acceptance failed: {error}", flush=True)
    return report
