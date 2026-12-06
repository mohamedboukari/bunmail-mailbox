# Security policy

bunmail-mailbox stores private mail and passwords, so we take reports seriously and handle them privately.

## Reporting a vulnerability

**Please do not open a public issue, discussion or pull request for a security problem.**

Report it through GitHub's private vulnerability reporting: go to the repository's **Security** tab and choose **Report a vulnerability** ([direct link](https://github.com/mohamedboukari/bunmail-mailbox/security/advisories/new)). Only the maintainers can see the report.

Please include:

- what an attacker can do, and what they need first (network access, an account, a BunMail key, ...)
- the affected version or commit
- steps to reproduce, ideally a minimal proof of concept
- any suggested fix

What to expect:

- An acknowledgement within 3 working days.
- A first assessment (confirmed or not, severity) within 10 working days.
- A fix developed in a private advisory, a release, then a published GitHub Security Advisory with a CVE request. We credit reporters who wish to be named.

Please give us a reasonable time to ship a fix before any public disclosure; we aim for 90 days at most and will keep you informed.

## Supported versions

The project is pre-1.0. Only the latest released minor version receives security fixes; upgrade to it before reporting if you can.

| Version         | Supported |
| --------------- | --------- |
| latest `0.x`    | Yes       |
| older `0.x`     | No        |
| unreleased main | Best effort |

bunmail-mailbox requires BunMail 0.14.0 or later. A vulnerability in BunMail itself belongs in [BunMail's own advisories](https://github.com/mohamedboukari/bunmail/security/advisories/new).

## Scope

In scope: this repository's code, its release artifacts (binaries, the `ghcr.io/mohamedboukari/bunmail-mailbox` image) and its CI workflows. The threats we design against are listed in [THREAT_MODEL.md](THREAT_MODEL.md).

Out of scope: findings that need an already compromised host or BunMail admin key, missing hardening with no demonstrated impact, and denial of service through raw volume that a reverse proxy or firewall should absorb.

## Verifying releases

Every release archive and container image carries a GitHub build provenance attestation. Verify an image with:

```bash
gh attestation verify oci://ghcr.io/mohamedboukari/bunmail-mailbox:<version> --owner mohamedboukari
```

and an archive with `gh attestation verify <file> --owner mohamedboukari`.
