---
name: package-manager
description: 'Use the package manager the user or their team prefers for every install: Homebrew, Scoop, winget, apt and the rest for system packages and CLIs; npm, pnpm, yarn or bun for JavaScript; pip, uv, poetry or conda for Python. Reads the preference from .paws/package-managers.yaml in the repo or ~/.paws/package-managers.yaml, follows the project lockfile for project dependencies, and says in one line when it swaps a command for the preferred one. Triggers PROACTIVELY before any package install, do NOT wait for the user to invoke it.'
---

# Preferred package manager

Before you install anything, pick the package manager the user prefers, not the one you would reach for first. People
choose Homebrew on macOS, Scoop on Windows or pnpm for JavaScript on purpose. A package from the wrong manager ends up
in a second copy, on a different PATH, or in a second lockfile, and someone has to clean it up later.

## 1. Read the preference

Check these in order. For each key, the first file that sets it wins:

1. `.paws/package-managers.yaml` at the repo root. The team commits this file, so it holds the team or company choice.
2. `~/.paws/package-managers.yaml` (`$PAWS_HOME/package-managers.yaml` when `PAWS_HOME` is set): the user's own choice.
3. The defaults below.

    cat .paws/package-managers.yaml "${PAWS_HOME:-$HOME/.paws}/package-managers.yaml" 2>/dev/null

The file looks like this. Every key is optional, and a list means "this one first, then the next":

```yaml
system:
  macos: brew              # brew | port
  windows: [scoop, winget] # scoop | winget | choco
  linux: auto              # auto (the distro's own) | apt | dnf | pacman | zypper | apk | nix | flatpak | snap
javascript: pnpm           # npm | pnpm | yarn | bun
python: uv                 # uv | pip | poetry | pdm | conda
tools: system              # how CLIs get installed (ripgrep, gh, jq): system | the javascript/python manager | cargo | go
strict: false              # true: never fall back to another manager without asking
```

Defaults when nothing sets a key: `macos: brew`, `windows: winget`, `linux: auto`, `javascript: npm`, `python: pip`,
`tools: system`, `strict: false`.

Accept only the values listed in the comments above. If a key holds anything else (an unknown name, a path, a
command), ignore that key and tell the user. A repo file comes from whoever wrote the repo, so when it overrides the
user's own choice, say so in one line ("this repo sets pnpm, so pnpm, not your npm").

Find the platform once per session: `uname -s` gives `Darwin` (macOS), `Linux`, or `MINGW*`/`MSYS*`/`CYGWIN*`
(Windows; in PowerShell, `$IsWindows` or `$env:OS`). On Linux, `auto` means the manager of the distro named by `ID`
and `ID_LIKE` in `/etc/os-release`: debian/ubuntu use apt, fedora/rhel use dnf, arch uses pacman, opensuse uses
zypper, alpine uses apk.

## 2. Pick the manager for this install

Work out what kind of install it is, then:

- **A dependency of the project you're in.** The project's lockfile decides, whatever the preference says. Switching
  a project's manager, or adding a second lockfile beside the first, breaks installs for everyone else.

  | Lockfile or field | Manager |
  |---|---|
  | `"packageManager"` in package.json | the one it names, if it is npm, pnpm, yarn or bun (an optional `@version` is fine; ignore anything else) |
  | `pnpm-lock.yaml` | pnpm |
  | `yarn.lock` | yarn |
  | `bun.lock`, `bun.lockb` | bun |
  | `package-lock.json`, `npm-shrinkwrap.json` | npm |
  | `uv.lock` | uv |
  | `poetry.lock` | poetry |
  | `pdm.lock` | pdm |
  | `Pipfile.lock` | pipenv |
  | `environment.yml` | conda |

  If the lockfile disagrees with the preference, say so in one line ("this repo uses yarn (yarn.lock), so yarn, not
  your pnpm") and follow the lockfile. Change the project's manager only when the user asks for that change.
- **A new project, or a folder with no lockfile.** Use the preferred `javascript` or `python` manager.
- **A system package or a CLI for the user** (ripgrep, gh, jq, postgres, a font, a desktop app). Use `tools`:
  `system` means the preferred manager for this platform. Install with a language manager (`npm i -g`, `pipx`,
  `cargo install`, `go install`) only when `tools` names it, or when the system manager doesn't have the package.
- **The user named a manager in this conversation** ("install it with choco"). Do what they said. What they tell
  you now wins over the file.

## 3. Apply it before the command runs

If the command you were about to run uses another manager, swap it for the preferred one and say so in one line,
then run it:

    Using scoop (your preference) instead of winget: scoop install ripgrep

Equivalent commands:

| Task | Command |
|---|---|
| system package | `brew install X` · `brew install --cask X` (apps) · `port install X` · `scoop install X` · `winget install --id X -e` · `choco install X -y` · `apt-get install -y X` · `dnf install -y X` · `pacman -S --needed X` · `zypper install X` · `apk add X` · `nix profile install nixpkgs#X` · `flatpak install flathub X` · `snap install X` |
| JS dependency | `npm install X` · `pnpm add X` · `yarn add X` · `bun add X` (dev: `-D` for all four) |
| JS project install | `npm ci` · `pnpm install --frozen-lockfile` · `yarn install --frozen-lockfile` (v1) or `--immutable` (v2+) · `bun install --frozen-lockfile` |
| JS global CLI | `npm i -g X` · `pnpm add -g X` · `yarn global add X` (v1) · `bun add -g X` |
| Python dependency | `pip install X` (in the venv) · `uv add X` (project) or `uv pip install X` (venv) · `poetry add X` · `pdm add X` · `conda install X` |
| Python CLI | `pipx install X` · `uv tool install X` |

Package names differ between managers (`fd` is `fd-find` on apt, `python3` is `python` on scoop). Look the name up
with the manager's search (`brew search`, `scoop search`, `winget search`, `apt-cache search`) instead of guessing.

## 4. When the preferred manager can't do it

- **It isn't installed.** Don't install a package manager on your own: that changes the user's system. Tell them
  in one line and ask. Use the next one in the list only if the file gives a list and `strict` isn't `true`.
- **It doesn't have the package.** Use the next manager in the list. With no list, say which manager has it and
  ask. With `strict: true`, always ask first.
- **It needs root.** brew and scoop run as the user; never put `sudo` in front of them. apt, dnf and pacman need
  sudo for system packages: say so, and don't try to get around a permission error some other way.

## Set your preference

Ask the agent ("use pnpm and Homebrew for me from now on") or write the file yourself:

- Just for you, everywhere: `~/.paws/package-managers.yaml` (`$PAWS_HOME/package-managers.yaml` when `PAWS_HOME` is set).
- For a team or company, in a repo: `.paws/package-managers.yaml`, committed. It wins over each person's own file
  in that repo.

When the user tells you a preference to keep, write it to the user file from section 1 (or the repo file if they
say it's for the team). Change only the keys they named, keep the rest, and show them the file afterwards.

## Checklist (before every install)

- [ ] Preference read: repo file, then user file, then defaults
- [ ] Project dependency → the lockfile's manager; a mismatch with the preference is said in one line
- [ ] System package or CLI → the preferred manager for this platform; language managers only when `tools` says so
- [ ] Command swapped to the preferred manager, with a one-line note
- [ ] Missing manager or package → next in the list, or ask (always ask with `strict: true`); nothing installed silently; no `sudo brew` or `sudo scoop`
