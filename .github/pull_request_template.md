## Summary

<!-- What does this PR do and why? -->

## Changes

-

## Environment

- **OS:** <!-- e.g. macOS 15, Ubuntu 24.04, Windows 11 -->
- **Go version:** <!-- e.g. 1.27.4 (run `go version`) -->
- **BunMail version:** <!-- e.g. 0.14.0 -->
- **PostgreSQL version:** <!-- e.g. 16 -->
- **Docker:** <!-- yes/no -->

## Test Plan

- [ ] `make check` passes (format, lint, vet, tidy, race tests with the coverage gate, YAML, govulncheck)
- [ ] New or changed behaviour has a test; a bug fix has a test that fails on the old code
- [ ] Tested with a real mail app (Apple Mail, Thunderbird, Outlook), if it touches IMAP behaviour
- [ ] Tested on Docker (`docker compose up`), if applicable

## Docs

- [ ] Changelog fragment added with `make changelog-new` (`changie new`) in `.changes/unreleased/`, or the PR has the `skip-changelog` label (internal-only)
- [ ] Affected docs updated (`README.md`, `ARCHITECTURE.md`, `THREAT_MODEL.md`, `docs/plan.md`, IMAP feature list)
- [ ] New or changed env vars listed in `.env.example` and the docs, with default and bounds

## Related Issues

<!-- Link any related issues: Fixes #123, Closes #456 -->
