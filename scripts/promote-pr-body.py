#!/usr/bin/env python3
"""Build the develop -> main promote PR description from commit messages.

No LLM involved: the plain-language text comes from the commit messages the
coding agent already writes (session-commit template: Summary / Rationale /
Review notes / Tests). This script only collects and formats them.

It walks the first-parent history of HEAD that is not yet on BASE, so it sees
exactly what lands on develop: direct commits and "Merge pull request #N"
merges. Commits inside merged feature branches are not repeated; their PR is
linked instead (feature PRs carry their own description).

Usage:
  promote-pr-body.py --base origin/main --head HEAD \
      [--repo owner/name] [--run-url URL] [--pr-details] [--output FILE]
"""
from __future__ import annotations

import argparse
import json
import re
import subprocess
import sys
from dataclasses import dataclass, field

# GitHub rejects PR bodies above 65536 characters; stay well under it.
MAX_BODY = 60000

SECTION_RE = re.compile(r"^(summary|rationale|review notes|tests)\s*:\s*(.*)$", re.I)
TRAILER_RE = re.compile(r"^[A-Za-z][A-Za-z-]*-by:\s|^Signed-off-by:\s|^Change-Id:\s", re.I)
MERGE_PR_RE = re.compile(r"^Merge pull request #(\d+) from [^/\s]+/(\S+)")
SQUASH_PR_RE = re.compile(r"\(#(\d+)\)\s*$")
CONVENTIONAL_RE = re.compile(r"^(\w+)(?:\(([^)]*)\))?!?:\s*(.*)$")
BOT_AUTHORS = ("renovate[bot]", "dependabot[bot]", "github-actions[bot]")

# Top-level paths shown as "Areas touched".
AREA_LABELS = {
    "commons": "commons (shared Go module)",
    "dexFiatController": "dexFiatController",
    "dexTakerController": "dexTakerController",
    "dexMonitor": "dexMonitor",
    "dexUnifiedApi": "dexUnifiedApi",
    "deploy": "deploy / infra",
    ".github": "CI workflows",
    "scripts": "CI / repo scripts",
}


@dataclass
class Entry:
    sha: str
    subject: str
    author: str
    pr: int | None = None
    branch: str | None = None
    sections: dict[str, list[str]] = field(default_factory=dict)
    free_text: list[str] = field(default_factory=list)
    pr_body: str | None = None

    @property
    def is_dependency(self) -> bool:
        if self.author in BOT_AUTHORS:
            return True
        if self.branch and self.branch.startswith(("renovate/", "dependabot/")):
            return True
        m = CONVENTIONAL_RE.match(self.subject)
        scope = (m.group(2) or "") if m else ""
        # A human-written deps commit with a real summary stays a full entry.
        return scope in ("deps", "bisq", "bisq2") and not self.sections.get("summary")


def git(*args: str) -> str:
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout


def parse_body(body: str) -> tuple[dict[str, list[str]], list[str]]:
    """Split a commit body into named sections; bullets keep wrapped lines joined."""
    sections: dict[str, list[str]] = {}
    free: list[str] = []
    current: list[str] | None = None
    for raw in body.splitlines():
        line = raw.rstrip()
        if TRAILER_RE.match(line):
            continue
        m = SECTION_RE.match(line)
        if m:
            current = sections.setdefault(m.group(1).lower(), [])
            if m.group(2).strip():
                current.append(m.group(2).strip())
            continue
        target = current if current is not None else free
        stripped = line.strip()
        if not stripped:
            if target and target[-1] != "":
                target.append("")
            continue
        if stripped.startswith(("- ", "* ")):
            target.append(stripped[2:].strip())
        elif target and target[-1] != "" and (raw.startswith((" ", "\t")) or current is not None):
            # Continuation of a wrapped bullet / paragraph line.
            target[-1] = f"{target[-1]} {stripped}"
        else:
            target.append(stripped)
    clean = {k: [x for x in v if x] for k, v in sections.items()}
    free = [x for x in free if x]
    return {k: v for k, v in clean.items() if v}, free


def collect(base: str, head: str) -> list[Entry]:
    sep, end = "\x1f", "\x1e"
    out = git("log", "--first-parent", "--reverse", f"--format=%H{sep}%an{sep}%s{sep}%b{end}", f"{base}..{head}")
    entries: list[Entry] = []
    for rec in out.split(end):
        rec = rec.strip("\n")
        if not rec:
            continue
        sha, author, subject, body = rec.split(sep, 3)
        entry = Entry(sha=sha, subject=subject.strip(), author=author)
        m = MERGE_PR_RE.match(entry.subject)
        if m:
            entry.pr, entry.branch = int(m.group(1)), m.group(2)
            # GitHub puts the PR title as the merge commit body.
            title = body.strip().splitlines()[0].strip() if body.strip() else ""
            entry.subject = title or entry.subject
            entries.append(entry)
            continue
        if subject.startswith("Merge "):
            continue  # local merge commits (e.g. develop into itself) say nothing
        sq = SQUASH_PR_RE.search(entry.subject)
        if sq:
            entry.pr = int(sq.group(1))
            entry.subject = SQUASH_PR_RE.sub("", entry.subject).strip()
        entry.sections, entry.free_text = parse_body(body)
        entries.append(entry)
    return entries


def fetch_pr_bodies(entries: list[Entry], repo: str) -> None:
    """Attach merged feature PRs' own descriptions (best effort, via gh)."""
    for e in entries:
        if not e.pr or e.is_dependency or e.sections or e.free_text:
            continue
        try:
            raw = subprocess.run(
                ["gh", "pr", "view", str(e.pr), "--repo", repo, "--json", "body"],
                check=True, capture_output=True, text=True, timeout=30,
            ).stdout
            e.pr_body = (json.loads(raw).get("body") or "").strip() or None
        except (OSError, subprocess.SubprocessError, ValueError) as exc:
            print(f"warning: could not fetch PR #{e.pr}: {exc}", file=sys.stderr)


def areas(base: str, head: str) -> list[str]:
    files = git("diff", "--name-only", f"{base}...{head}").split()
    tops = sorted({f.split("/", 1)[0] for f in files})
    labelled = [AREA_LABELS[t] for t in tops if t in AREA_LABELS]
    other = [t for t in tops if t not in AREA_LABELS]
    if other:
        labelled.append("other: " + ", ".join(f"`{t}`" for t in other[:8]) + (" …" if len(other) > 8 else ""))
    return labelled


def link_commit(repo: str | None, sha: str) -> str:
    short = sha[:8]
    return f"[`{short}`](https://github.com/{repo}/commit/{sha})" if repo else f"`{short}`"


def link_pr(repo: str | None, pr: int) -> str:
    return f"[#{pr}](https://github.com/{repo}/pull/{pr})" if repo else f"#{pr}"


def ref(repo: str | None, e: Entry) -> str:
    return link_pr(repo, e.pr) if e.pr else link_commit(repo, e.sha)


def bullets(items: list[str], indent: str = "") -> list[str]:
    return [f"{indent}- {x}" for x in items]


def render(entries: list[Entry], head: str, repo: str | None, run_url: str | None, area_list: list[str]) -> str:
    changes = [e for e in entries if not e.is_dependency]
    deps = [e for e in entries if e.is_dependency]
    out: list[str] = []

    out.append(f"Develop CI is green for `{head[:12]}`. Merge this PR into `main` to promote to production.")
    meta = [f"**{len(entries)}** change{'s' if len(entries) != 1 else ''} since `main`"]
    if run_url:
        meta.append(f"[CI run]({run_url})")
    out.append("")
    out.append(" · ".join(meta))
    if area_list:
        out.append("")
        out.append("**Areas touched:** " + ", ".join(area_list))

    review = [(e, note) for e in entries for note in e.sections.get("review notes", [])]
    if review:
        out += ["", "## ⚠️ Worth a closer look", ""]
        out += [f"- {note} ({ref(repo, e)})" for e, note in review]

    if changes:
        out += ["", "## What changed", ""]
        for e in changes:
            out.append(f"### {e.subject}")
            meta_line = ref(repo, e)
            if e.pr and not e.sections and not e.free_text and not e.pr_body:
                meta_line += " — merged pull request; see its description for details"
            out.append(meta_line)
            if e.pr_body:
                body = e.pr_body if len(e.pr_body) <= 6000 else e.pr_body[:6000].rstrip() + "\n\n_… cut, open the PR for the rest._"
                out += ["", "<details><summary>PR description</summary>", "", body, "", "</details>"]
            summary = e.sections.get("summary") or e.free_text
            if summary:
                out.append("")
                out += bullets(summary)
            why = e.sections.get("rationale")
            if why:
                out += ["", "**Why:**"]
                out += bullets(why)
            tests = e.sections.get("tests")
            if tests:
                out += ["", "<details><summary>Tests</summary>", ""]
                out += bullets(tests)
                out += ["", "</details>"]
            out.append("")

    if deps:
        out += ["", "## Dependency updates", ""]
        out += [f"- {e.subject} ({ref(repo, e)})" for e in deps]

    if not entries:
        out += ["", "_No commits between `main` and `develop` yet._"]

    out += ["", "---", "_Generated by `scripts/promote-pr-body.py` from the commit messages; updated on every green develop run._"]
    body = "\n".join(out).rstrip() + "\n"
    if len(body) > MAX_BODY:
        cut = body[: MAX_BODY - 200].rsplit("\n### ", 1)[0]
        body = cut + "\n\n_… truncated (GitHub size limit). See the commit list for the rest._\n"
    return body


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--base", default="origin/main")
    ap.add_argument("--head", default="HEAD")
    ap.add_argument("--repo", help="owner/name for links")
    ap.add_argument("--run-url")
    ap.add_argument("--output", help="write here instead of stdout")
    ap.add_argument("--pr-details", action="store_true",
                    help="fold merged feature PRs' descriptions in (needs gh + --repo)")
    args = ap.parse_args()

    head_sha = git("rev-parse", args.head).strip()
    entries = collect(args.base, head_sha)
    if args.pr_details and args.repo:
        fetch_pr_bodies(entries, args.repo)
    body = render(entries, head_sha, args.repo, args.run_url, areas(args.base, head_sha))
    if args.output:
        with open(args.output, "w", encoding="utf-8") as fh:
            fh.write(body)
    else:
        sys.stdout.write(body)
    return 0


if __name__ == "__main__":
    sys.exit(main())
