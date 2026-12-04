# Security policy

## Report a vulnerability

Please report security problems privately, not in a public issue. Email engg@unboundsecurity.ai with "paws security" in
the subject.

Tell us what you found, the paws version (`unbound-paws --version`), and the steps to reproduce it. We reply within
3 working days, and we tell you when a fix ships. We credit reporters in the release notes unless you ask us not to.

## Supported versions

Only the latest release gets security fixes. Update the way you installed: run
`curl -fsSL https://paws.getunbound.ai/install.sh | bash` again, `npm i -g unbound-paws@latest`, or
`brew upgrade --cask unbound-paws`.

## Verify a release

Release archives are listed in `checksums.txt`, which the release workflow signs with Sigstore keyless signing
(`checksums.txt.sigstore.json`). Each archive also has a GitHub build provenance attestation. The install script
checks the signature when `cosign` is installed. To check by hand with `cosign verify-blob` and
`gh attestation verify`, see [docs/releases.md](docs/releases.md#signatures-and-provenance).

## Scope

In scope: the `unbound-paws` CLI and hook in this repository, its install script, and its release artifacts.
The hosted portal at paws.getunbound.ai and its API are in scope too; report those the same way.

paws is a guardrail for coding agents, not a sandbox. A way to run a command that a rule should have gated (for
example through an alias or `python -c`) is a known limit, listed under "It isn't a sandbox" in
[What paws guarantees](https://paws.getunbound.ai/docs#what-paws-guarantees). Report it only if it gets past a check
the docs say paws makes.
