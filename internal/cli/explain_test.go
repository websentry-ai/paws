package cli

import (
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/websentry-ai/paws/internal/gate"
)

// explain sets gate.DryRun for the process; put it back so later tests write audit records.
func resetDryRun(t *testing.T) { t.Cleanup(func() { gate.DryRun = false }) }

// explainEnv makes a temp repo the working directory, with a PAWS_HOME of its own, and returns the repo's rules folder.
func explainEnv(t *testing.T) string {
	t.Helper()
	resetDryRun(t)
	repo := enterRepo(t, t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(repo, "paws-home"))
	return filepath.Join(repo, ".paws")
}

// putRule writes a rule file into dir and trusts dir.
func putRule(t *testing.T, dir, name, body string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, name), body)
	trustRulesAt(t, dir)
}

func TestExplainToolPutsTextInThatToolsField(t *testing.T) {
	rules := explainEnv(t)
	putRule(t, rules, "web.md",
		"---\nname: web\nevent: pre-tool\nmatcher:\n  tool: WebFetch\n  command_regex: example\\.com\naction:\n  type: require-skill\n  skill: s\n---\n")
	code, out := captureStdout(t, func() int { return Explain([]string{"--tool", "WebFetch", "https://example.com/x"}) })
	if code != 0 || !strings.Contains(out, "input : https://example.com/x") || !strings.Contains(out, "DENY") {
		t.Errorf("explain --tool WebFetch: exit %d, output %q", code, out)
	}
}

func TestExplainWarnsAboutDuplicateRuleNames(t *testing.T) {
	rules := explainEnv(t)
	r := "---\nname: same\nevent: pre-commit\naction:\n  type: require-skill\n  skill: s\n---\n"
	putRule(t, rules, "a.md", r)
	putRule(t, rules, "b.md", r)
	_, out := captureStdout(t, func() int { return Explain([]string{"git commit -m x"}) })
	if !strings.Contains(out, `two rules named "same"`) {
		t.Errorf("no duplicate-name warning: %q", out)
	}
}

func TestExplainWithNoInputShowsUsage(t *testing.T) {
	resetDryRun(t)
	if code := Explain(nil); code != 2 {
		t.Errorf("explain with no input: exit %d, want 2", code)
	}
}

// explain shows what each check makes of the call: a retry check passes or fails, a never check is broken or not, and
// a check no case fits doesn't apply.
func TestExplainShowsChecksOnTheCall(t *testing.T) {
	rules := explainEnv(t)
	putRule(t, rules, "git.md", `---
name: git
event: pre-tool
matcher: {tool: Bash, command_regex: '\bgit\s+(commit|push)\b'}
action: {type: require-skill, skill: git}
expect:
  - id: format
    when: retry
    cases:
      - match: 'any(call.commands, # matches "^git commit\\b")'
        if: 'call.text matches "fix: "'
  - id: no-force
    when: never
    if: 'any(call.commands, # matches "^git push\\b.* -f( |$)")'
---
`)
	_, out := captureStdout(t, func() int { return Explain([]string{`git commit -m "fix: x"`}) })
	if !regexp.MustCompile(`format\s+pass\n`).MatchString(out) || !regexp.MustCompile(`no-force\s+pass`).MatchString(out) {
		t.Errorf("commit: %q", out)
	}
	_, out = captureStdout(t, func() int { return Explain([]string{"git push -f"}) })
	if !regexp.MustCompile(`format\s+doesn't apply`).MatchString(out) || !regexp.MustCompile(`no-force\s+FAIL`).MatchString(out) {
		t.Errorf("force push: %q", out)
	}
}

// An after check never counts the retry: explain says so instead of reporting a pass.
func TestExplainAfterCheckIsNotTheRetry(t *testing.T) {
	rules := explainEnv(t)
	putRule(t, rules, "git.md", "---\nname: git\nevent: pre-tool\nmatcher: {tool: Bash, command_regex: 'git push'}\naction: {type: require-skill, skill: git}\nexpect:\n  - id: checked\n    when: after\n    if: 'call.text matches \"git push\"'\n---\n")
	_, out := captureStdout(t, func() int { return Explain([]string{"git push"}) })
	if !strings.Contains(out, "checked") || !strings.Contains(out, "not the retry") {
		t.Errorf("after check: %q", out)
	}
}

// A call another rule's before check counts shows under "would count toward", and a Write takes its input as JSON.
func TestExplainCountsTowardOtherRulesAndTakesJSON(t *testing.T) {
	rules := explainEnv(t)
	putRule(t, rules, "verify.md", "---\nname: verify\nevent: pre-commit\naction: {type: require-skill, skill: v}\nexpect:\n  - id: tested\n    when: before\n    if: 'call.tool == \"Bash\" && any(call.commands, # matches \"^npm test\\\\b\")'\n---\n")
	putRule(t, rules, "env.md", "---\nname: env\nevent: pre-tool\nmatcher: {tool: Write, file_glob: '**/.env'}\naction: {type: require-skill, skill: s}\nexpect:\n  - id: no-key\n    when: retry\n    if: '!(call.text matches \"AKIA[0-9A-Z]{16}\")'\n---\n")
	_, out := captureStdout(t, func() int { return Explain([]string{"cd web && npm test"}) })
	if !strings.Contains(out, "would count toward") || !strings.Contains(out, "verify / tested (before)") {
		t.Errorf("npm test: %q", out)
	}
	// A check whose case the retry picks: npm test still counts toward it.
	putRule(t, rules, "push.md", "---\nname: push\nevent: pre-push\naction: {type: require-skill, skill: v}\nexpect:\n  - id: tested-push\n    when: before\n    cases:\n      - match: 'call.tool == \"Bash\" && any(call.commands, # matches \"^git push\")'\n        if: 'call.tool == \"Bash\" && any(call.commands, # matches \"^npm test\")'\n---\n")
	_, out = captureStdout(t, func() int { return Explain([]string{"npm test"}) })
	if !strings.Contains(out, "push / tested-push (before)") {
		t.Errorf("a cased before check: %q", out)
	}
	_, out = captureStdout(t, func() int {
		key := "AKIA" + strings.Repeat("Q", 16) // built here, so secret scanners don't flag a fake key
		return Explain([]string{"--tool", "Write", `{"file_path":"app/.env","content":"KEY=` + key + `"}`})
	})
	if !regexp.MustCompile(`no-key\s+FAIL`).MatchString(out) {
		t.Errorf("Write JSON: %q", out)
	}
}

func TestExplainInput(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		event string
		tool  string
		input map[string]any
		src   string
	}{
		{"bash by default", []string{"git", "commit", "-m", "x"}, "PreToolUse", "Bash", map[string]any{"command": "git commit -m x"}, ""},
		{"bash keeps json as text", []string{`{"command":"ls"}`}, "PreToolUse", "Bash", map[string]any{"command": `{"command":"ls"}`}, ""},
		{"tool field", []string{"--tool", "Read", "/etc/hosts"}, "PreToolUse", "Read", map[string]any{"file_path": "/etc/hosts"}, ""},
		{"tool takes whole json", []string{"--tool", "Write", `{"file_path":"a.go","content":"x"}`}, "PreToolUse", "Write", map[string]any{"file_path": "a.go", "content": "x"}, ""},
		{"tool field over bad json", []string{"--tool", "Write", "{not json"}, "PreToolUse", "Write", map[string]any{"file_path": "{not json"}, ""},
		{"mcp json", []string{"--tool", "mcp__s__t", `{"q":"x"}`}, "PreToolUse", "mcp__s__t", map[string]any{"q": "x"}, ""},
		{"mcp text", []string{"--tool", "mcp__s__t", "plain", "words"}, "PreToolUse", "mcp__s__t", map[string]any{"input": "plain words"}, ""},
		{"pre-commit is pre-tool", []string{"--event", "pre-commit", "git commit"}, "PreToolUse", "Bash", map[string]any{"command": "git commit"}, ""},
		{"session start", []string{"--event", "session-start", "resume"}, "SessionStart", "", nil, "resume"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in, err := explainInput(c.args, strings.NewReader(""))
			if err != nil {
				t.Fatal(err)
			}
			if in.HookEventName != c.event || in.ToolName != c.tool || in.Source != c.src || !reflect.DeepEqual(in.ToolInput, c.input) {
				t.Errorf("got event %q tool %q source %q input %v", in.HookEventName, in.ToolName, in.Source, in.ToolInput)
			}
		})
	}
}

func TestExplainInputFromStdin(t *testing.T) {
	in, err := explainInput([]string{"-"}, strings.NewReader(`{"hook_event_name":"PreToolUse","tool_name":"Edit","tool_input":{"file_path":"x"},"cwd":"/r"}`))
	if err != nil || in.ToolName != "Edit" || in.CWD != "/r" || in.ToolInput["file_path"] != "x" {
		t.Errorf("stdin event: %+v, %v", in, err)
	}
	if _, err := explainInput([]string{"-"}, strings.NewReader("{")); err == nil || !strings.HasPrefix(err.Error(), "bad event json:") {
		t.Errorf("bad json: %v", err)
	}
}

func TestExplainInputRejectsBadFlags(t *testing.T) {
	for _, args := range [][]string{{"--tool"}, {"x", "--event"}, {"--event", "post-tool", "x"}} {
		if _, err := explainInput(args, strings.NewReader("")); err == nil {
			t.Errorf("%q: no error", args)
		}
	}
}
