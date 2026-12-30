"""Print true only for a PR whose base already passed the entire alert matrix."""

import json
import os
from pathlib import Path
import re
import subprocess
import sys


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
            r"web/(src|public)/[\w./-]+\.(ts|tsx|css|svg)", path
        ):
            return False
    return True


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
    run_id, attempt = run["id"], run["run_attempt"]
    require(all(type(n) is int and n > 0 for n in (run_id, attempt)), "invalid run identity")
    jobs = api(repo, f"runs/{run_id}/attempts/{attempt}/jobs?per_page=100", "jobs")
    names = {f"Alert scenarios ({i})" for i in range(1, 19)}
    actual = {job["name"] for job in jobs if job["name"].startswith("Alert scenarios")}
    require(actual == names, "unexpected scenario matrix")
    for name in names | {"Helm Lint"}:
        matches = [job for job in jobs if job["name"] == name]
        require(len(matches) == 1, "missing or ambiguous job")
        job = matches[0]
        require(job["run_id"] == run_id and job["run_attempt"] == attempt
                and job["head_sha"] == base and passed(job), "unconfirmed job")
        if name in names:
            require(any(s["name"] == "Alert scenarios in promtool and vmalert-tool" and passed(s)
                        for s in job["steps"]), "missing scenario execution")
    return run_id


def decide(env):
    require(env["GITHUB_EVENT_NAME"] == "pull_request", "not a pull request")
    repo = env["GITHUB_REPOSITORY"]
    ref = env["GITHUB_REF"]
    require(re.fullmatch(r"refs/pull/[0-9]+/merge", ref)
            and env["GITHUB_WORKFLOW_REF"] == f"{repo}/.github/workflows/ci.yaml@{ref}",
            "not a direct PR run")
    event = json.loads(Path(env["GITHUB_EVENT_PATH"]).read_bytes())
    pr = event["pull_request"]
    require(pr["base"]["ref"] == "main" and pr["base"]["repo"]["full_name"] == repo, "wrong base")
    base, head, merge = pr["base"]["sha"], pr["head"]["sha"], env["GITHUB_SHA"]
    require(all(re.fullmatch("[0-9a-f]{40}", s) for s in (base, head, merge))
            and git("rev-list", "-1", "--parents", "HEAD").decode().split() == [merge, base, head],
            "unverified merge parents")
    require(safe_diff(base, merge), "unverified changes or matrix inputs changed")
    return confirmed_run(repo, base)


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
