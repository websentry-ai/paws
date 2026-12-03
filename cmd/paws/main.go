// Command paws is Husky for AI agents: repos declare gates as .paws/*.md, paws gates each tool call against them.
package main

import (
	"fmt"
	"os"

	"github.com/websentry-ai/paws/internal/cli"
)

// version is stamped by GoReleaser (-X main.version) from the release tag.
var version = "0.2.0-dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	cli.Version = version
	if len(args) == 0 {
		usage()
		return 2
	}
	switch args[0] {
	case "gate":
		return cli.GateFor(args[1:])
	case "init":
		return cli.Init(args[1:])
	case "uninstall":
		return cli.Uninstall(args[1:])
	case "skill":
		return cli.Skill(args[1:])
	case "explain":
		return cli.Explain(args[1:])
	case "trust":
		return cli.Trust(args[1:])
	case "untrust":
		return cli.Untrust(args[1:])
	case "validate":
		return cli.Validate(args[1:])
	case "add":
		return cli.Add(args[1:])
	case "remove":
		return cli.Remove(args[1:])
	case "list":
		return cli.List(args[1:])
	case "search":
		return cli.Search(args[1:])
	case "index":
		return cli.Index(args[1:])
	case "pin":
		return cli.Pin(args[1:])
	case "ui":
		return cli.UI(args[1:])
	case "login":
		return cli.Login(args[1:])
	case "logout":
		return cli.Logout(args[1:])
	case "sync":
		return cli.Sync(args[1:])
	case "scan":
		return cli.Scan(args[1:])
	case "version", "--version", "-v":
		fmt.Println("paws " + version)
		return 0
	case "help", "--help", "-h":
		usage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "paws: unknown command %q\n\n", args[0])
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `paws — Pre-tool Agent Workflow System

Usage:
  unbound-paws gate [--agent codex]                      Run as an agent hook (reads event JSON on stdin).
  unbound-paws init [--agent claude|codex ...] [--project | --global | --settings <path>]
                                                         Register paws in Claude Code's settings.json and/or
                                                         Codex's hooks.json (.codex/ or ~/.codex/). On a terminal
                                                         with no flags it asks which agents and where.
  unbound-paws uninstall [--project] [--global] [--keep-skills] [--yes]
                                                         Remove everything paws added; lists it and asks first.
  unbound-paws uninstall --hook-only [--agent codex] [--global | --settings <path>]
                                                         Remove only the hook from that file (--agent codex implies it).
  unbound-paws skill [--agent codex] [--global | --settings <path>]
                                                         Install or reinstall the paws skill (the agent writes rules with it).
  unbound-paws trust [path]                              Show this repo's own .paws rules and turn them on once you
                                                         confirm (in a terminal only). Until then they don't run.
  unbound-paws untrust [path]                            Turn this repo's own .paws rules off again.
  unbound-paws explain [--tool T] [--event E] <command>  Dry-run: show matching rules and the decision.
  echo '<event json>' | unbound-paws explain -           Dry-run a full event JSON.
  unbound-paws add [--project] [--pick g=o] <pack|cat/binding>...
                                                         Install from the catalog: bindings plus the skills they require.
  unbound-paws remove [--project] <pack>                 Uninstall a pack (and skills only it needed).
  unbound-paws list [--project]                          Installed packs with local fire counts.
  unbound-paws ui [--port N] [--no-open]                 Local page: installed packs, what fired.
  unbound-paws search <text>                             Search the catalog.
  unbound-paws index --catalog <dir> [--portal] [-o file]
                                                         A catalog on disk as JSON; --portal: the portal's catalog document.
  unbound-paws validate [root]                           Check root/catalog bindings and root/packs manifests.
  unbound-paws pin [root]                                Fetch upstream skills and pin their content hashes.
  unbound-paws login [--api <url>] [--scan [--days 30|90]]
                                                         Link this machine to the paws portal (opt-in): confirm a code in your browser.
                                                         --api logs in to another portal; --scan also runs scan once logged in.
  unbound-paws logout                                    Forget the portal login and remove its rules.
  unbound-paws sync [--dry-run]                          Upload new records and pull portal settings now; --dry-run prints the upload.
  unbound-paws scan [--days 30|90] [--dry-run]           Count the tool calls of past Claude Code sessions against the catalog and send
                                                         the counts (never prompts, output, arguments or paths) so the portal can pick
                                                         skills; --dry-run prints exactly what would be sent.
  unbound-paws version                                   Print version.

Rules are .paws/**/*.md files; paws reads every .paws/ from the working
directory up to the repo root (or $HOME if no repo), plus ~/.paws. A repo's
own .paws/ rules run only after you trust the repo (unbound-paws trust).

The catalog is on the paws server: add and search ask it, and every skill is
downloaded from it and checked against its content hash. Nothing about your
work leaves the machine unless you run unbound-paws login. Once logged in, the
async prompt and Stop hooks pull portal settings when you send Claude a
message and upload records (throttled); the gate itself never uses the
network. login uses https://paws-api.getunbound.ai unless --api names another
portal, and later commands (add and search too) use the portal you logged in
to. Not logged in, add and search use the default portal too; they ignore
$PAWS_PORTAL_API, as login does. An agent's command (CLAUDECODE,
CODEX_THREAD_ID or CODEX_SANDBOX set) can't log in.
`)
}
