---
name: ship
description: Take a bunmail-mailbox GitHub issue (or an approved change) from plan to merged PR using this repo's workflow - plan first, branch, Go gates (make check), changie fragment and docs, PR template, CI watch, squash-merge, cleanup. Use when the user asks to work on, fix, ship, or "go" on an issue number, or to open and merge a PR for bunmail-mailbox.
---

# /ship: issue to merged PR (bunmail-mailbox)

Follow these steps in order. Never skip step 1.

## 1. Investigate, then plan, then WAIT

- Read the issue: `gh issue view <N>`. Re-verify every claim against the current code and `docs/plan.md`; issues can be stale.
- Investigate read-only: trace the real code path, and run any tool that settles a fact instead of assuming it (for example, check go-imap v2's docs or source for how a command behaves).
- Present a plan: what changes and why, files to touch, decisions the user must make (with a recommendation), risks, and how it will be verified.
- **Stop and wait for approval before editing anything.** If the approved plan turns out to be wrong mid-work, stop and re-plan with the user.

## 2. Branch from a fresh main

```bash
git checkout main && git pull --ff-only && git checkout -b <type>/<N>-<slug>
```

## 3. Implement

- Follow CLAUDE.md: package layout, wrapped errors, context everywhere, security and logging rules, no em or en dashes anywhere.
- Every behaviour change gets a test. For a bug fix, prove the test catches it: run it against the old code and confirm it fails.
- New table or column: add a migration in `migrations/`, read the SQL, and run it against the local test database.
- No new dependency without the user's approval.

## 4. Run the gates

```bash
make check                    # fmt-check, lint, vet, tidy-check, race tests + coverage gate, yaml-check, vuln, deadcode (advisory)
```

This mirrors CI (`.github/workflows/ci.yml` and `security.yml`); `make help` lists the single gates. All must pass. Fix the cause; never weaken a gate, lower a coverage threshold or add a `//nolint` without asking (a `//nolint` needs the linter name and a reason). Integration tests need the local PostgreSQL (`docker ps`).

The lefthook hooks (`make hooks`) run the same checks on commit and push; never bypass them.

For IMAP behaviour, also connect a real client (Thunderbird or Apple Mail) to the local server and check the changed command works.

## 5. Docs in the same commit

- **Changelog fragment** (never edit `CHANGELOG.md` by hand; it is generated at release):

  ```bash
  go tool -modfile=tools.mod changie new --interactive=false --kind <Added|Changed|Deprecated|Removed|Fixed|Security> --body "<one sentence, user facing>" --custom Issue=<N>
  ```

  This writes `.changes/unreleased/<Kind>-<time>.yaml`; commit it with the change. CI's `changelog` job fails a PR that touches `cmd/`, `internal/`, `migrations/`, `go.mod` or `Dockerfile` without a new fragment. For an internal-only change (tests, CI, refactor with no user-visible effect), skip the fragment and add the `skip-changelog` label instead.
- `docs/plan.md` when a decision or the feature list changes; `ARCHITECTURE.md` and `THREAT_MODEL.md` when the structure or a mitigation changes; `.env.example` and the docs for env vars; `README.md` when setup or features change.

## 6. Commit, push, open the PR

- Conventional commit with a "why" body and `Closes #<N>`.
- Never `--no-verify`.
- Open the PR with the repo template (`.github/pull_request_template.md`): Summary, Changes, Environment, Test Plan, Docs, `Closes #<N>`.

## 7. Watch CI, then merge

```bash
gh pr checks <PR> --watch --interval 30
```

- Run the watch in the background and wait for the notification; don't poll.
- If anything is red, stop and show the failure. Don't merge.
- When all green and the user has asked to merge: squash-merge with title `<subject> (#<issue>)`.

## 8. Clean up and report

Only after `gh pr view <PR> --json state --jq .state` prints `MERGED`:

```bash
git checkout main && git pull --ff-only
git push origin --delete <branch> && git branch -D <branch>
gh issue view <N> --json state
```

Report what shipped, what was verified, anything found but left out of scope (offer an issue for it), and the next suggested issue.
