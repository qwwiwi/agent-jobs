#!/usr/bin/env python3
"""Offline GitHub fixture. All repository changes use local Git."""
import json
import os
from pathlib import Path
import subprocess
import sys
from urllib.parse import parse_qs, urlsplit

state_file = Path(__file__).with_name("provider.json")
state = json.loads(state_file.read_text())
remote = state["remote"]
args = sys.argv[1:]


def git(*argv, data=None, env=None):
    return subprocess.check_output(
        ["git", "-C", remote, *argv], input=data, text=True, env=env
    ).strip()


def save():
    temporary = state_file.with_suffix(".tmp")
    temporary.write_text(json.dumps(state))
    temporary.replace(state_file)


def show(pr):
    if pr is not None and pr["state"] == "open":
        pr["base"]["sha"] = git("rev-parse", "refs/heads/main")
    return pr


repo = {"id": 17, "full_name": "example/project"}
prs = state.setdefault("prs", [])
endpoint = args[args.index("--hostname") + 2]
method = args[args.index("--method") + 1] if "--method" in args else "GET"
payload = json.load(sys.stdin) if "--input" in args else {}

if endpoint == "repos/example/project":
    result = dict(repo, default_branch="main", private=state.get("private", True),
                  visibility="private" if state.get("private", True) else "public")
elif endpoint == "user":
    result = {"id": 19, "login": "release-bot", "email": None}
elif endpoint == "user/emails?per_page=100":
    if state.get("unreadable_privacy"):
        sys.exit(1)
    result = [[{"primary": True, "visibility": "private"}]]
elif endpoint == "repos/example/control/pulls/3":
    result = {"merged": True, "merge_commit_sha": "a" * 40, "head": {"sha": "b" * 40},
              "merged_by": {"id": 19}}
elif endpoint == "repos/example/control/commits/" + "a" * 40:
    identity = {"name": "Release Bot", "email": state["email"]}
    result = {"sha": "a" * 40, "parents": [{"sha": "c" * 40}],
              "commit": {"author": identity, "committer": {"name": "GitHub", "email": "noreply@github.com"}}}
elif endpoint.endswith("/protection"):
    if not state.get("strict"):
        sys.exit(1)
    result = {"required_status_checks": {"strict": True, "checks": [{"context": "full"}]},
              "enforce_admins": {"enabled": True}}
elif "/pulls?" in endpoint:
    if state.get("unreadable_pr"):
        sys.exit(1)
    requested_head = parse_qs(urlsplit(endpoint).query)["head"]
    result = [[show(pr) for pr in prs if requested_head == ["example:" + pr["head"]["ref"]]]]
elif endpoint.endswith("/pulls") and method == "POST":
    state["create"] += 1
    if state.get("unknown_create"):
        save()
        sys.exit(1)
    head = payload["head"]
    number = 10 + state["create"]
    result = {"id": 20 + number, "number": number, "html_url": f"https://github.com/example/project/pull/{number}",
              "state": "open", "title": payload["title"], "body": payload["body"], "merged": False,
              "base": {"ref": payload["base"], "repo": repo, "sha": git("rev-parse", "refs/heads/main")},
              "head": {"ref": head, "repo": repo, "sha": git("rev-parse", "refs/heads/" + head)}}
    prs.append(result)
    save()
elif endpoint.endswith("/merge") and method == "PUT":
    number = int(endpoint.split("/")[-2])
    pr = next(pr for pr in prs if pr["number"] == number)
    if pr["state"] != "open" or payload["sha"] != pr["head"]["sha"] or payload["merge_method"] != "squash":
        sys.exit(1)
    state["merge"] += 1
    if state.get("unknown_merge"):
        save()
        sys.exit(1)
    base = git("rev-parse", "refs/heads/main")
    tree = git("rev-parse", payload["sha"] + "^{tree}")
    address = state.get("email", "release@example.invalid")
    env = dict(os.environ, GIT_AUTHOR_NAME="Release Bot", GIT_COMMITTER_NAME="Release Bot",
               GIT_AUTHOR_EMAIL=address, GIT_COMMITTER_EMAIL=address)
    if not state.get("private", True):
        env.update(GIT_COMMITTER_NAME="GitHub", GIT_COMMITTER_EMAIL="noreply@github.com")
    merged = git("commit-tree", tree, "-p", base, data=payload["commit_title"]+"\n", env=env)
    git("update-ref", "refs/heads/main", merged, base)
    pr.update(state="closed", merged=True, merge_commit_sha=merged, merged_by={"id": state.get("merge_actor", 19)}, merged_at="2026-01-01T00:00:00Z")
    save()
    result = {"merged": True, "sha": merged}
elif "/pulls/" in endpoint:
    number = int(endpoint.rsplit("/", 1)[-1])
    if state.get("unreadable_pr") or state.get("unreadable_pr_number") == number:
        sys.exit(1)
    result = show(next(pr for pr in prs if pr["number"] == number))
    if method == "PATCH":
        assert payload["state"] == "closed"
        result["state"] = "closed"
        save()
else:
    sys.exit(1)

print(json.dumps(result))
