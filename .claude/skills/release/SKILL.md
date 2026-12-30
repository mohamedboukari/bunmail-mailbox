---
name: release
description: Cut a bunmail-mailbox release - pre-flight checks, a changelog PR (changie batch + changie merge), then tag vX.Y.Z and push the tag, verify the GoReleaser run, the GitHub Release and the attested GHCR image. Use when the user asks to release, cut, tag or publish a new bunmail-mailbox version.
---

# /release: cut a version (bunmail-mailbox)

Releases are tag driven: pushing `vX.Y.Z` runs `.github/workflows/release.yml` (GoReleaser builds the linux amd64/arm64 archives and the `ghcr.io/mohamedboukari/bunmail-mailbox` image, then `actions/attest` signs build provenance for both). The release notes are changie's `.changes/X.Y.Z.md`; the workflow refuses a tag without that file.

Follow the steps in order and stop on anything unexpected.

## 1. Pre-flight

```bash
git checkout main && git pull --ff-only
git status --short                       # must be empty
gh run list --branch main --limit 5      # CI, Security, CodeQL green on the head commit
ls .changes/unreleased/                  # the fragments that will ship
make check
```

- Pick the version with the user. Pre-1.0: Added, Changed, Deprecated and Removed bump the minor, Fixed and Security the patch (`go tool -modfile=tools.mod changie batch auto --dry-run` shows what changie would pick; it prints a `v` prefix, but always pass the bare number `X.Y.Z` to `changie batch` so the heading reads `[X.Y.Z]`).
- Confirm nothing in the fragments needs an upgrade note (new required env var, migration, breaking behaviour). If it does, add it to the version file in step 2.

## 2. Changelog PR

```bash
git checkout -b chore/release-X.Y.Z
go tool -modfile=tools.mod changie batch X.Y.Z    # writes .changes/X.Y.Z.md, removes the fragments
go tool -modfile=tools.mod changie merge          # regenerates CHANGELOG.md from the header and all versions
```

- Read `.changes/X.Y.Z.md` and `CHANGELOG.md`; edit `.changes/X.Y.Z.md` (not `CHANGELOG.md`) for wording or upgrade notes, then re-run `changie merge`.
- Commit `docs: release X.Y.Z changelog` (no em or en dashes, conventional commit), push, open a PR with the `skip-changelog` label, wait for green CI and merge it (squash).

## 3. Tag and push the tag

```bash
git checkout main && git pull --ff-only
test -f .changes/X.Y.Z.md                         # the release PR is in
git tag -a vX.Y.Z -m "vX.Y.Z"
git push origin vX.Y.Z
```

Never move or delete a pushed tag; if a release fails after the tag, fix forward with the next patch version.

## 4. Verify

```bash
gh run list --workflow release.yml --limit 1
gh run watch <run-id> --exit-status              # in the background; wait for the notification
gh release view vX.Y.Z                            # 2 archives + checksums.txt; the workflow's last step compared the notes with .changes/X.Y.Z.md
gh attestation verify oci://ghcr.io/mohamedboukari/bunmail-mailbox:X.Y.Z --owner mohamedboukari
echo "exit $?"                                    # must be 0 (the command can print nothing when piped)
docker run --rm ghcr.io/mohamedboukari/bunmail-mailbox:X.Y.Z -version   # prints X.Y.Z
```

Also verify one archive: `gh release download vX.Y.Z -p '*linux_amd64.tar.gz' && gh attestation verify bunmail-mailbox_X.Y.Z_linux_amd64.tar.gz --owner mohamedboukari`.

## 5. Report

Report the version, the release URL, the attestation result, the notable changes and any upgrade action operators must take.
