# go-imap with our patch

`go-imap/` is [`github.com/emersion/go-imap/v2`](https://github.com/emersion/go-imap) v2.0.0-beta.10 (MIT license, in the folder) with `go-imap.patch` applied, without its tests, sample programs and CI files. `go.mod` uses it in place of the release with a `replace` line.

## What the patch does

- **Before the login, only the commands for the login are read.** The others are skipped and refused.
- **A search has at most 100 `NOT`, `OR` and brackets.** A mail app uses a few.
- **Literals count towards the size of a command.** The message of an `APPEND` does not: it has its own limit.

## Changing it

1. Edit the files in `go-imap/`.
2. Write the patch again: `./internal/third_party/check.sh update`.
3. `make library-check` proves that the folder is the release (without those files) plus the patch, and nothing else. It runs in CI.

Do not format or tidy up the copy: the patch has to stay small enough to read.

## A new version of go-imap

The `replace` line names the version, so another version in `go.mod` is used **without** the patch, and the tests in `internal/imapserver/limits_test.go` fail. Change the version in `check.sh`, copy the new release here, apply the patch and change the `replace` line. When the library has these limits itself, delete this folder and the `replace` line.
