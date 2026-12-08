// Package cli implements the paws subcommands, wiring stdin/stdout/settings to the gate engine.
package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/websentry-ai/paws/internal/codex"
	"github.com/websentry-ai/paws/internal/filelock"
	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/harness"
	"github.com/websentry-ai/paws/internal/hook"
	"github.com/websentry-ai/paws/internal/rule"
)

// adapters are the harnesses paws runs in; the last is the fallback for a hook call no other one claims.
var adapters = []harness.Adapter{codex.Adapter{}, hook.Claude{}}

// A SKILL.md read loads a skill only from a folder some harness loads skills from.
func init() {
	gate.SkillRoots = func(cwd string) (dirs, trees []string) {
		for _, a := range adapters {
			dirs = append(dirs, a.SkillDirs(cwd)...)
			trees = append(trees, a.SkillTrees()...)
		}
		return dirs, trees
	}
}

// Gate is `paws gate [--agent <harness>]`, the hook entrypoint: fail-open by contract — any error or panic
// prints "{}" and exits 0.
func Gate(args []string) (code int) {
	wrote := false
	defer func() {
		if recover() != nil {
			if !wrote {
				os.Stdout.WriteString("{}")
			}
			code = 0
		}
	}()

	data, err := io.ReadAll(os.Stdin)
	if err != nil || takenAlready(data) {
		return allow()
	}
	a := harness.Pick(adapters, agentArg(args), data)
	h, err := a.Parse(data)
	if err != nil || len(h.Calls) == 0 {
		return allow()
	}
	ev := h.Calls[0]
	// Telemetry-only events: count and leave. No rules run on a prompt, after a tool or at turn end.
	switch h.Event {
	case "Stop":
		stoppedAt := time.Now()
		gate.LogTelemetry("turn_end", ev, nil)
		a.Observe(h, gate.Decision{})
		allow()
		wrote = true                                  // a panic below must not print a second decision
		gradeTurnIn(a.Turns(h), ev, h.Cwd, stoppedAt) // what followed each block this turn; before the sync, so it goes up with it
		syncAfterTurn(h.Cwd)                          // in a process of its own: nobody waits on the network
		return 0
	case "UserPromptSubmit":
		// Async, so the agent starts on the prompt without waiting. The prompt itself is never read or kept;
		// a config change this round pulls applies from the next tool call.
		a.Observe(h, gate.Decision{})
		allow()
		wrote = true
		syncInHook(h.Cwd)
		return 0
	case "PostToolUse":
		// A failed call (a Codex command that exited non-zero, a patch that didn't apply) logs nothing.
		if h.Ran == nil || slices.Contains(h.Ran, true) {
			gate.LogTelemetry("tool_result", ev, map[string]any{"tool": ev.Tool})
		}
		for i, c := range h.Calls {
			if h.Ran == nil || h.Ran[i] {
				gate.LogAction(c)
			}
		}
		a.Observe(h, gate.Decision{})
		return allow()
	case "PreToolUse":
		if ev.SkillLoad != "" && ev.SkillWhole { // a chunk of a SKILL.md loads nothing alone: not an invocation
			skills := ev.SkillLoads
			if len(skills) == 0 {
				skills = []string{ev.SkillLoad}
			}
			for _, s := range skills {
				gate.LogTelemetry("skill_invoked", ev, map[string]any{"skill": s})
			}
		}
	}
	recoverPortalAside() // a login killed mid-switch: the old login's rules apply again
	res := gate.Collect(h.Cwd)
	d := decide(h.Event, h.Calls, res.Rules)
	var problems []string
	if n := len(res.Errs); n > 0 {
		problems = append(problems, fmt.Sprintf("%d rule file(s) failed to parse", n))
	}
	if n := len(res.Warns); n > 0 {
		problems = append(problems, fmt.Sprintf("%d rule file(s) have warnings (unknown keys or expect checks)", n))
	}
	notice := ""
	if len(problems) > 0 {
		notice = "paws: " + strings.Join(problems, ", ") + " (run `unbound-paws explain` for details)"
	}
	if h.Event == "SessionStart" {
		// A repo's own rules that are off until the user trusts it: once a session, never per tool call.
		if off := offNotice(res); off != "" {
			notice = strings.TrimPrefix(notice+"\n", "\n") + off
		}
		// A portal skill paws left out because the user has their own: say so where the user looks, once a session.
		for _, c := range loadPortalState().Clashes {
			notice = strings.TrimPrefix(notice+"\n", "\n") + "paws: " + c
		}
	}
	a.Observe(h, d)
	out := a.Render(h, d, notice)
	wrote = true
	os.Stdout.Write(out)
	if h.Event == "SessionStart" {
		syncAtSessionStart(h.Cwd, h.Source) // spawns a background sync; the gate itself stays offline
	}
	return 0
}

// decide is the gate's decision on a hook call: the rules' decision, unless an agent's command runs paws trust,
// untrust or update, which only the user may. explain shows the same.
func decide(event string, calls []gate.Event, rules []*rule.Rule) gate.Decision {
	if event == "PreToolUse" && slices.ContainsFunc(calls, func(c gate.Event) bool {
		return c.Tool == "Bash" && runsTrust(c.Target) || writesTrustFile(c)
	}) {
		return gate.Decision{Verdict: gate.Deny, Reason: trustReason}
	}
	if event == "PreToolUse" && slices.ContainsFunc(calls, func(c gate.Event) bool { return c.Tool == "Bash" && runsUpdate(c.Target) }) {
		return gate.Decision{Verdict: gate.Deny, Reason: updateReason}
	}
	return gate.DecideAll(calls, rules)
}

// agentArg is the harness `paws gate --agent <name>` names, or "".
func agentArg(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--agent" {
			return args[i+1]
		}
	}
	return ""
}

// hookCallWindow is how long a hook call's mark holds. The harness starts every copy of a hook at the same time, so a
// copy that comes later than this is a call of its own.
const hookCallWindow = 10 * time.Second

// dedupeHookCalls is off in tests that send the gate the same call again.
var dedupeHookCalls = true

// hookCallNow is the clock for the marks; tests move it.
var hookCallNow = time.Now

// takenAlready reports whether another paws process already took this exact hook call. A hook in both the user's and
// the repo's hook file runs twice: Codex runs every copy, and Claude Code runs both when their commands differ (an
// older init, a copied binary in one scope). Both copies get the same input at the same time. The first writes
// ~/.paws/calls/<hash of the input> and the gate runs once; the second finds that mark less than hookCallWindow old
// and allows, and the harness still applies the first copy's deny.
//
// The check, the write and the sweep of old marks all happen under a kernel lock on ~/.paws/calls.lock, held for a
// few file operations, so two copies can never both find the call free. Any doubt (no folder, no lock within
// hookCallLockWait) runs the gate: a call decided twice is better than one not decided.
//
// Only a call that names itself counts: a session, and a tool call's id, or a Codex turn for an event that is not a
// tool call (a turn has one prompt, but can run the same command twice). Claude Code's Stop, prompt and session start
// carry no id, and two turns in a row can send the same input, so those always run.
func takenAlready(data []byte) bool {
	dir := gate.UserDir()
	var call struct {
		Session  string `json:"session_id"`
		ID       string `json:"tool_use_id"`
		ToolName string `json:"tool_name"`
		Turn     string `json:"turn_id"`
	}
	if !dedupeHookCalls || dir == "" || json.Unmarshal(data, &call) != nil || call.Session == "" {
		return false
	}
	if call.ID == "" && (call.ToolName != "" || call.Turn == "") {
		return false
	}
	calls := filepath.Join(dir, "calls")
	if os.MkdirAll(calls, 0o700) != nil {
		return false
	}
	unlock, ok := lockHookCalls(filepath.Join(dir, "calls.lock"))
	if !ok {
		return false
	}
	defer unlock()
	now := hookCallNow()
	old, _ := os.ReadDir(calls)
	for _, e := range old {
		if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > hookCallWindow {
			os.Remove(filepath.Join(calls, e.Name()))
		}
	}
	sum := sha256.Sum256(data)
	path := filepath.Join(calls, hex.EncodeToString(sum[:16]))
	if st, err := os.Stat(path); err == nil && now.Sub(st.ModTime()) <= hookCallWindow {
		return true
	}
	if os.WriteFile(path, nil, 0o600) == nil {
		os.Chtimes(path, now, now)
	}
	return false
}

// hookCallLockWait bounds the wait for another copy's hold on calls.lock, which lasts a few file operations.
const hookCallLockWait = 500 * time.Millisecond

// lockHookCalls takes the kernel lock on path, trying again until hookCallLockWait. The lock goes with its process,
// so a crashed copy never leaves it held.
func lockHookCalls(path string) (unlock func(), ok bool) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	for start := time.Now(); ; time.Sleep(2 * time.Millisecond) {
		if ok, err := filelock.TryLock(f); err == nil && ok {
			return func() {
				filelock.Unlock(f)
				f.Close()
			}, true
		} else if err != nil || time.Since(start) > hookCallLockWait {
			f.Close()
			return nil, false
		}
	}
}

func allow() int {
	os.Stdout.WriteString("{}")
	return 0
}
