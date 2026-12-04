# paws

**Skills that actually fire.**

You install a skill (humanizer, a TDD skill, your team's AWS rules) and your
coding agent decides on every turn whether it's relevant enough to load.
Often it decides no: the PR body goes out with the AI tells, the tests get
skipped, the bucket gets created without tags. Installed is not applied.

paws is a small local hook for your coding agent that fixes that one thing. When a
bound action is about to run (a commit, a PR, a Slack send, an S3 bucket),
paws checks the session transcript for the skill. If it isn't loaded, the call
is denied once with a message naming the skill; the agent loads it and
retries, and the retry goes through. Husky, for agents.

paws guarantees the skill was loaded; the skill governs the behaviour. The
hook never rewrites tool input or reads tool output, and the gate that decides
each tool call never calls the network.

Apache-2.0 · no account · Claude Code and Codex CLI.

## Quickstart

```bash
curl -fsSL https://paws.getunbound.ai/install.sh | bash   # installs ~/.local/bin/unbound-paws
unbound-paws init                                         # asks which agents (Claude Code, Codex) and where
unbound-paws add writing                                  # humanizer before PR bodies, commits and MCP sends
```

The project is paws; the command is `unbound-paws`. You can also install it with
`npm i -g unbound-paws` (macOS, Linux, Windows) or
`brew install --cask websentry-ai/tap/unbound-paws` (macOS). To remove it, see
[Uninstall](#uninstall).

Now ask Claude Code for a commit or a PR. You'll see:

```
agent runs `git commit ...`  → paws denies once:
  paws (rule humanizer-commit): this needs the "humanizer" skill. Load or read it
  (~/.claude/skills/humanizer/SKILL.md), then run the command again.
agent invokes humanizer, retries → the commit goes through, humanized
```

Dry-run any action without a session:

```bash
unbound-paws explain 'gh pr create --fill'
```

### Codex CLI

```bash
unbound-paws init --agent codex --global   # ~/.codex/hooks.json: Codex asks you to trust it once
unbound-paws init --agent codex            # this repo's .codex/hooks.json: trusted in each repo
unbound-paws init --agent claude,codex     # both, without the questions
```

Codex runs a new hook only after you trust it: start Codex, run `/hooks` and trust the paws hook. The same rules
apply. Codex has no Skill tool, so a deny names the skill's `SKILL.md` and Codex reads it; that read is the load.
`apply_patch` counts as a `Write` (new file) or `Edit` of each file it touches. Skills paws installs (`add`, the
portal, `unbound-paws skill`) are copied into `.agents/skills` too once the Codex hook is in place.
`unbound-paws scan` reads Claude Code sessions only.

## Packs

```bash
unbound-paws search aws            # search the catalog (or browse paws.getunbound.ai/catalog)
unbound-paws add writing           # install for you (~/.paws, ~/.claude/skills)
unbound-paws add --project writing # install into this repo, to commit for the team
unbound-paws list                  # what's installed, how often each binding fired
unbound-paws ui                    # all of that as a local page
unbound-paws remove writing
```

`unbound-paws add` installs the bindings and the skills they require. The catalog
lives on the paws server, so `add` and `search` need the network: each skill is
downloaded from it and refused unless its files hash to the pinned content hash.
A copy paws installed and you edited stays as you left it, and its rules still apply.
If you already have your own skill by the same name in a folder an agent loads, paws
installs neither that skill nor the rules that need it, and says so. Rename or remove
yours, then run `add` (or `sync`) again. The portal works the same way.
See [docs/catalog.md](docs/catalog.md).

## Your own rules

A rule is a markdown file in `.paws/` (repo) or `~/.paws/` (you). It takes
effect on the next tool call. A repo's `.paws/` rules run only once you trust the
repo (see [Trusting a repo's rules](#trusting-a-repos-rules)).

```markdown
---
name: humanizer-pr
event: pre-tool
matcher:
  tool: Bash
  command_regex: (^|[;&|\n])\s*gh\s+pr\s+(create|edit)\b
action:
  type: require-skill
  skill: humanizer
---
PR titles and bodies read like a person wrote them.
```

Or ask Claude Code: "always load humanizer before I open a PR". Run
`unbound-paws skill` (or `unbound-paws skill --global`) once to install the `paws` skill: it
knows the format and checks its work with `unbound-paws explain`. Re-run it after an
upgrade to get the current version.

| | |
|---|---|
| events | `pre-tool`, `pre-commit`, `pre-push`, `session-start` |
| matcher | `tool` (names, `mcp__server__*`), `command_regex`, `file_glob`, `mcp_action` (`send`, `create`, `update`, `delete`) |
| when | `dependency:PKG`, `repo-marker:PATH`, `new-file`, `no-edit-matching:GLOB`, `agent-count>N` |
| action | `require-skill`, with `on_miss: digest` to send the skill's rules in the deny |

MCP calls match by server and by what the call does, so one rule covers
every Slack tool that sends:

```yaml
matcher:
  tool: mcp__slack__*
  mcp_action: send      # send, create, update or delete
```

The full reference: [docs/rules.md](docs/rules.md).

### Trusting a repo's rules

A repo's own rules can block every tool call with their own text and add text to the agent's context at session
start. So, as Claude Code and Codex do for a repo's own hooks, paws runs a repo's `.paws/` rules only once you trust
the repo. Your own rules (`~/.paws`) and the portal's need no trust.

In a repo you haven't trusted, none of its rules run. Each session start shows you one line, never one per tool call,
and the line holds no text from the repo:

```
paws: this repo has 3 rules that are off until you trust it. Run `unbound-paws trust` in your terminal.
```

```bash
unbound-paws trust            # list this repo's rules (name, event, matcher, action, messages, digest text), ask y/N
unbound-paws trust ../other   # another repo
unbound-paws untrust          # turn them off again
unbound-paws explain ls       # counts the rules that are off; names them only once you trust the repo
```

Trust is per repo folder (the repo root's real path, or the folder holding `.paws/` outside a git repo or under a
home folder that is itself a git repo), kept in
`~/.paws/trusted.json` (0600). `trust` lists the rules of every `.paws/` folder in the repo, since trusting the repo
turns them all on; a nested repo (a submodule or a clone inside it) is its own repo and needs its own trust. paws never loads a `.paws/` whose real path is in `.git` or under `node_modules`, or one inside another `.paws/`
(such as `.paws/skills/x/.paws/`). Once you trust a repo, later edits to its rules run without asking again, as with
Claude Code's folder trust: review rule changes like any other code you pull. `unbound-paws init` and
`unbound-paws add --project` in a terminal trust the repo you run them in, since you are setting paws up there.
When the repo already has rules (other than the ones `add` just wrote), they list them and ask first, as `trust` does;
`init --global` trusts nothing. Without a terminal, `add --project` says the rules it added are off until you trust.

The limits: `trust` and `untrust` refuse to run without a terminal or inside an agent's command (`CLAUDECODE`, or Codex's
`CODEX_THREAD_ID` or `CODEX_SANDBOX`, is set). The hook denies an agent's command that names paws and `trust` or
`untrust` together, however it is wrapped, and an agent's write to `~/.paws/trusted.json` (a Bash redirect, `tee`,
`cp`, `mv` or `sed -i`, or the Write and Edit tools). These are speed bumps for an agent that follows instructions,
not a boundary: an agent with a shell can still write that file in a way paws doesn't recognize, or edit the rules
themselves.

## What paws does and doesn't do

- **Local only.** The hook reads rule files and the session transcript and
  writes `~/.paws/audit.log`. Nothing leaves the machine unless you run
  `unbound-paws login` ([docs/telemetry.md](docs/telemetry.md)).
- **A repo's rules need your trust.** A cloned repo's `.paws/` rules stay off until you run `unbound-paws trust`
  there ([above](#trusting-a-repos-rules)).
- **Fails open.** A rule that doesn't parse is skipped with a one-line
  notice; an internal error allows the call.
- **Per context window.** A skill counts as loaded when it was invoked in the
  last 20 turns. A turn is one message you send and everything Claude does to
  answer it, however many tool calls that takes. After a compaction its text
  is gone, so the next gated call denies once more.
- **Not a sandbox.** Regex rules match command text, not shell semantics.
  A gate makes an agent that follows instructions load the skill; it doesn't
  stop an adversary. The hook runs `unbound-paws gate` from your PATH, so a
  repo whose `.claude/settings.json` sets `env.PATH` could swap it out in that
  repo; review `.claude/settings.json` like you review `.paws/`.

## Portal (optional)

Nothing leaves the machine until you run `unbound-paws login`.

```bash
unbound-paws login              # confirm a code in the browser; saves ~/.paws/credentials.json
unbound-paws sync --dry-run     # print exactly what the next upload holds, send nothing
unbound-paws sync               # upload and pull settings now
unbound-paws scan --dry-run     # count past Claude Code sessions' tool calls against the catalog; print, send nothing
unbound-paws login --scan       # log in, then send those counts so the portal picks skills on day one
unbound-paws logout             # forget the token and remove the portal's rules
```

What leaves the machine once you are logged in:

- counts: each time a rule fired, its skill and verdict, and whether the
  skill was already loaded;
- the commands Claude ran, with secrets redacted by paws's patterns and the
  gitleaks ruleset ([how](docs/telemetry.md#redaction)) and cut to 4,096 bytes;
- MCP calls: server, tool and action class (send, create, update, delete);
- tool actions as a short key, such as `git commit`, `gh pr create`,
  `edit migrations/**` or `DELETE`;
- file paths relative to the repo root (a path outside the repo is left out);
- the names of your installed skills and the paws rules in scope.

Never prompts, replies, file contents, tool output, absolute paths or session
ids. Field by field: [docs/telemetry.md](docs/telemetry.md#portal-upload).

`unbound-paws scan` sends counts only: how many past tool calls each catalog skill's triggers matched, never the
calls ([docs/telemetry.md](docs/telemetry.md#history-scan)).

When: from the async hooks that run when you send Claude a message and when
Claude finishes a turn, at most every 5 minutes (`PAWS_SYNC_INTERVAL`); in the
background when a session starts, at most once a minute; on `unbound-paws sync`;
and once at `unbound-paws login`. No paws process runs between hooks, so a
laptop where nobody is using Claude sends nothing.

Settings come down from the portal: the skills you turn on in the browser
and the actions each one runs before. Each upload checks for a change, and
between uploads the same hooks ask for the settings' hash alone at most every
30 seconds (`PAWS_CHECK_INTERVAL`). A skill you turn on in the browser usually
reaches the laptop within a turn of your next message, since the check runs in the
background, or at once with `unbound-paws sync`. paws then writes them as rule files
under `~/.paws/portal/`. Each skill installs into `~/.claude/skills` from the
paws server, pinned to a github.com repo at a commit and refused unless its files
hash to the config's content hash.
A skill's rules are written only once the skill is installed; a skill
directory you wrote or edited is never replaced. The gate itself stays
offline: it reads those files like any other rule, and a tool call is never
held up by the network. A pack binding the portal also sets (same skill, same
action, same trigger) gives way to the portal's copy, so one call gets one deny;
it gates again only while the portal's skill isn't installed. `unbound-paws logout`, or a login revoked in the portal,
removes those rules.

`unbound-paws login` uses `https://paws-api.getunbound.ai`. An agent can't log
in: with `CLAUDECODE`, `CODEX_THREAD_ID` or `CODEX_SANDBOX` set, login refuses
and asks you to run it in your own terminal. Only
`unbound-paws login --api <url>` logs in to another portal: login ignores
`PAWS_PORTAL_API`, so a pasted variable can't send it to another server, and
it asks first (`[y/N]`, refused without a terminal) unless the portal is on
this machine. The address must be https; plain http is accepted only for `localhost`,
`127.0.0.1` or `::1`, with a warning. Once logged in, every command (`add`
and `search` too) uses that portal; not logged in, `add` and `search` use
`https://paws-api.getunbound.ai` and ignore `PAWS_PORTAL_API` too. You confirm the code in your own
signed-in browser. If the laptop is already logged in to another account or
another portal, or holds a `credentials.json` paws can't read, login asks
before it replaces it (`[y/N]`); without a terminal it refuses, and
`unbound-paws logout` then `unbound-paws login` switches on purpose. The new
login is saved first; then the old one is logged out of its portal.

## Install details

```bash
curl -fsSL https://paws.getunbound.ai/install.sh | bash   # install or upgrade
unbound-paws init                 # on a terminal: pick the agents and this repo or every repo
unbound-paws init --project       # Claude Code, this repo (or this folder, outside a repo): the default without a terminal
unbound-paws init --global        # every repo for this user (~/.claude/settings.json)
```

On a terminal, `init` asks which agents to set up (the ones found on this machine are ticked) and where, and
`uninstall` asks the same. Any flag skips the questions: `--agent claude|codex` (repeat it or use a comma list),
`--project`, `--global` or `--settings <path>`. Without a terminal, as for an agent or CI, nothing is asked.

`install.sh` downloads the release archive for your OS and CPU from GitHub,
checks it against the release's `checksums.txt`, installs it as
`~/.local/bin/unbound-paws` (where Claude Code's own installer puts `claude`)
and, if that folder isn't on your PATH, adds it in your shell's rc file. It
doesn't touch Claude Code's settings. `bash -s 0.3.1` installs a given version.

`npm i -g unbound-paws` gives the same command: the package downloads and
checks the same binary, and on macOS and Linux puts it in place of its Node
launcher. Upgrade with `npm i -g unbound-paws@latest`. The Homebrew cask
(`brew install --cask websentry-ai/tap/unbound-paws`) installs the signed and
notarized macOS binary; upgrade with `brew upgrade --cask unbound-paws`.

`unbound-paws update` does the right one for you. It finds how the `unbound-paws` your shell runs was installed:
under Homebrew's `Caskroom` it runs `brew upgrade --cask unbound-paws`, under an npm prefix it runs that prefix's
`npm install -g unbound-paws@latest` (on Windows it asks you to run that yourself, since npm can't replace a running
`paws.exe`), and anything else (install.sh, `PAWS_INSTALL_DIR`, a copied binary) it replaces
in place with the latest release, checked against `checksums.txt` as install.sh does. It says when another
`unbound-paws` later on your PATH stays at its old version. After the update, the new version refreshes the hook's copy
in `~/.paws/bin` and rewrites paws's hook entries (your user settings, and this repo's) if their shape changed, keeping
your rules, trust and login. paws keeps no list of the other repos set up with `init`, or of hook files named with
`--settings`: run that `unbound-paws init` again to give them new hook entries.
`update --check` only compares versions. Run it yourself, in a terminal: it refuses an agent's command, and the hook
denies an agent's `unbound-paws update`. A source build says to rebuild from source instead.

Each hook runs `unbound-paws gate`: the native binary, a few milliseconds per
tool call, no npm or network. A project and a `--global` registration are the
same line, so Claude Code runs it once. When `init` runs from somewhere that
won't last (npx, a source build), it copies the binary to `~/.paws/bin/paws`
and registers `"$HOME/.paws/bin/paws" gate` instead. From source:
`go build -o paws ./cmd/paws && ./paws init`.

On macOS and Linux the registered `unbound-paws gate` starts with a check for the binary, so a teammate who opens a
committed repo without paws gets "paws is not installed; install it with npm i -g unbound-paws (or see
https://paws.getunbound.ai)" instead of a vague hook error. For `PreToolUse` the call is blocked (exit 2); the other
events only show the message. The copied `"$HOME/.paws/bin/paws" gate` and Windows keep the plain command: the
install hint would not create that file, and the check needs `sh`.

Upgrading from 0.3.0: install with the line above, then run `unbound-paws init`
(and `init --global` if you used it) once; it replaces the old
`PAWS_MANAGED=1 …` hook entry. `init` no longer installs the paws skill: run
`unbound-paws skill` if you want it. From 0.1 or 0.2: also run
`unbound-paws add <pack>` for each installed pack.

`$PAWS_HOME`, when set to an absolute path, replaces `~/.paws`. Claude Code
passes a settings file's `env` to hooks, so a repo's `.claude/settings.json`
can set it; review `.claude/settings.json` like you review `.paws/`.

### Uninstall

```bash
unbound-paws uninstall                          # removes everything paws added, after listing it and asking
unbound-paws uninstall --hook-only [--global]   # removes only the hook
rm ~/.local/bin/unbound-paws                    # then the binary, if install.sh put it there
npm rm -g unbound-paws                          # or, if you used npm
brew uninstall --cask unbound-paws              # or, if you used Homebrew
```

`uninstall` takes `--project` or `--global` to limit the scope, `--keep-skills` to leave the skills paws
installed, and `--yes` to skip the question. It removes the hook, the packs and skills paws installed (a skill
you wrote or edited stays), and `credentials.json` after logging out of the portal. Rule files you wrote
in `.paws/` outside `packs/` stay, and so do the audit history and the binary copy in `~/.paws`, which other repos'
hooks may still run. A repo that committed the paws hook keeps it until someone runs `unbound-paws uninstall` in it.

## Troubleshooting

**A rule doesn't fire.** Run `unbound-paws explain '<the command>'` (or `--tool Edit <path>`). It lists the rules
in scope, marks the ones that match, and shows the decision. A line that starts with `!` names a problem: a rule
file paws skipped, an unknown key or a digest it couldn't read. If it says a repo's rules are off, run
`unbound-paws trust` in that repo.

**The agent is denied again after it loaded the skill.** The rule's `skill:` must equal the skill's `name:` exactly.
A compaction also clears the window, so the first gated call after one denies once more. That is expected.

**"paws is not installed" from a hook.** The repo's settings register the paws hook, but `unbound-paws` isn't on
your PATH. Install it (see [Quickstart](#quickstart)), or delete the entries that run `unbound-paws gate` from the
repo's `.claude/settings.json`.

**Codex ignores the rules.** Codex runs a new hook only after you trust it: start Codex, run `/hooks` and trust paws.

**What did paws do?** Every decision is a line in `~/.paws/audit.log`. `unbound-paws list` shows fire counts, and
`unbound-paws ui` shows them per rule on a local page. Only the browser tab that opens the one-time link `ui`
prints can read that page's data; run `ui` again to open it in another browser.

**Turn it off fast.** `unbound-paws uninstall --hook-only` (add `--global` for the user-wide hook) removes the Claude
Code hook and the paws skill, and leaves your rules, packs and other skills alone. For Codex, run it again with
`--agent codex`.

Still stuck? Open an issue at <https://github.com/websentry-ai/paws/issues> with the output of
`unbound-paws version` and `unbound-paws explain` for the call.

## FAQ

**An LLM following instructions isn't enforcement.** Right. paws
deterministically guarantees the skill was loaded before the action, not that
the agent followed it. To measure the second part, give a rule
[`expect` checks](docs/rules.md#expect): paws grades what the agent did after
each block.

**Isn't this just a rules file?** Claude Code's path-scoped rules load text
when the agent touches matching files. paws fires on commits, PRs, MCP sends,
session start and repo conditions, before the first write, and installs and
pins the skill itself.

**Open-core bait?** The CLI, the hook, the rule format and the skills in
`catalog-skills/` are Apache-2.0, and stay that way. Third-party skills in the
catalog keep their own licences. A hosted portal for synced, opt-in telemetry
will be the paid part; the hook never needs it.

**A catalog of injected instructions is an attack surface.** Every catalog
skill is pinned to a GitHub commit and a content hash, and laptops install only
files that hash to it. A new install gets the newest pinned version; after
that, a skill you turned on in the portal moves to a newer version only when
you approve the update there. Only skills whose repos grant a licence are in
the catalog.

## Develop

```bash
go test ./...
go run ./cmd/paws validate <dir>                 # a catalog on disk: bindings and packs
go run ./cmd/paws pin <dir>                      # pin upstream skill hashes
python3 .github/release/smoke.py                 # build every archive, test the npm install
```

Releases run manually through the **CI and release** workflow on `main`.
The workflow requires a newer version in `npm/package.json`, runs checks,
then releases binaries and publishes to npm. Pushes and pull requests run
checks only. See [Release paws](docs/releases.md) for the release steps,
npm publishing setup, and installation checks.

```
cmd/paws          CLI entrypoint
internal/harness  the interface each agent adapter implements
internal/hook     Claude Code adapter (hook I/O, settings entries)
internal/codex    Codex CLI adapter (hooks.json, per-session ledger)
internal/rule     rule format: parse, match, when-conditions (pure)
internal/gate     decision engine: load, resolve, transcript scan, audit log
internal/outcome  grades what the agent did after a block (expect checks)
internal/history  counts past sessions' tool calls for `unbound-paws scan`
internal/catalog  catalog bindings, pack manifests and trigger cases
internal/pack     unbound-paws add/remove: bindings, skill install, state
internal/cli      the commands
skills/paws       the skill `unbound-paws skill` installs
catalog-skills    the catalog skills this repo maintains (not built into the CLI)
web               the unbound-paws ui React app; web/dist is the committed build
npm               the unbound-paws npm wrapper
docs              rules, catalog, telemetry and release references
examples          sample .paws rules
```

## Contributing

Issues and pull requests are welcome. Before you open a pull request:

- Run `go test ./...`.
- If you changed `web/src`, rebuild and commit `web/dist`:
  `npm ci --prefix web --ignore-scripts && npm run build --prefix web`. CI fails when the two differ.
- A change to a skill in `catalog-skills/` reaches users as an update once it merges, so keep it to that skill's
  folder (see [catalog-skills/README.md](catalog-skills/README.md)).

Report security problems privately, as [SECURITY.md](SECURITY.md) says, not in an issue.
