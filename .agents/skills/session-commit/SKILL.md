---
name: session-commit
description: >-
  Commit this session's changes, push to develop, and monitor CI. Accepts
  destination github (default) or gitea. Use when asked for a session commit,
  to commit and push develop, to ship session work to GitHub or Gitea, or to
  commit changes then watch the pipeline. In a linked worktree it also merges
  the worktree's branch into develop. Prefer this over the simple commit
  skill when a develop push or CI monitoring is in scope.
---

# Session Commit

## Destination param

Resolve **once** at the start from the user request:

| User says / args | Destination | Remote name |
|------------------|-------------|-------------|
| (none) / `github` / `origin` | **`github`** (default) | `origin` |
| `gitea` | `gitea` | `gitea` |

Only push that remote. Do not push the other host unless the user separately asks.

Examples that select Gitea: “session commit to gitea”, “push gitea”, `destination=gitea`.
Anything else (or no destination) → GitHub.

## Goals

- Commit **this session's** dirty work on `develop` (services are plain folders
  in this monorepo; there are no submodules or pointer bumps).
- From a linked worktree: land its branch on `develop`, then clean it up.
- Push to the chosen remote, then monitor that host's Actions until done.
- On pipeline failure: diagnose, then **ask before fixing**.

## Non-goals

- Do not promote `develop` → `main` / `master`.
- Do not push the non-selected remote (e.g. skip `gitea` when destination is `github`).
- Do not replace the simple [`commit`](../commit/SKILL.md) skill for local-only commits.

## Repo facts

| Item | GitHub (`origin`) | Gitea (`gitea`) |
|------|-------------------|-----------------|
| Branch | `develop` | `develop` |
| Service folders | `dexFiatController`, `dexTakerController`, `dexMonitor`, `dexUnifiedApi` | same |
| CI workflow | `.github/workflows/ci-cd.yml` | `.gitea/workflows/ci.yml` |
| CI monitor | `gh` CLI — [references/github-ci.md](references/github-ci.md) | Gitea API — [references/gitea-ci.md](references/gitea-ci.md) |
| Creds / auth | `gh` (logged-in GitHub account) | `deploy/provision/gitea/.env.gitea` (`GITEA_URL`, `GITEA_OWNER`, `GITEA_TOKEN`) |

## Workflow checklist

```
Session commit (destination = github|gitea):
- [ ] 0. Resolve destination (default github)
- [ ] 1. Inventory + classify (session vs other) — hard stop if other
- [ ] 2. Commit on develop (linked worktree: commit on its branch, merge develop in)
- [ ] 3. Push <remote> develop
- [ ] 4. Monitor that host's Actions for the pushed SHA
- [ ] 5. On failure: diagnose, ask permission to fix
- [ ] 6. Linked worktree only, after CI passes: remove worktree + branch
```

## 1. Scope classification (hard stop)

Before staging anything:

1. Inventory dirty paths (`git status`, `git diff`).
2. Using **this session's history**, mark each path as session-owned or unrelated (pre-existing dirty work, other features).
3. If any **non-session** changes exist: list them clearly and **ask** whether to include them. Do not proceed until the user answers.
4. Only stage paths the user confirmed (session-only, or session + explicitly included).

## 2. Commit + push on `develop`

First check where you are. If these two differ, this is a linked worktree: use
section 2b instead of the steps below.

```bash
git rev-parse --path-format=absolute --git-dir --git-common-dir
```

1. Check out `develop` (track `<remote>/develop` if needed).
2. Stage with `git add <specific-paths>`. Avoid `git add -A` unless the whole dirty tree is in scope.
3. Commit with a conventional message (see Message template). Match the message to the staged diff; one commit may span `commons` and several service folders.
4. Push: `git push <remote> develop` where `<remote>` is `origin` or `gitea` (lefthook blocks only `main`/`master`).
5. Do not push `main`/`master`. Do not push the non-selected remote.

## 2b. From a linked worktree

`develop` is normally checked out in the main checkout, so do not check it out
here. Merge it into the worktree's branch and push that to `develop`. Do not
touch the main checkout: other sessions may be working there.

1. Stage and commit on the current branch (steps 2 and 3 above).
2. `git fetch <remote>`, then list what will land:
   `git log --oneline <remote>/develop..HEAD`. If it holds commits that are not
   from this session or this branch's task, **ask** before continuing.
3. `git merge --no-edit <remote>/develop`. On conflicts: **stop**, show the
   conflicting files and **ask** how to resolve them.
4. If the merge brought in new commits, re-run the tests for the affected folders.
5. `git push <remote> HEAD:develop`. If it is rejected because `develop` moved,
   repeat from step 2. Never force.

### Cleanup (only after CI passes, or no run is expected)

Keep the worktree if CI failed; the fix happens there.

1. `git fetch <remote>` and confirm that
   `git merge-base --is-ancestor HEAD <remote>/develop` succeeds.
2. Run `git status --short --ignored`. `git worktree remove` silently deletes
   ignored files. Rebuildable ones (`node_modules`, `dist`) are fine; for
   anything else, such as a `.env`, **ask** first.
3. Keep the worktree and say so if another session or a running process uses
   it, or if the app running this session manages it.
4. From the main checkout: `git worktree remove <path>` (never `--force`), then
   `git branch -D <branch>`. `-D` is safe only because step 1 passed; `-d` can
   refuse when the local `develop` is behind. Never delete `develop` or `main`.
5. Tell the user if the main checkout's `develop` is now behind (`git pull --ff-only`).

## 3. Monitor pipeline

After the push, monitor **only** the destination host:

- **github** → [references/github-ci.md](references/github-ci.md) (`gh run list` / `gh run watch`).
- **gitea** → [references/gitea-ci.md](references/gitea-ci.md) (API + `.env.gitea`). Never print `GITEA_TOKEN`.

Find the run for branch `develop` and the pushed `head_sha`. Poll until completed. Report conclusion, per-job results, and the run URL.

**paths-ignore:** Both workflows ignore `.agents/**` (and other listed paths). If the push only touches ignored paths, there may be **no new run** — report that explicitly and treat as success (do not poll forever).

## 4. On failure: diagnose, then ask

1. Fetch failed job logs (destination reference).
2. Summarize the root cause for the user.
3. **Stop and ask for permission to fix.** Do not auto-patch or re-push without approval.
4. After approval: fix, then repeat this skill's commit/push/monitor loop for the fix (same destination).

## Safety

- Never commit secrets (`.env`, credentials, tokens). Warn if asked to include them.
- Respect lefthook / gitleaks; do not use `--no-verify` unless the user explicitly overrides.
- Never force-push.
- Prefer `git add <file>` over blanket adds.
- Do not amend commits you did not create in this session, and do not amend if already pushed.

## Message template

Adapt `Co-authored-by` to the **current agent** (examples below). Subject: imperative, ≤72 chars, no trailing period. Wrap body at 72 chars. Prefer `git commit -F` / HEREDOC so newlines are literal.

The body is not just for `git log`: CI builds the **develop → main promote PR
description** from it (`scripts/promote-pr-body.py`). Summary and Rationale
become the PR's "What changed", `Review notes:` goes to a "Worth a closer
look" list at the top, and Tests is folded away. Write for the reviewer
deciding whether to ship to prod:

- **Summary**: plain, everyday language about what is different for the
  system or its users ("the offers list now shows how many offers match"),
  not a file list or function names. 1–4 bullets.
- **Rationale**: why it was needed: the problem, incident or goal.
- **Review notes** (optional, omit when nothing applies): what deserves a
  human look before prod: DB migrations, config/env or secret changes,
  deploy/CI behaviour, prod data effects, risky edge cases, follow-ups left
  open. One short bullet each.
- Keep the section headers exactly `Summary:`, `Rationale:`,
  `Review notes:`, `Tests:` (the parser keys on them), bullets as `- `.

```
<type>(<scope>): <short summary>

Summary:
- <what changed, in plain language>

Rationale:
- <why>

Review notes:
- <what a reviewer should look at before prod; omit section if none>

Tests:
- <command or "not run (reason)">

Co-authored-by: <Agent> <<email>>
```

Co-authored-by examples:

- Cursor: `Cursor <cursoragent@cursor.com>`
- Codex: `Codex <codex@openai.com>`
- Claude: `Claude <noreply@anthropic.com>`
- OpenCode: `OpenCode <opencode@opencode.ai>`

Use the identity that matches the harness running this skill, unless the user specifies otherwise.

## Output

When finished, report:

- Destination used (`github` / `gitea`) and remote (`origin` / `gitea`)
- Commit SHA(s) on `develop` and push result
- If run from a worktree: branch merged, and whether the worktree was removed or kept (why)
- Pipeline: run URL, conclusion (or “no run — paths-ignore”)
- If failed: diagnosis + explicit ask for permission to fix
