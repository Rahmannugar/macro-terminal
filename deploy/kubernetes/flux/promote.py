#!/usr/bin/env python3
"""Promote a completed main CI revision without changing release activation gates."""

import argparse
import json
from pathlib import Path
import re
import subprocess
import tempfile

REQUIRED_JOBS = {"go", "client", "integration", "server-image", "client-image"}
ZERO_SHA = "0" * 40
DESIRED_PATH = Path("deploy/kubernetes/flux/production")


class PromotionError(Exception):
    pass


class PromotionSkipped(Exception):
    pass


def command(arguments, *, cwd=None):
    result = subprocess.run(arguments, cwd=cwd, text=True, capture_output=True, check=False)
    if result.returncode:
        raise PromotionError(f"{arguments[0]} failed; private command output suppressed")
    return result.stdout.strip()


def api(path):
    return json.loads(command(["gh", "api", path]))


def validate_candidate(run, workflow, jobs, repository, main_sha):
    sha = run.get("head_sha", "")
    if not re.fullmatch(r"[0-9a-f]{40}", sha):
        raise PromotionError("CI revision is not a full commit SHA")
    if (
        run.get("status") != "completed"
        or run.get("conclusion") != "success"
        or run.get("event") != "push"
        or run.get("head_branch") != "main"
        or run.get("head_repository", {}).get("full_name") != repository
        or workflow.get("path") != ".github/workflows/ci.yml"
        or workflow.get("id") != run.get("workflow_id")
    ):
        raise PromotionError("Run is not a successful trusted main CI push")
    passed = {job.get("name") for job in jobs if job.get("status") == "completed" and job.get("conclusion") == "success"}
    if not REQUIRED_JOBS.issubset(passed):
        raise PromotionError("Required validation and image jobs did not all succeed")
    if sha != main_sha:
        raise PromotionSkipped("Main moved beyond this successful revision; awaiting its CI result")
    return sha


def update_desired(source, release, sha, run_url):
    if not re.fullmatch(r"[0-9a-f]{40}", sha) or sha == ZERO_SHA:
        raise PromotionError("A real full commit SHA is required")
    if (
        source.get("apiVersion") != "source.toolkit.fluxcd.io/v1"
        or source.get("kind") != "GitRepository"
        or source.get("metadata", {}).get("name") != "macro-terminal-source"
        or source.get("metadata", {}).get("namespace") != "macro-terminal"
        or source.get("spec", {}).get("url") != "https://github.com/Rahmannugar/macro-terminal.git"
        or set(source.get("spec", {}).get("ref", {})) != {"commit"}
        or release.get("apiVersion") != "helm.toolkit.fluxcd.io/v2"
        or release.get("kind") != "HelmRelease"
        or release.get("metadata", {}).get("name") != "macro-terminal"
        or release.get("metadata", {}).get("namespace") != "macro-terminal"
        or not isinstance(release.get("spec", {}).get("suspend"), bool)
    ):
        raise PromotionError("Desired state is not the expected pinned application release")
    previous = source["spec"]["ref"]["commit"]
    if not re.fullmatch(r"[0-9a-f]{40}", previous):
        raise PromotionError("Existing chart revision is not pinned")
    if release["spec"].get("values", {}).get("image", {}).get("tag") != "sha-" + previous:
        raise PromotionError("Existing chart and image revisions differ")
    chart = release["spec"].get("chart", {}).get("spec", {})
    if chart.get("chart") != "./deploy/kubernetes/macro-terminal" or chart.get("sourceRef") != {"kind": "GitRepository", "name": "macro-terminal-source"} or chart.get("reconcileStrategy") != "Revision":
        raise PromotionError("Unexpected application chart source")
    source["spec"]["ref"]["commit"] = sha
    release["spec"]["values"]["image"]["tag"] = "sha-" + sha
    for resource in (source, release):
        resource["metadata"].setdefault("annotations", {})["macroterminal.consumel.com/ci-run"] = run_url
    return previous


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--repository", default="Rahmannugar/macro-terminal")
    parser.add_argument("--run-id", required=True, type=int)
    parser.add_argument("--desired-branch", default="gitops-production")
    parser.add_argument("--execute", action="store_true")
    args = parser.parse_args()
    if args.repository != "Rahmannugar/macro-terminal" or args.run_id <= 0 or args.desired_branch == "main":
        raise PromotionError("Unexpected repository, branch or run")
    command(["git", "check-ref-format", "refs/heads/" + args.desired_branch])
    if command(["git", "status", "--porcelain"]):
        raise PromotionError("Promotion requires a clean trusted checkout")
    run = api(f"repos/{args.repository}/actions/runs/{args.run_id}")
    workflow = api(f"repos/{args.repository}/actions/workflows/{run['workflow_id']}")
    jobs = []
    page = 1
    while True:
        batch = api(f"repos/{args.repository}/actions/runs/{args.run_id}/jobs?filter=latest&per_page=100&page={page}")["jobs"]
        jobs.extend(batch)
        if len(batch) < 100:
            break
        page += 1
    main_sha = api(f"repos/{args.repository}/git/ref/heads/main")["object"]["sha"]
    sha = validate_candidate(run, workflow, jobs, args.repository, main_sha)
    if command(["git", "rev-parse", "HEAD"]) != sha:
        raise PromotionError("Trusted checkout is not the successful main revision")
    command(["git", "cat-file", "-e", sha + ":deploy/kubernetes/macro-terminal/Chart.yaml"])
    reference = "refs/remotes/origin/" + args.desired_branch
    # A missing desired-state branch requires explicit bootstrap, never automatic creation.
    command(["git", "fetch", "--no-tags", "origin", f"refs/heads/{args.desired_branch}:{reference}"])
    with tempfile.TemporaryDirectory(prefix="macro-terminal-promotion-") as temporary:
        worktree = Path(temporary) / "desired"
        command(["git", "worktree", "add", "--detach", str(worktree), reference])
        try:
            root = worktree / DESIRED_PATH
            source = json.loads((root / "source.json").read_text())
            release = json.loads((root / "release.json").read_text())
            run_url = f"https://github.com/{args.repository}/actions/runs/{args.run_id}"
            previous = update_desired(source, release, sha, run_url)
            if previous == sha:
                print("Desired state already references this successful revision")
                return
            if previous != ZERO_SHA:
                command(["git", "fetch", "--no-tags", "origin", previous])
                command(["git", "merge-base", "--is-ancestor", previous, sha])
            if not args.execute:
                print("Validation passed; no desired-state commit or push performed")
                return
            for filename, resource in (("source.json", source), ("release.json", release)):
                (root / filename).write_text(json.dumps(resource, indent=2) + "\n")
            command(["git", "add", str(DESIRED_PATH / "source.json"), str(DESIRED_PATH / "release.json")], cwd=worktree)
            message = "chore(deploy): promote validated application revision\n\nSummary:\n- Pin chart and application images to the successful main revision\n- Preserve release activation and remediation settings"
            command(["git", "-c", "user.name=github-actions[bot]", "-c", "user.email=41898282+github-actions[bot]@users.noreply.github.com", "commit", "-m", message], cwd=worktree)
            if api(f"repos/{args.repository}/git/ref/heads/main")["object"]["sha"] != sha:
                raise PromotionSkipped("Main changed while preparing desired state; nothing pushed")
            # Fast-forward push rejects another writer; never force or rewrite desired history.
            command(["git", "push", "origin", f"HEAD:refs/heads/{args.desired_branch}"], cwd=worktree)
            print("Promoted successful revision; release activation gates were preserved")
        finally:
            command(["git", "worktree", "remove", "--force", str(worktree)])


if __name__ == "__main__":
    try:
        main()
    except PromotionSkipped as error:
        print(str(error))
    except (PromotionError, KeyError, ValueError, OSError) as error:
        raise SystemExit("Promotion failed: " + str(error))
