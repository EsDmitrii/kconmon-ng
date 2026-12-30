"""Find a complete main matrix whose inputs match the checked-out candidate."""

from datetime import datetime, timedelta, timezone
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time


SCENARIO_JOBS = {f"Alert scenarios ({i})" for i in range(1, 19)}
SCENARIO_STEP = "Alert scenarios in promtool and vmalert-tool"
MAX_PARENTS = 8


class FullMatrix(Exception):
    """A fixed diagnostic safe for the Actions log."""


def require(condition, reason):
    if not condition:
        raise FullMatrix(reason)


def git(*args):
    return subprocess.check_output(["git", *args], stderr=subprocess.DEVNULL, timeout=15)


def safe_diff(base, merge):
    # Inspect both sides of renames. Reject links, executables and submodules.
    raw = git("diff", "--raw", "-z", "--no-renames", "--no-ext-diff", base, merge, "--")
    fields = raw.decode().split("\0")
    if not raw or fields.pop() or len(fields) % 2:
        return False
    for meta, path in zip(fields[::2], fields[1::2]):
        old, new, _, _, status = meta.split()
        if (old, new, status) not in {(":100644", "100644", "M"), (":100644", "000000", "D"),
                                    (":000000", "100644", "A")}:
            return False
        if path not in {"README.md", "CONTRIBUTING.md", "web/index.html"} and not re.fullmatch(
            r"web/(src|public)/[\w./-]+\.(ts|tsx|css|svg)|(api|cmd|internal)/[\w./-]+\.go", path
        ):
            return False
    # Even unchanged symlinks could point from a chart into an allowed path.
    entries = git("ls-tree", "-r", "-z", merge).split(b"\0")
    return len(entries) > 1 and entries.pop() == b"" and all(
        entry.startswith((b"100644 blob ", b"100755 blob ")) for entry in entries
    )


def api(repo, endpoint, key):
    data = json.loads(subprocess.check_output(
        ["gh", "api", "--hostname", "github.com", "--method", "GET", f"repos/{repo}/actions/{endpoint}"],
        stderr=subprocess.DEVNULL, timeout=20,
    ))
    items = data[key]
    require(isinstance(items, list) and len(items) == data["total_count"], "incomplete API response")
    return items


def passed(item):
    return item["status"] == "completed" and item["conclusion"] == "success"


def confirmed_run(repo, base):
    runs = api(repo, f"workflows/ci.yaml/runs?event=push&branch=main&head_sha={base}", "workflow_runs")
    require(len(runs) == 1, "no unique main push")
    run = runs[0]
    require(run["path"] == ".github/workflows/ci.yaml" and run["event"] == "push"
            and run["head_branch"] == "main" and run["head_sha"] == base
            and run["repository"]["full_name"] == run["head_repository"]["full_name"] == repo
            and passed(run), "unconfirmed main push")
    started = datetime.fromisoformat(run["created_at"].replace("Z", "+00:00"))
    age = datetime.now(timezone.utc) - started
    require(timedelta(0) <= age <= timedelta(days=7), "main push outside the reuse window")
    run_id, attempt = run["id"], run["run_attempt"]
    require(all(type(n) is int and n > 0 for n in (run_id, attempt)), "invalid run identity")
    jobs = api(repo, f"runs/{run_id}/attempts/{attempt}/jobs?per_page=100", "jobs")
    matrix = [job for job in jobs if job["name"].startswith("Alert scenarios") or job["name"] == "alert-scenarios"]
    skipped = (len(matrix) == 1 and matrix[0]["name"] in {"Alert scenarios", "Alert scenarios ()", "alert-scenarios"}
               and matrix[0]["status"] == "completed" and matrix[0]["conclusion"] == "skipped")
    require(skipped or {job["name"] for job in matrix} == SCENARIO_JOBS, "unexpected scenario matrix")
    required = {"Verify previous alert results", matrix[0]["name"]} if skipped else SCENARIO_JOBS
    seen = set()
    for name in required | {"Helm Lint"}:
        matches = [job for job in jobs if job["name"] == name]
        require(len(matches) == 1, "missing or ambiguous job")
        job = matches[0]
        require(type(job["id"]) is int and job["id"] > 0 and job["id"] not in seen, "invalid job identity")
        seen.add(job["id"])
        require(job["run_id"] == run_id and job["run_attempt"] == attempt
                and job["head_sha"] == base, "unconfirmed job")
        if skipped and name == matrix[0]["name"]:
            continue
        require(passed(job), "unsuccessful job")
        if name != "Helm Lint":
            step = SCENARIO_STEP if name in SCENARIO_JOBS else "Link the verified base run"
            steps = [s for s in job["steps"] if s["name"] == step]
            require(len(steps) == 1 and passed(steps[0]), "missing or ambiguous step")
    # A skip may let us search further. It is never proof by itself.
    return None if skipped else run_id


def parent(sha):
    previous = git("rev-parse", "--verify", sha + "^1").decode().strip()
    require(re.fullmatch("[0-9a-f]{40}", previous), "missing first parent")
    return previous


def find_source(repo, base, target):
    deadline = time.monotonic() + 60
    # A tag starts at the tagged commit. A push already took its first
    # parent, so both searches must stop at the same ancestor.
    first_depth = 0 if base == target else 1
    for depth in range(first_depth, MAX_PARENTS + 1):
        require(time.monotonic() < deadline, "lookup took too long")
        # Always compare to the final checkout, including for a merge or tag.
        require(base == target or safe_diff(base, target), "unverified changes or matrix inputs changed")
        source = confirmed_run(repo, base)
        if source is not None:
            return source
        if depth < MAX_PARENTS:
            base = parent(base)
    raise FullMatrix("no recent full matrix")


def decide(env):
    repo = env["GITHUB_REPOSITORY"]
    ref = env["GITHUB_REF"]
    if env["GITHUB_EVENT_NAME"] == "push" and ref == "refs/heads/main":
        event = json.loads(Path(env["GITHUB_EVENT_PATH"]).read_bytes())
        sha = env["GITHUB_SHA"]
        require(env["GITHUB_WORKFLOW_REF"] == f"{repo}/.github/workflows/ci.yaml@{ref}"
                and event["repository"]["full_name"] == repo and event["ref"] == ref
                and event["created"] is False and event["deleted"] is False and event["forced"] is False
                and re.fullmatch("[0-9a-f]{40}", sha) and event["after"] == sha, "not a direct main push")
        require(git("rev-parse", "HEAD").decode().strip() == sha, "unexpected main checkout")
        base = parent(sha)
        require(base == event["before"], "unexpected main parent")
        return find_source(repo, base, sha)
    if env["GITHUB_EVENT_NAME"] == "push":
        require(re.fullmatch(r"refs/tags/v[^/]+", ref)
                and env["GITHUB_WORKFLOW_REF"] == f"{repo}/.github/workflows/release.yaml@{ref}",
                "not a release workflow")
        event = json.loads(Path(env["GITHUB_EVENT_PATH"]).read_bytes())
        sha = env["GITHUB_SHA"]
        # An annotated tag's "after" can identify the tag object. Its
        # head_commit, the checkout and the main run must identify one commit.
        head = event.get("head_commit")
        target = event["after"] if head is None else head["id"]
        require(event["created"] is True and event["deleted"] is False and event["forced"] is False
                and event["repository"]["full_name"] == repo and event["ref"] == ref
                and re.fullmatch("[0-9a-f]{40}", event["after"])
                and re.fullmatch("[0-9a-f]{40}", sha) and target == sha, "unverified tag creation")
        require(git("rev-parse", "HEAD").decode().strip() == sha, "unexpected tag checkout")
        return find_source(repo, sha, sha)

    require(env["GITHUB_EVENT_NAME"] == "pull_request" and re.fullmatch(r"refs/pull/[0-9]+/merge", ref)
            and env["GITHUB_WORKFLOW_REF"] == f"{repo}/.github/workflows/ci.yaml@{ref}",
            "not a direct PR run")
    event = json.loads(Path(env["GITHUB_EVENT_PATH"]).read_bytes())
    pr = event["pull_request"]
    require(pr["base"]["ref"] == "main" and pr["base"]["repo"]["full_name"] == repo, "wrong base")
    base, head, merge = pr["base"]["sha"], pr["head"]["sha"], env["GITHUB_SHA"]
    require(all(re.fullmatch("[0-9a-f]{40}", s) for s in (base, head, merge))
            and git("rev-list", "-1", "--parents", "HEAD").decode().split() == [merge, base, head],
            "unverified merge parents")
    return find_source(repo, base, merge)


def main():
    try:
        run_id = decide(os.environ)
        if "GITHUB_OUTPUT" in os.environ:
            with open(os.environ["GITHUB_OUTPUT"], "a") as out:
                print(f"run_id={run_id}", file=out)
    except Exception as exc:
        # Never echo GitHub responses, credentials or PR-controlled input.
        reason = str(exc) if isinstance(exc, FullMatrix) else type(exc).__name__
        print(f"Full alert matrix: {reason}", file=sys.stderr)
        print("false")
        return
    print(f"Verified main push https://github.com/{os.environ['GITHUB_REPOSITORY']}/actions/runs/{run_id}",
          file=sys.stderr)
    print("true")


if __name__ == "__main__":
    main()
