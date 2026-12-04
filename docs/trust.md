# Trusting a repo's rules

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

## Limits

`trust` and `untrust` refuse to run without a terminal or inside an agent's command (`CLAUDECODE`, or Codex's
`CODEX_THREAD_ID` or `CODEX_SANDBOX`, is set). The hook denies an agent's command that names paws and `trust` or
`untrust` together, however it is wrapped, and an agent's write to `~/.paws/trusted.json` (a Bash redirect, `tee`,
`cp`, `mv` or `sed -i`, or the Write and Edit tools). These are speed bumps for an agent that follows instructions,
not a boundary: an agent with a shell can still write that file in a way paws doesn't recognize, or edit the rules
themselves.
