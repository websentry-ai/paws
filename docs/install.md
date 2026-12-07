# Install, update and uninstall

The short version is on the docs site: [Installation](https://paws.getunbound.ai/docs/installation) and
[Uninstall](https://paws.getunbound.ai/docs/uninstall). This page has the details, Codex CLI included.

## Install

Install or upgrade, macOS and Linux:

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

Then turn it on:

```bash
unbound-paws init                 # on a terminal: pick the agents and this repo or every repo
unbound-paws init --project       # Claude Code, this repo (or this folder, outside a repo): the default without a terminal
unbound-paws init --global        # every repo for this user (~/.claude/settings.json)
```

The project is paws; the command is `unbound-paws`.

On a terminal, `init` asks which agents to set up (the ones found on this machine are ticked) and where, and
`uninstall` asks the same. Any flag skips the questions: `--agent claude|codex` (repeat it or use a comma list),
`--project`, `--global` or `--settings <path>`. Without a terminal, as for an agent or CI, nothing is asked.

`install.sh` downloads the release archive for your OS and CPU from GitHub,
checks it against the release's `checksums.txt`, installs it as
`~/.local/bin/unbound-paws` (where Claude Code's own installer puts `claude`)
and, if that folder isn't on your PATH, adds it in your shell's rc file. It
doesn't touch Claude Code's settings. `bash -s 0.3.1` installs a given version.

On Windows, `install.ps1` does the same: it downloads the release zip for your CPU (x64 or arm64), checks it against
`checksums.txt` (and its Sigstore signature when `cosign` is installed, as `install.sh` does), installs
`%USERPROFILE%\.local\bin\unbound-paws.exe` and, if that folder isn't on your PATH, adds it to your user PATH. It needs
no admin rights and refuses an administrator shell, as `install.sh` refuses sudo. Running it again upgrades in place,
even while a hook runs the old `unbound-paws.exe`. Like the npm install, it also updates the hook's copy in
`~/.paws/bin`.
`install.cmd` is the same file under the name CMD runs: its first lines hand the rest to Windows PowerShell. In Git
Bash, the `install.sh` line hands over to `install.ps1`. A given version: `install.cmd 0.5.1` in CMD, or
`$env:PAWS_VERSION = "0.5.1"` before the PowerShell line. The scripts read the same settings: `PAWS_INSTALL_DIR`
(install somewhere else; PATH is then left to you), `PAWS_DOWNLOAD_BASE` (a mirror with the same release assets;
needs a version) and `PAWS_NO_MODIFY_PATH=1` (never edit PATH).

`npm i -g unbound-paws` (macOS, Linux, Windows) gives the same command: the package downloads and
checks the same binary, and on macOS and Linux puts it in place of its Node
launcher. Upgrade with `npm i -g unbound-paws@latest`: it also updates the hook's copy in `~/.paws/bin`, on
Windows too. The Homebrew cask
(`brew install --cask websentry-ai/tap/unbound-paws`) installs the signed and
notarized macOS binary; upgrade with `brew upgrade --cask unbound-paws`.

Each hook runs `unbound-paws gate`: the native binary, a few milliseconds per
tool call, no npm or network. A project and a `--global` registration write the
same line for every event but `PreToolUse`, so Claude Code runs those once. Codex
runs both copies, as does Claude Code for `PreToolUse` and for lines from an older
paws; the gate still decides and logs each tool call once. When `init` runs from somewhere that
won't last (npx, a source build), it copies the binary to `~/.paws/bin/paws`
and registers `"$HOME/.paws/bin/paws" gate` instead. From source:
`go build -o paws ./cmd/paws && ./paws init`.

On macOS and Linux the registered `unbound-paws gate` starts with a check for the binary, so a teammate who opens a
committed repo without paws gets "paws is not installed; install it with npm i -g unbound-paws (or see
https://paws.getunbound.ai)" instead of a vague hook error. For `PreToolUse` in a repo's hook file the call is
blocked (exit 2); the other events, and every event of the `--global` hook, only show the message. The copied `"$HOME/.paws/bin/paws" gate` and Windows keep the plain command: the
install hint would not create that file, and the check needs `sh`.

`$PAWS_HOME`, when set to an absolute path, replaces `~/.paws`. Claude Code
passes a settings file's `env` to hooks, so a repo's `.claude/settings.json`
can set it; review `.claude/settings.json` like you review `.paws/`.

## Codex CLI

```bash
unbound-paws init --agent codex --global   # ~/.codex/hooks.json: Codex asks you to trust it once
unbound-paws init --agent codex            # this repo's .codex/hooks.json: trusted in each repo
unbound-paws init --agent claude,codex     # both, without the questions
```

Codex runs a new hook only after you trust it: start Codex, run `/hooks` and trust the paws hook. On Windows, Codex
runs hooks through PowerShell, so the command starts with `&`: `& 'C:\Users\you\.paws\bin\paws.exe' gate --agent codex`.
The same rules apply. Codex has no Skill tool, so a deny names the skill's `SKILL.md` and Codex reads it; that read is
the load.
`apply_patch` counts as a `Write` (new file) or `Edit` of each file it touches. Skills paws installs (`add`, the
portal, `unbound-paws skill`) are copied into `.agents/skills` too once the Codex hook is in place.
`unbound-paws scan` reads Claude Code sessions only.

## Update

`unbound-paws update` upgrades paws the way it was installed. It finds how the `unbound-paws` your shell runs was installed:
under Homebrew's `Caskroom` it runs `brew upgrade --cask unbound-paws`, under an npm prefix it runs that prefix's
`npm install -g unbound-paws@latest` (on Windows it asks you to run that yourself, since npm can't replace a running
`paws.exe`), and anything else (install.sh, install.ps1 or install.cmd, `PAWS_INSTALL_DIR`, a copied binary) it replaces
in place with the latest release, checked against `checksums.txt` as install.sh does. It says when another
`unbound-paws` later on your PATH stays at its old version. After the update, the new version refreshes the hook's copy
in `~/.paws/bin` and rewrites paws's hook entries (your user settings, and this repo's) if their shape changed, keeping
your rules, trust and login. paws keeps no list of the other repos set up with `init`, or of hook files named with
`--settings`: run that `unbound-paws init` again to give them new hook entries.
`update --check` only compares versions. Run it yourself, in a terminal: it refuses an agent's command, and the hook
denies an agent's `unbound-paws update`. A source build says to rebuild from source instead.

Upgrading from 0.3.0: install with the line above, then run `unbound-paws init`
(and `init --global` if you used it) once; it replaces the old
`PAWS_MANAGED=1 …` hook entry. `init` no longer installs the paws skill: run
`unbound-paws skill` if you want it. From 0.1 or 0.2: also run
`unbound-paws add <pack>` for each installed pack.

## Uninstall

```bash
unbound-paws uninstall                          # removes everything paws added, after listing it and asking
unbound-paws uninstall --hook-only [--global]   # removes only the hook
rm ~/.local/bin/unbound-paws                    # then the binary, if install.sh put it there
del "%USERPROFILE%\.local\bin\unbound-paws.exe"  # or on Windows (CMD), if install.ps1 or install.cmd put it there
npm rm -g unbound-paws                          # or, if you used npm
brew uninstall --cask unbound-paws              # or, if you used Homebrew
```

`uninstall` takes `--project` or `--global` to limit the scope, `--keep-skills` to leave the skills paws
installed, and `--yes` to skip the question. It removes the hook, the packs and skills paws installed (a skill
you wrote or edited stays), and `credentials.json` after logging out of the portal. Rule files you wrote
in `.paws/` outside `packs/` stay, and so do the audit history and the binary copy in `~/.paws`, which other repos'
hooks may still run. A repo that committed the paws hook keeps it until someone runs `unbound-paws uninstall` in it.

## Troubleshooting

More answers: [Troubleshooting and FAQ](https://paws.getunbound.ai/docs/faq) on the docs site.

**A rule doesn't fire.** Run `unbound-paws explain '<the command>'` (or `--tool Edit <path>`). It lists the rules
in scope, marks the ones that match, and shows the decision. A line that starts with `!` names a problem: a rule
file paws skipped, an unknown key or a digest it couldn't read. If it says a repo's rules are off, run
`unbound-paws trust` in that repo ([trust.md](trust.md)).

**The agent is denied again after it loaded the skill.** The rule's `skill:` must equal the skill's `name:` exactly.
A compaction also clears the window, so the first gated call after one denies once more. That is expected.

**"paws is not installed" from a hook.** The repo's settings register the paws hook, but `unbound-paws` isn't on
your PATH. Install it (see [Install](#install)), or delete the entries that run `unbound-paws gate` from the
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
