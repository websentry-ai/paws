<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/assets/banner-dark.svg">
  <img alt="A trail of paw prints" src="docs/assets/banner-light.svg" width="100%">
</picture>

<h1 align="center">paws</h1>

<p align="center"><strong>Teach your agents the house rules.</strong></p>

<p align="center">
  <a href="https://github.com/websentry-ai/paws/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/websentry-ai/paws?color=7b56fa&label=release"></a>
  <a href="LICENSE"><img alt="License: Apache-2.0" src="https://img.shields.io/badge/license-Apache--2.0-7b56fa"></a>
</p>

<p align="center">
  <a href="https://paws.getunbound.ai/docs">Docs</a> ·
  <a href="https://paws.getunbound.ai/catalog">Catalog</a> ·
  <a href="https://github.com/websentry-ai/paws/releases">Releases</a>
</p>

paws makes your AI coding agent check your team's rules before it acts. You tie a skill
(humanizer, a TDD skill, your team's AWS rules) to an action: a commit, a PR, a Slack message,
an S3 bucket. When the agent tries that action without the skill loaded, paws stops the call
once and names the skill. The agent loads it and tries again, and the retry goes through.

paws is a small local hook for Claude Code and Codex CLI. It never rewrites a tool call, and the
check that decides each call never uses the network. It is free and Apache-2.0, and you need no account.

## Install

macOS and Linux:

```bash
curl -fsSL https://paws.getunbound.ai/install.sh | bash
```

Windows PowerShell:

```powershell
irm https://paws.getunbound.ai/install.ps1 | iex
```

Windows CMD:

```bat
curl -fsSL https://paws.getunbound.ai/install.cmd -o install.cmd && install.cmd && del install.cmd
```

Or with a package manager:

```bash
brew install --cask websentry-ai/tap/unbound-paws        # macOS
npm i -g unbound-paws                                    # macOS, Linux and Windows
```

Then turn it on:

```bash
unbound-paws init     # pick the agents (Claude Code, Codex) and this repo or every repo
unbound-paws login    # optional: pick skills in the browser, for every laptop
```

## How it works

Add a pack from the [catalog](https://paws.getunbound.ai/catalog), then ask your agent for a commit:

```bash
unbound-paws add writing   # humanizer before PR bodies, commits and MCP sends
```

```
agent runs `git commit ...`        → paws denies once and names the "humanizer" skill
agent loads humanizer and retries  → the commit goes through
```

Your own rules are markdown files in `.paws/`. See [Writing rules](https://paws.getunbound.ai/docs/writing-rules),
or ask the agent to write one with the [paws skill](https://paws.getunbound.ai/docs/paws-skill).

## Learn more

- [Docs](https://paws.getunbound.ai/docs): quickstart, how the gate works, packs, the portal, the CLI and the FAQ
- [Install, update and uninstall](docs/install.md): every install path, Codex CLI, `unbound-paws update` and troubleshooting
- [Trusting a repo's rules](docs/trust.md): why a cloned repo's `.paws/` rules stay off until you run `unbound-paws trust`
- [Rule reference](docs/rules.md), [catalog format](docs/catalog.md) and [what paws records and sends](docs/telemetry.md)
- [Contributing](CONTRIBUTING.md) and [Security](SECURITY.md)

## License

The CLI, the hook, the rule format and the skills in `catalog-skills/` are [Apache-2.0](LICENSE). Third-party skills
in the catalog keep their own licences.
