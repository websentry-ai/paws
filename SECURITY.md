# Security policy

## Report a vulnerability

Please report security problems privately, not in a public issue:

- On GitHub: open the repository's **Security** tab and choose **Report a vulnerability**.
- By email: hello@getunbound.ai, with "paws security" in the subject.

Tell us what you found, the paws version (`unbound-paws --version`), and the steps to reproduce it. We reply within
3 working days, and we tell you when a fix ships. We credit reporters in the release notes unless you ask us not to.

## Supported versions

Only the latest release gets security fixes. Update with `npm i -g unbound-paws@latest` or
`brew upgrade --cask unbound-paws`.

## Scope

In scope: the `unbound-paws` CLI and hook in this repository, its install script, and its release artifacts.
The hosted portal at paws.getunbound.ai and its API are in scope too; report those the same way.

paws is a guardrail for coding agents, not a sandbox. A way to run a command that a rule should have gated (for
example through an alias or `python -c`) is a known limit, listed in the README's "Not a sandbox" section. Report it
only if it gets past a check the README says paws makes.
