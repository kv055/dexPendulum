#!/usr/bin/env python3
"""Regression test for promote-pr-body.py against a throwaway git repo."""
from __future__ import annotations

import os
import subprocess
import sys
import tempfile
from pathlib import Path

SCRIPT = Path(__file__).resolve().parent / "promote-pr-body.py"


def run(cwd: Path, *args: str, env: dict | None = None) -> str:
    return subprocess.run(args, cwd=cwd, check=True, capture_output=True, text=True, env=env).stdout


def commit(repo: Path, path: str, message: str, author: str = "Dev") -> None:
    f = repo / path
    f.parent.mkdir(parents=True, exist_ok=True)
    f.write_text(f.read_text() + "x\n" if f.exists() else "x\n")
    env = {**os.environ, "GIT_AUTHOR_NAME": author, "GIT_AUTHOR_EMAIL": "a@example.com",
           "GIT_COMMITTER_NAME": author, "GIT_COMMITTER_EMAIL": "a@example.com"}
    run(repo, "git", "add", path, env=env)
    run(repo, "git", "commit", "-q", "-m", message, env=env)


def merge(repo: Path, branch: str, message: str) -> None:
    env = {**os.environ, "GIT_AUTHOR_NAME": "Dev", "GIT_AUTHOR_EMAIL": "a@example.com",
           "GIT_COMMITTER_NAME": "Dev", "GIT_COMMITTER_EMAIL": "a@example.com"}
    run(repo, "git", "merge", "-q", "--no-ff", branch, "-m", message, env=env)


def check(cond: bool, msg: str, body: str) -> None:
    if not cond:
        print(f"FAIL: {msg}\n----- body -----\n{body}", file=sys.stderr)
        sys.exit(1)


def main() -> int:
    with tempfile.TemporaryDirectory() as tmp:
        repo = Path(tmp)
        run(repo, "git", "init", "-q", "-b", "develop")
        commit(repo, "README", "init")
        run(repo, "git", "branch", "main")

        commit(repo, "dexMonitor/app.ts", """feat(dexMonitor): add offers counter

Summary:
- Show how many offers are listed
- Wrapped bullet that continues
  on the next line

Rationale:
- Easier to see filter effects

Review notes:
- Touches the shared table component

Tests:
- npm test

Co-Authored-By: Claude <noreply@anthropic.com>""")

        run(repo, "git", "checkout", "-q", "-b", "feature/x")
        commit(repo, "dexUnifiedApi/main.go", "fix(api): inner commit that must not be listed")
        run(repo, "git", "checkout", "-q", "develop")
        merge(repo, "feature/x", "Merge pull request #12 from owner/feature/x\n\nfix(api): reject bad quotes")

        run(repo, "git", "checkout", "-q", "-b", "renovate/all")
        commit(repo, "commons/go.mod", "chore(deps): update all dependencies", author="renovate[bot]")
        run(repo, "git", "checkout", "-q", "develop")
        merge(repo, "renovate/all", "Merge pull request #13 from owner/renovate/all\n\nchore(deps): update all dependencies")

        commit(repo, "deploy/x.sh", "chore(bisq): bump BISQ_VERSION to 1.9.22 (#14)")
        commit(repo, "scripts/y.sh", "fix: plain commit\n\nFree text explanation without sections.")

        body = run(repo, sys.executable, str(SCRIPT), "--base", "main", "--head", "develop",
                   "--repo", "o/r", "--run-url", "https://ci/run/1")

    check("**5** changes since `main`" in body, "change count", body)
    check("[CI run](https://ci/run/1)" in body, "run link", body)
    check("## ⚠️ Worth a closer look" in body and "Touches the shared table component" in body, "review notes", body)
    check("- Wrapped bullet that continues on the next line" in body, "wrapped bullet joined", body)
    check("**Why:**\n- Easier to see filter effects" in body, "rationale", body)
    check("<details><summary>Tests</summary>" in body, "tests folded", body)
    check("Co-Authored-By" not in body, "trailer stripped", body)
    check("inner commit that must not be listed" not in body, "branch-internal commit hidden", body)
    check("### fix(api): reject bad quotes" in body and "[#12](https://github.com/o/r/pull/12)" in body, "feature PR", body)
    check("## Dependency updates" in body, "deps section", body)
    deps = body.split("## Dependency updates", 1)[1]
    check("update all dependencies ([#13]" in deps, "renovate grouped", body)
    check("bump BISQ_VERSION to 1.9.22 ([#14]" in deps, "squash bisq bump grouped", body)
    check("- Free text explanation without sections." in body, "free text fallback", body)
    check("dexMonitor" in body and "deploy / infra" in body, "areas", body)
    print("promote-pr-body: OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
