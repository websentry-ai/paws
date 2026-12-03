package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// codexCall is a hook call shaped as Codex sends it: Claude Code's fields plus turn_id and model.
func codexCall(event, turn string, extra map[string]any) map[string]any {
	m := map[string]any{"hook_event_name": event, "session_id": "cx-1", "turn_id": turn, "model": "gpt-5.6-luna",
		"permission_mode": "bypassPermissions", "cwd": os.Getenv("HOME")}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func codexSkill(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(os.Getenv("HOME"), ".agents", "skills", name, "SKILL.md")
	writeFile(t, p, "---\nname: "+name+"\n---\n# "+name+"\n")
	return p
}

func reasonOf(t *testing.T, out string) string {
	t.Helper()
	var o struct {
		HookSpecificOutput struct{ PermissionDecision, PermissionDecisionReason string }
	}
	json.Unmarshal([]byte(out), &o)
	if o.HookSpecificOutput.PermissionDecision != "deny" {
		return ""
	}
	return o.HookSpecificOutput.PermissionDecisionReason
}

// The whole require-skill round on Codex: a deny that names the SKILL.md to read, the read itself let through, the
// retry allowed from the ledger, and the turn graded at Stop.
func TestCodexRequireSkillRound(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\naction:\n  type: require-skill\n  skill: git\n")
	md := codexSkill(t, "git")
	bash := func(id, cmd string) map[string]any {
		return map[string]any{"tool_name": "Bash", "tool_use_id": id, "tool_input": map[string]any{"command": cmd}}
	}
	runGate(t, codexCall("UserPromptSubmit", "t1", nil))
	r := reasonOf(t, runGate(t, codexCall("PreToolUse", "t1", bash("c1", "git push"))))
	// No closing period: Codex adds its own when it shows the deny.
	want := `paws (rule push): this needs the "git" skill. Load or read it (` + md + `), then run the command again`
	if r != want {
		t.Fatalf("deny:\n got %q\nwant %q", r, want)
	}
	read := "sed -n '1,240p' " + md
	if out := runGate(t, codexCall("PreToolUse", "t1", bash("c2", read))); out != "{}" {
		t.Fatalf("the read of SKILL.md was gated by a catch-all Bash rule: %s", out)
	}
	runGate(t, codexCall("PostToolUse", "t1", map[string]any{"tool_name": "Bash", "tool_use_id": "c2", "tool_input": map[string]any{"command": read}, "tool_response": "# git\n"}))
	if out := runGate(t, codexCall("PreToolUse", "t1", bash("c3", "git push"))); out != "{}" {
		t.Fatalf("the retry after the read should pass, got %s", out)
	}
	runGate(t, codexCall("PostToolUse", "t1", map[string]any{"tool_name": "Bash", "tool_use_id": "c3", "tool_input": map[string]any{"command": "git push"}, "tool_response": "Exit code: 0\nOutput:\nok\n"}))
	runGate(t, codexCall("Stop", "t1", map[string]any{"stop_hook_active": false, "last_assistant_message": "done"}))
	var deny, allow, graded map[string]any
	for _, rec := range auditLines(t, home) {
		switch {
		case rec["verdict"] == "deny":
			deny = rec
		case rec["verdict"] == "allow":
			allow = rec
		case rec["event"] == "outcome":
			graded = rec
		}
	}
	if deny == nil || deny["harness"] != "codex" || deny["model"] != "gpt-5.6-luna" || allow["satisfied_by"] != "skill-load" {
		t.Errorf("audit: deny %v, allow %v", deny, allow)
	}
	if graded == nil || graded["outcome"] != "same_retry" || graded["harness"] != "codex" {
		t.Errorf("want the block graded same_retry from the ledger, got %v", graded)
	}
	if st, err := os.Stat(filepath.Join(home, "sessions", "codex", "cx-1.jsonl")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the ledger is a 0600 file under $PAWS_HOME/sessions/codex: %v", err)
	}
}

// A patch matches a file rule through any file it touches.
func TestCodexPatchMatchesFileRules(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "mig.md"), "name: mig\nevent: pre-tool\nmatcher:\n  tool: Write|Edit\n  file_glob: \"migrations/**\"\naction:\n  type: require-skill\n  skill: db\n")
	patch := func(files ...string) map[string]any {
		body := "*** Begin Patch\n"
		for _, f := range files {
			body += "*** Update File: " + f + "\n@@\n+x\n"
		}
		return map[string]any{"tool_name": "apply_patch", "tool_use_id": "p1", "tool_input": map[string]any{"command": body + "*** End Patch"}}
	}
	if r := reasonOf(t, runGate(t, codexCall("PreToolUse", "t1", patch("src/a.go", "migrations/0001.sql")))); !strings.Contains(r, "this needs the \"db\" skill") || !strings.HasSuffix(r, "then make the edit again") {
		t.Errorf("a patch touching a migration is gated once: %q", r)
	}
	if out := runGate(t, codexCall("PreToolUse", "t1", patch("src/a.go"))); out != "{}" {
		t.Errorf("a patch outside migrations passes: %s", out)
	}
	// A shell patch with a command chained after it: the command is still gated as Bash.
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: git\n")
	chained := "apply_patch <<'EOF'\n*** Begin Patch\n*** Update File: src/a.go\n@@\n+x\n*** End Patch\nEOF\ngit push --force"
	if r := reasonOf(t, runGate(t, codexCall("PreToolUse", "t1", map[string]any{"tool_name": "Bash", "tool_use_id": "b1", "tool_input": map[string]any{"command": chained}}))); !strings.Contains(r, `"git" skill`) {
		t.Errorf("git push after a shell patch must still be gated, got %q", r)
	}
}

func TestCodexInitUninstallAndSkill(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	repo := enterRepo(t, filepath.Join(home, "repo"))
	hooks := filepath.Join(repo, ".codex", "hooks.json")
	// Someone else's hook in the same file survives init and uninstall.
	writeFile(t, hooks, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"notify-me"}]}]}}`)
	code, out := captureStdout(t, func() int { return Init([]string{"--agent", "codex"}) })
	if code != 0 || !strings.Contains(out, "/hooks") {
		t.Fatalf("init exit %d, want the trust note: %s", code, out)
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []struct {
				Command string
				Timeout int
				Async   bool
			}
		}
	}
	data, _ := os.ReadFile(hooks)
	json.Unmarshal(data, &doc)
	for _, ev := range []string{"PreToolUse", "PostToolUse", "SessionStart", "UserPromptSubmit", "Stop", "PostCompact"} {
		entries := doc.Hooks[ev]
		last := entries[len(entries)-1]
		if c := last.Hooks[0]; !strings.HasSuffix(c.Command, " gate --agent codex") || c.Timeout != 15 {
			t.Errorf("%s: %+v", ev, last)
		}
	}
	for _, ev := range []string{"PreToolUse", "PostToolUse", "PostCompact"} {
		if h := doc.Hooks[ev][0]; h.Hooks[0].Async {
			t.Errorf("%s must finish before the next call is gated: %+v", ev, h)
		}
	}
	if pre := doc.Hooks["PreToolUse"][0]; pre.Matcher != "*" {
		t.Errorf("PreToolUse runs on every tool: %+v", pre)
	}
	if _, again := captureStdout(t, func() int { return Init([]string{"--agent", "codex"}) }); !strings.Contains(again, "already registered") {
		t.Errorf("init twice changes nothing: %s", again)
	}
	if hasPawsHook(filepath.Join(home, ".claude", "settings.json")) || hasPawsHook(filepath.Join(repo, ".claude", "settings.json")) {
		t.Error("init --agent codex must not touch Claude Code's settings")
	}
	if code, _ := captureStdout(t, func() int { return Skill([]string{"--agent", "codex"}) }); code != 0 {
		t.Fatal("skill --agent codex failed")
	}
	if _, err := os.Stat(filepath.Join(repo, ".agents", "skills", "paws", "SKILL.md")); err != nil {
		t.Errorf("the paws skill goes to the repo's .agents/skills: %v", err)
	}
	captureStdout(t, func() int { return Uninstall([]string{"--agent", "codex"}) })
	data, _ = os.ReadFile(hooks)
	if strings.Contains(string(data), "gate") || !strings.Contains(string(data), "notify-me") {
		t.Errorf("uninstall removes only paws's entries: %s", data)
	}
	if _, err := os.Stat(filepath.Join(repo, ".agents", "skills", "paws")); err == nil {
		t.Error("uninstall removes the paws skill too")
	}
	if code, _ := captureStdout(t, func() int { return Init([]string{"--agent", "codex", "--global"}) }); code != 0 || !hasPawsHook(filepath.Join(home, ".codex", "hooks.json")) {
		t.Error("init --agent codex --global writes ~/.codex/hooks.json")
	}
	t.Setenv("CODEX_HOME", filepath.Join(home, "cx"))
	if code, _ := captureStdout(t, func() int { return Init([]string{"--agent", "codex", "--global"}) }); code != 0 || !hasPawsHook(filepath.Join(home, "cx", "hooks.json")) {
		t.Error("--global follows $CODEX_HOME")
	}
}

// With the Codex hook installed, paws add copies each skill it installs into ~/.agents/skills too.
func TestAddCopiesSkillsForCodex(t *testing.T) {
	b, _ := catalogEnv(t)
	b.publish(t, writeTestCatalog(t))
	t.Setenv("CODEX_HOME", "")
	captureStdout(t, func() int { return Init([]string{"--agent", "codex", "--global"}) })
	if code, out := captureStdout(t, func() int { return Add([]string{"writing"}) }); code != 0 {
		t.Fatalf("add exit %d: %s", code, out)
	}
	codex := filepath.Join(os.Getenv("HOME"), ".agents", "skills", "humanizer")
	if data, _ := os.ReadFile(filepath.Join(codex, "SKILL.md")); string(data) != string(humanizerFiles["SKILL.md"].Data) {
		t.Errorf("humanizer copied for Codex: %q", data)
	}
	if st, err := os.Lstat(codex); err != nil || st.Mode()&os.ModeSymlink != 0 {
		t.Error("the copy is a real folder, not a symlink")
	}
	// The Codex hook goes before the pack does: the copy goes with the pack all the same.
	captureStdout(t, func() int { return Uninstall([]string{"--agent", "codex", "--global"}) })
	if code, _ := captureStdout(t, func() int { return Remove([]string{"writing"}) }); code != 0 {
		t.Fatal("remove failed")
	}
	if _, err := os.Stat(codex); err == nil {
		t.Error("remove takes the Codex copy too")
	}
}

func TestScanRefusesCodex(t *testing.T) {
	portalEnv(t, http.NotFoundHandler())
	code, errOut := capture(t, &os.Stderr, func() int { return Scan([]string{"--agent", "codex", "--dry-run"}) })
	if code != 2 || !strings.Contains(errOut, "can't read codex sessions") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

// A project hook from the unbound-paws on PATH is guarded like Claude Code's: a teammate without paws is told how
// to install it, and init and uninstall still know the entry as paws's.
func TestCodexProjectHookIsGuarded(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	bin := filepath.Join(home, "bin")
	self, _ := os.Executable()
	os.MkdirAll(bin, 0o755)
	os.Symlink(self, filepath.Join(bin, "unbound-paws"))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	repo := enterRepo(t, filepath.Join(home, "repo"))
	if !onPath(self) {
		t.Skip("the test binary isn't seen as the unbound-paws on PATH here")
	}
	captureStdout(t, func() int { return Init([]string{"--agent", "codex"}) })
	data, _ := os.ReadFile(filepath.Join(repo, ".codex", "hooks.json"))
	if !strings.Contains(string(data), "command -v unbound-paws") || !strings.Contains(string(data), "; unbound-paws gate --agent codex") {
		t.Errorf("want the guarded command: %s", data)
	}
	if !hasPawsHook(filepath.Join(repo, ".codex", "hooks.json")) {
		t.Error("a guarded Codex entry is still paws's")
	}
}

// A custom portal skill the user put only in Codex's skill folder is there: its rules are written, not skipped.
func TestPortalSkillInACodexFolderIsInstalled(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	codexSkill(t, "house-style")
	res, err := applyConfig(portalConfig{ConfigHash: "h1", Skills: []portalSkill{{Name: "house-style", Kind: "skill", Status: "on",
		Actions: []portalAction{{ID: "docs", Label: "Edit docs", Event: "pre-tool", Tool: "Write|Edit", FileGlob: "docs/**"}}}}}, t.TempDir(), nil, nil)
	if err != nil || len(res.Applied) != 1 || res.Pending {
		t.Fatalf("want house-style applied, got %+v %v", res, err)
	}
	if rules, _ := filepath.Glob(filepath.Join(home, "portal", "house-style--*.md")); len(rules) != 1 {
		t.Errorf("want its rule file written, got %v", rules)
	}
}

// The full uninstall takes out the Codex hook and the skill copies paws made for Codex too.
func TestFullUninstallRemovesCodex(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	repo := enterRepo(t, filepath.Join(home, "repo"))
	for _, args := range [][]string{{"--agent", "codex"}, {"--agent", "codex", "--global"}} {
		captureStdout(t, func() int { return Init(args) })
		captureStdout(t, func() int { return Skill(args) })
	}
	if code, out := captureStdout(t, func() int { return Uninstall([]string{"--yes"}) }); code != 0 {
		t.Fatalf("uninstall exit %d: %s", code, out)
	}
	for _, p := range []string{filepath.Join(repo, ".codex", "hooks.json"), filepath.Join(home, ".codex", "hooks.json")} {
		if hasPawsHook(p) {
			t.Errorf("%s still runs paws", p)
		}
	}
	for _, d := range []string{filepath.Join(repo, ".agents", "skills", "paws"), filepath.Join(home, ".agents", "skills", "paws")} {
		if _, err := os.Stat(d); err == nil {
			t.Errorf("%s is still there", d)
		}
	}
}

// paws skill fails when another harness's copy can't be written, after installing its own.
func TestSkillReportsAFailedCodexCopy(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	repo := enterRepo(t, filepath.Join(home, "repo"))
	captureStdout(t, func() int { return Init(nil) })
	captureStdout(t, func() int { return Init([]string{"--agent", "codex"}) })
	writeFile(t, filepath.Join(repo, ".agents"), "a file, not a folder") // the Codex copy can't be written
	if code, _ := captureStdout(t, func() int { return Skill(nil) }); code == 0 {
		t.Error("a failed Codex copy fails paws skill")
	}
	if _, err := os.Stat(filepath.Join(repo, ".claude", "skills", "paws", "SKILL.md")); err != nil {
		t.Errorf("Claude Code's copy is still installed: %v", err)
	}
}

// A retry paws allowed but Codex refused (no PostToolUse came back) never ran: the block isn't graded as retried.
func TestCodexRefusedRetryIsNoRetry(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\naction:\n  type: require-skill\n  skill: git\n")
	md := codexSkill(t, "git")
	bash := func(id, cmd string) map[string]any {
		return map[string]any{"tool_name": "Bash", "tool_use_id": id, "tool_input": map[string]any{"command": cmd}}
	}
	runGate(t, codexCall("UserPromptSubmit", "t1", nil))
	runGate(t, codexCall("PreToolUse", "t1", bash("c1", "git push")))
	read := "sed -n '1,240p' " + md
	runGate(t, codexCall("PreToolUse", "t1", bash("c2", read)))
	runGate(t, codexCall("PostToolUse", "t1", map[string]any{"tool_name": "Bash", "tool_use_id": "c2", "tool_input": map[string]any{"command": read}, "tool_response": "# git\n"}))
	if out := runGate(t, codexCall("PreToolUse", "t1", bash("c3", "git push"))); out != "{}" {
		t.Fatalf("paws allows the retry, got %s", out)
	}
	// Codex's own sandbox refuses it: no PostToolUse for c3.
	runGate(t, codexCall("Stop", "t1", map[string]any{"stop_hook_active": false, "last_assistant_message": "done"}))
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			if rec["outcome"] == "same_retry" || rec["outcome"] == "fixed" || rec["retry_command"] != nil {
				t.Errorf("the refused retry never ran, got %v", rec)
			}
			return
		}
	}
	t.Fatal("no outcome record")
}

// Codex sends PostToolUse for a failed command and for a patch that didn't apply: those log no tool_result and no
// action, as on Claude Code, where only a call that ran gets one.
func TestCodexFailedCallsLogNoAction(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	post := func(id, tool string, input map[string]any, response string) {
		runGate(t, codexCall("PostToolUse", "t1", map[string]any{"tool_name": tool, "tool_use_id": id, "tool_input": input, "tool_response": response}))
	}
	post("c1", "Bash", map[string]any{"command": "git push"}, "Exit code: 1\nOutput:\nrejected\n")
	post("p1", "apply_patch", map[string]any{"command": "*** Begin Patch\n*** Update File: /repo/a.go\n@@\n+x\n*** End Patch"}, "Exit code: 1\nOutput:\nFailed to find expected lines\n")
	if recs := auditLines(t, home); len(recs) != 0 {
		t.Errorf("failed calls log nothing, got %v", recs)
	}
	post("c2", "Bash", map[string]any{"command": "git push"}, "Exit code: 0\nOutput:\nok\n")
	var kinds []string
	for _, rec := range auditLines(t, home) {
		kinds = append(kinds, fmt.Sprint(rec["event"]))
	}
	if strings.Join(kinds, ",") != "tool_result,action" {
		t.Errorf("a call that ran logs tool_result then its action, got %v", kinds)
	}
}

// A patch file paws can't read (a link, too big, not there) has unknown files: every file rule gates the call. A
// regular file is read and gated by the files it names.
func TestCodexUnreadablePatchFileIsGated(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "mig.md"), "name: mig\nevent: pre-tool\nmatcher:\n  tool: Write|Edit\n  file_glob: \"migrations/**\"\naction:\n  type: require-skill\n  skill: db\n")
	cwd := os.Getenv("HOME") // codexCall's cwd
	patch := "*** Begin Patch\n*** Update File: migrations/1.sql\n@@\n+x\n*** End Patch\n"
	other := "*** Begin Patch\n*** Update File: docs/a.md\n@@\n+x\n*** End Patch\n"
	writeFile(t, filepath.Join(cwd, "real.patch"), patch)
	writeFile(t, filepath.Join(cwd, "docs.patch"), other)
	os.Symlink(filepath.Join(cwd, "real.patch"), filepath.Join(cwd, "link.patch"))
	writeFile(t, filepath.Join(cwd, "big.patch"), other+strings.Repeat("+x\n", 3<<20))
	gated := func(cmd string) bool {
		return reasonOf(t, runGate(t, codexCall("PreToolUse", "t1", map[string]any{"tool_name": "Bash", "tool_use_id": "c1", "tool_input": map[string]any{"command": cmd}}))) != ""
	}
	for _, cmd := range []string{"apply_patch < link.patch", "apply_patch < big.patch", "apply_patch < nope.patch", "cat nope.patch | apply_patch"} {
		if !gated(cmd) {
			t.Errorf("%s: paws can't read the patch, so the migration rule gates it", cmd)
		}
	}
	if !gated("apply_patch < real.patch") || gated("apply_patch < docs.patch") {
		t.Error("a readable patch file is gated by the files it names")
	}
}

// Codex desktop reads several SKILL.md files in one cat: each one it prints whole is loaded.
func TestCodexReadOfSeveralSKILLmdFilesLoadsEach(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: git\n")
	md, other := codexSkill(t, "git"), codexSkill(t, "other")
	read := "cat " + other + " " + md
	bash := func(id, cmd string) map[string]any {
		return map[string]any{"tool_name": "Bash", "tool_use_id": id, "tool_input": map[string]any{"command": cmd}}
	}
	if reasonOf(t, runGate(t, codexCall("PreToolUse", "t1", bash("c0", "git push")))) == "" {
		t.Fatal("before the read, the push is denied")
	}
	if out := runGate(t, codexCall("PreToolUse", "t1", bash("c1", read))); out != "{}" {
		t.Fatalf("the read is never gated, got %s", out)
	}
	post := bash("c1", read)
	post["tool_response"] = "Exit code: 0\nOutput:\n# other\n# git\n"
	runGate(t, codexCall("PostToolUse", "t1", post))
	if out := runGate(t, codexCall("PreToolUse", "t1", bash("c2", "git push"))); out != "{}" {
		t.Errorf("the read loaded git, the second file: the push passes, got %s", out)
	}
}

// Adding Codex copies the skills paws already installed for Claude Code into Codex's folder, as a pack install
// would have.
func TestCodexInitCopiesInstalledSkills(t *testing.T) {
	_, repo := askEnv(t, "", false)
	interactive = func() bool { return false }
	captureStdout(t, func() int { return Skill([]string{"--settings", filepath.Join(repo, ".claude", "settings.json")}) })
	code, out := captureStdout(t, func() int { return Init([]string{"--agent", "codex", "--project"}) })
	if code != 0 || !strings.Contains(out, "copied 1 skill(s) paws installed into .agents/skills: paws") {
		t.Fatalf("init exit %d:\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(repo, ".agents", "skills", "paws", "SKILL.md")); err != nil {
		t.Errorf("the paws skill is in .agents/skills: %v", err)
	}
}

// On Codex too, a before check reads the turns before from the ledger, subagents' ledgers included: a listing a
// subagent made in the turn before counts for the push blocked in this one.
func TestCodexBeforeCheckSeesTheTurnBefore(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), `name: push
event: pre-tool
matcher:
  tool: Bash
  command_regex: '\bgit\s+push\b'
action:
  type: require-skill
  skill: git
expect:
  - id: listed
    label: Listed the files first
    when: before
    if: call.text matches "^ls\\b"
`)
	md := codexSkill(t, "git")
	bash := func(id, cmd string) map[string]any {
		return map[string]any{"tool_name": "Bash", "tool_use_id": id, "tool_input": map[string]any{"command": cmd}}
	}
	ran := func(turn, id, cmd string, extra map[string]any) {
		m := map[string]any{"tool_name": "Bash", "tool_use_id": id, "tool_input": map[string]any{"command": cmd}, "tool_response": "Exit code: 0\nOutput:\nok\n"}
		for k, v := range extra {
			m[k] = v
		}
		runGate(t, codexCall("PostToolUse", turn, m))
	}
	stop := map[string]any{"stop_hook_active": false, "last_assistant_message": "done"}
	sub := map[string]any{"agent_id": "sub-1", "agent_type": "explorer"}
	// Turn 1: a subagent lists the files.
	runGate(t, codexCall("UserPromptSubmit", "t1", nil))
	listing := bash("c1", "ls")
	for k, v := range sub {
		listing[k] = v
	}
	runGate(t, codexCall("PreToolUse", "t1", listing))
	ran("t1", "c1", "ls", sub)
	runGate(t, codexCall("Stop", "t1", stop))
	// Turn 2: the push is blocked, the skill read, the push retried.
	runGate(t, codexCall("UserPromptSubmit", "t2", nil))
	if reasonOf(t, runGate(t, codexCall("PreToolUse", "t2", bash("c2", "git push")))) == "" {
		t.Fatal("the push wasn't denied")
	}
	read := "sed -n '1,240p' " + md
	runGate(t, codexCall("PreToolUse", "t2", bash("c3", read)))
	runGate(t, codexCall("PostToolUse", "t2", map[string]any{"tool_name": "Bash", "tool_use_id": "c3", "tool_input": map[string]any{"command": read}, "tool_response": "# git\n"}))
	runGate(t, codexCall("PreToolUse", "t2", bash("c4", "git push")))
	ran("t2", "c4", "git push", nil)
	runGate(t, codexCall("Stop", "t2", stop))
	var graded []map[string]any
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			graded = append(graded, rec)
		}
	}
	if len(graded) != 1 || graded[0]["outcome"] != "fixed" || fmt.Sprint(graded[0]["checks"]) != "map[listed:true]" {
		t.Errorf("want one outcome, fixed with listed passed from the turn before; got %v", graded)
	}
}

// A Codex subagent that has run since an earlier turn is already running when the main thread's push is blocked: its
// listing between the block and the retry counts for the before check.
func TestCodexRunningSubagentCountsBeforeTheRetry(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), `name: push
event: pre-tool
matcher:
  tool: Bash
  command_regex: '\bgit\s+push\b'
action:
  type: require-skill
  skill: git
expect:
  - id: listed
    label: Listed the files first
    when: before
    if: call.text matches "^ls\\b"
`)
	md := codexSkill(t, "git")
	sub := map[string]any{"agent_id": "sub-1", "agent_type": "explorer"}
	call := func(event, turn, id, cmd string, extra map[string]any) {
		m := map[string]any{"tool_name": "Bash", "tool_use_id": id, "tool_input": map[string]any{"command": cmd}}
		if event == "PostToolUse" {
			m["tool_response"] = "Exit code: 0\nOutput:\nok\n"
		}
		for k, v := range extra {
			m[k] = v
		}
		runGate(t, codexCall(event, turn, m))
	}
	stop := map[string]any{"stop_hook_active": false, "last_assistant_message": "done"}
	// Turn 1: the subagent starts and checks the status.
	runGate(t, codexCall("UserPromptSubmit", "t1", nil))
	call("PreToolUse", "t1", "c1", "git status", sub)
	call("PostToolUse", "t1", "c1", "git status", sub)
	runGate(t, codexCall("Stop", "t1", stop))
	// Turn 2: the push is blocked, the running subagent lists the files, the skill is read, the push retried.
	runGate(t, codexCall("UserPromptSubmit", "t2", nil))
	call("PreToolUse", "t2", "c2", "git push", nil)
	call("PreToolUse", "t2", "c3", "ls", sub)
	call("PostToolUse", "t2", "c3", "ls", sub)
	read := "sed -n '1,240p' " + md
	call("PreToolUse", "t2", "c4", read, nil)
	call("PostToolUse", "t2", "c4", read, nil)
	call("PreToolUse", "t2", "c5", "git push", nil)
	call("PostToolUse", "t2", "c5", "git push", nil)
	runGate(t, codexCall("Stop", "t2", stop))
	var graded []map[string]any
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			graded = append(graded, rec)
		}
	}
	if len(graded) != 1 || graded[0]["outcome"] != "fixed" || fmt.Sprint(graded[0]["checks"]) != "map[listed:true]" {
		t.Errorf("want one outcome, fixed with listed passed by the running subagent; got %v", graded)
	}
}
