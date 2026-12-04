package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// pawsBin is the paws binary TestMain builds once for every test here.
var pawsBin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "paws-e2e")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	pawsBin = filepath.Join(dir, "paws")
	if runtime.GOOS == "windows" {
		pawsBin += ".exe"
	}
	if out, err := exec.Command("go", "build", "-o", pawsBin, ".").CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "go build: %v\n%s", err, out)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// runGate feeds stdin to `paws gate` for the user at home and returns what it printed. The gate must exit 0. Every
// config dir paws reads is under home, so the developer's own rules and skills never reach the test.
func runGate(t *testing.T, home, stdin string) string {
	t.Helper()
	cmd := exec.Command(pawsBin, "gate")
	cmd.Env = append(os.Environ(), "HOME="+home, "USERPROFILE="+home, "PAWS_HOME="+filepath.Join(home, ".paws"),
		"CLAUDE_CONFIG_DIR="+filepath.Join(home, ".claude"), "CODEX_HOME="+filepath.Join(home, ".codex"))
	cmd.Stdin = bytes.NewReader([]byte(stdin))
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		t.Fatalf("paws gate must exit 0, got: %v", err)
	}
	return stdout.String()
}

// ruleRepo is a git repo with a .paws folder whose rules the user at home trusts.
func ruleRepo(t *testing.T, home string) string {
	t.Helper()
	repo := t.TempDir()
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustMkdirAll(t, filepath.Join(repo, ".paws"))
	trustRepo(t, home, repo)
	return repo
}

// TestGateFailsOpen: whatever paws gate is fed, it always prints a valid decision and exits 0.
func TestGateFailsOpen(t *testing.T) {
	home := t.TempDir()
	cases := []struct {
		name  string
		stdin string
	}{
		{"empty stdin", ""},
		{"garbage json", "not json at all"},
		{"empty object", "{}"},
		{"unknown tool", `{"hook_event_name":"PreToolUse","tool_name":"Frobnicate","tool_input":{}}`},
		{"no matching rule", `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := runGate(t, home, c.stdin); got != "{}" {
				t.Errorf("expected an allow decision {}, got %q", got)
			}
		})
	}
}

func TestGateDeniesAnUnloadedSkill(t *testing.T) {
	home := t.TempDir()
	repo := ruleRepo(t, home)
	mustWriteFile(t, filepath.Join(repo, ".paws", "rm.md"),
		"---\nname: rm-skill\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: rm -rf\naction:\n  type: require-skill\n  skill: s\n---\n")

	got := runGate(t, home, `{"cwd":`+jsonString(repo)+`,"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"rm -rf /tmp/x"}}`)
	if !bytes.Contains([]byte(got), []byte(`"permissionDecision":"deny"`)) {
		t.Errorf("expected a deny decision, got %q", got)
	}
}

// A rule written for a removed action (or the removed user-prompt event) is skipped with a
// notice; it never denies, and the require-skill rules beside it still work.
func TestGateSkipsRemovedActionRules(t *testing.T) {
	home := t.TempDir()
	repo := ruleRepo(t, home)
	mustWriteFile(t, filepath.Join(repo, ".paws", "old-block.md"),
		"---\nname: old-block\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: rm -rf\naction:\n  type: block\n---\n")
	mustWriteFile(t, filepath.Join(repo, ".paws", "old-prompt.md"),
		"---\nname: old-prompt\nevent: user-prompt\naction:\n  type: prompt-inject\n  message: hi\n---\n")

	rm := `{"cwd":` + jsonString(repo) + `,"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"rm -rf /tmp/x"}}`
	if got := runGate(t, home, rm); bytes.Contains([]byte(got), []byte("deny")) || !bytes.Contains([]byte(got), []byte("2 rule file(s) failed to parse")) {
		t.Errorf("removed actions must be skipped with a notice, got %q", got)
	}
	// UserPromptSubmit runs no rules: it stays a silent allow, without rule notices, whatever the rule files say.
	prompt := `{"cwd":` + jsonString(repo) + `,"hook_event_name":"UserPromptSubmit","prompt":"hi"}`
	if got := runGate(t, home, prompt); bytes.Contains([]byte(got), []byte("decision")) || bytes.Contains([]byte(got), []byte("systemMessage")) {
		t.Errorf("UserPromptSubmit must allow silently, got %q", got)
	}

	mustWriteFile(t, filepath.Join(repo, ".paws", "skill.md"),
		"---\nname: rm-skill\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: rm -rf\naction:\n  type: require-skill\n  skill: s\n---\n")
	if got := runGate(t, home, rm); !bytes.Contains([]byte(got), []byte(`"permissionDecision":"deny"`)) || !bytes.Contains([]byte(got), []byte(`\"s\" skill`)) {
		t.Errorf("the require-skill rule beside the skipped ones should still deny, got %q", got)
	}
}

// The full wire path for the skill unlock: a real transcript file on disk, its path
// arriving only as transcript_path in the hook payload.
func TestGateSkillUnlockOverTheWire(t *testing.T) {
	home := t.TempDir()
	repo := ruleRepo(t, home)
	mustWriteFile(t, filepath.Join(repo, ".paws", "release.md"),
		"---\nname: release-gate\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: ^echo release-\naction:\n  type: require-skill\n  skill: release-checklist\n---\n")

	loaded := filepath.Join(repo, "loaded.jsonl")
	mustWriteFile(t, loaded,
		`{"type":"user","isSidechain":false,"toolUseResult":{"success":true,"commandName":"release-checklist"}}`+"\n"+
			`{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[]}}`+"\n")
	never := filepath.Join(repo, "never.jsonl")
	mustWriteFile(t, never, `{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[]}}`+"\n")

	cases := []struct {
		name       string
		transcript string
		wantDeny   bool
	}{
		{"skill loaded in window", loaded, false},
		{"skill never loaded", never, true},
		{"transcript path missing from payload", "", true},
		{"transcript file does not exist", filepath.Join(repo, "gone.jsonl"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := `{"cwd":` + jsonString(repo) + `,"transcript_path":` + jsonString(c.transcript) +
				`,"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"echo release-1.2.0"}}`
			got := runGate(t, home, in)
			if denied := bytes.Contains([]byte(got), []byte(`"permissionDecision":"deny"`)); denied != c.wantDeny {
				t.Errorf("denied = %v, want %v (output %q)", denied, c.wantDeny, got)
			}
		})
	}
}

// trustRepo trusts repo's own rules for the user at home, as `paws trust` run there would.
func trustRepo(t *testing.T, home, repo string) {
	t.Helper()
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(map[string][]string{"repos": {real}})
	mustMkdirAll(t, filepath.Join(home, ".paws"))
	mustWriteFile(t, filepath.Join(home, ".paws", "trusted.json"), string(data))
}

// jsonString is s as a JSON string: a Windows path's backslashes need escaping there.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func mustMkdirAll(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWriteFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
