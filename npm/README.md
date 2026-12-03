# unbound-paws

npm installer for [paws](https://github.com/websentry-ai/paws): skills that
actually fire. paws is a hook for Claude Code and Codex CLI that makes sure the
skill you picked is loaded before the matching action runs.

```bash
npm i -g unbound-paws
unbound-paws init          # asks which agents (Claude Code, Codex) and where
unbound-paws add writing   # humanizer before PR bodies, commits and MCP sends
```

The package downloads the paws binary for your platform from the GitHub
release that matches its version and checks it against the release's
`checksums.txt`. On macOS and Linux it then replaces its Node launcher with
that binary, so the hook runs without Node. If you run paws from somewhere
that won't last (`npx`, say), `unbound-paws init` copies the binary to
`~/.paws/bin/paws` and registers that path, so clearing the npm cache does not
break the hook.

Upgrade with `npm i -g unbound-paws@latest`. Remove it with
`unbound-paws uninstall`, then `npm rm -g unbound-paws`.

Docs, rule format and troubleshooting: <https://github.com/websentry-ai/paws>.

Apache-2.0.
