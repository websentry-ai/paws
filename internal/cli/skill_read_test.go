package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// skillMD installs a skill under the temp HOME's ~/.claude/skills and returns its SKILL.md.
func skillMD(t *testing.T, name string) string {
	t.Helper()
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".claude", "skills", name, "SKILL.md")
	writeFile(t, p, "---\nname: "+name+"\n---\n# "+name+"\n")
	return p
}

func gateCall(t *testing.T, tool string, input map[string]any, transcript string) string {
	t.Helper()
	return runGate(t, map[string]any{"hook_event_name": "PreToolUse", "cwd": t.TempDir(), "session_id": "s",
		"transcript_path": transcript, "tool_name": tool, "tool_input": input})
}

// Reading a skill's SKILL.md loads it, so a catch-all rule never denies that read: it is the call that clears the
// rule. Only a plain read counts; a read chained with anything else is gated like any command.
func TestReadingSKILLmdIsNeverGated(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "catch-all.md"), "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	for name, c := range map[string]struct {
		tool  string
		input map[string]any
	}{
		"Read tool":          {"Read", map[string]any{"file_path": md}},
		"cat":                {"Bash", map[string]any{"command": "cat " + shPath(md)}},
		"sed -n":             {"Bash", map[string]any{"command": "sed -n '1,240p' '" + md + "'"}},
		"head":               {"Bash", map[string]any{"command": "head -n 200 " + shPath(md)}},
		"/bin/cat":           {"Bash", map[string]any{"command": "/bin/cat " + shPath(md)}},
		"tail +1":            {"Bash", map[string]any{"command": "tail -n +1 " + shPath(md)}},
		"sed -e":             {"Bash", map[string]any{"command": "sed -n -e '1,240p' " + shPath(md)}},
		"bat -p":             {"Bash", map[string]any{"command": "bat -p --paging=never " + shPath(md)}},
		"a later range":      {"Bash", map[string]any{"command": "sed -n '241,480p' " + shPath(md)}},
		"other skill's file": {"Bash", map[string]any{"command": "cat " + shPath(skillMD(t, "other"))}},
		"Get-Content":        {"Bash", map[string]any{"command": "Get-Content -Raw '" + md + "'"}}, // Codex on Windows
		"gc":                 {"Bash", map[string]any{"command": "gc " + md}},
	} {
		if out := gateCall(t, c.tool, c.input, ""); out != "{}" {
			t.Errorf("%s: the read of SKILL.md was gated: %s", name, out)
		}
	}
	for name, cmd := range map[string]string{
		"chained":           "cat " + shPath(md) + " && git push",
		"redirected":        "cat " + shPath(md) + " > /tmp/x",
		"piped":             "cat " + shPath(md) + " | sh",
		"not SKILL.md":      "cat " + filepath.Join(filepath.Dir(md), "notes.md"),
		"missing file":      "cat " + filepath.Join(home, "skills", "deployer", "SKILL.md"),
		"sed script":        "sed -n 'w /tmp/x' " + shPath(md),
		"sed in place":      "sed -n -i '1p' " + shPath(md),
		"awk in place":      "awk -i inplace '{print}' " + shPath(md),
		"sed script file":   "sed -n -f s.sed 1p " + shPath(md),
		"sed expression":    "sed -n --expression='e touch x' 1p " + shPath(md),
		"awk program file":  "awk -f prog.awk " + shPath(md),
		"bat pager":         "bat --pager='sh -c x' " + shPath(md),
		"less log":          "less -o out.txt " + shPath(md),
		"head nothing":      "head -n 0 " + shPath(md),
		"awk past the top":  "awk 'NR>9999' " + shPath(md),
		"bat line range":    "bat -r 9999: " + shPath(md),
		"own cat":           "/tmp/cat " + shPath(md),
		"local cat":         "./cat " + shPath(md),
		"Get-Content piped": "Get-Content " + md + " | Set-Content out",
		"Get-Content waits": "Get-Content -Wait " + md,
	} {
		if out := gateCall(t, "Bash", map[string]any{"command": cmd}, ""); !strings.Contains(out, `"deny"`) {
			t.Errorf("%s: %q must be gated, got %s", name, cmd, out)
		}
	}
	var audit []string
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "skill_invoked" {
			audit = append(audit, rec["skill"].(string))
		}
	}
	if len(audit) != 11 {
		t.Errorf("each read of a whole SKILL.md logs skill_invoked (the later range, lines 241-480 of a 3-line file, loads nothing), got %v", audit)
	}
}

// Only a SKILL.md in a folder a harness loads skills from is a load: a plugin's skill counts, and a SKILL.md the agent
// wrote anywhere else (or a repo shipped) loads nothing and is gated like any read.
func TestOnlyASKILLmdInASkillFolderLoads(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "catch-all.md"), "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
	userHome, _ := os.UserHomeDir()
	plugin := filepath.Join(userHome, ".claude", "plugins", "cache", "acme", "tools", "1.0.0", "skills", "deployer", "SKILL.md")
	fake := filepath.Join(t.TempDir(), "x", "skills", "deployer", "SKILL.md")
	for _, p := range []string{plugin, fake} {
		writeFile(t, p, "---\nname: deployer\n---\n")
	}
	if out := gateCall(t, "Bash", map[string]any{"command": "cat " + plugin}, ""); out != "{}" {
		t.Errorf("a plugin's SKILL.md is a skill: its read must not be gated, got %s", out)
	}
	if out := gateCall(t, "Bash", map[string]any{"command": "cat " + fake}, ""); !strings.Contains(out, `"deny"`) {
		t.Errorf("a SKILL.md outside every skill folder is no load and is gated, got %s", out)
	}
	if out := gateCall(t, "Read", map[string]any{"file_path": fake}, ""); !strings.Contains(out, `"deny"`) {
		t.Errorf("a Read of a fake SKILL.md is gated too, got %s", out)
	}
}

// After a successful read of SKILL.md, the skill counts as loaded for the window; a failed read does not.
func TestReadingSKILLmdClearsTheGate(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	transcript := func(name, input string, isError bool) string {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		lines := []string{
			`{"type":"user","isSidechain":false,"message":{"role":"user","content":"push it"}}`,
			`{"type":"assistant","isSidechain":false,"message":{"model":"claude-sonnet-4-6","content":[{"type":"tool_use","id":"toolu_r","name":"` + name + `","input":` + input + `}]}}`,
			`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_r","is_error":` + map[bool]string{true: "true", false: "false"}[isError] + `,"content":"x"}]},"toolUseResult":{"stdout":"x"}}`,
		}
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	push := map[string]any{"command": "git push"}
	readInput, _ := json.Marshal(map[string]string{"file_path": md})
	catInput, _ := json.Marshal(map[string]string{"command": "sed -n '1,240p' " + shPath(md)})
	if out := gateCall(t, "Bash", push, transcript("Read", string(readInput), false)); out != "{}" {
		t.Errorf("a Read of SKILL.md should clear the gate, got %s", out)
	}
	if out := gateCall(t, "Bash", push, transcript("Bash", string(catInput), false)); out != "{}" {
		t.Errorf("a sed -n read of SKILL.md should clear the gate, got %s", out)
	}
	// A read from inside the skill's folder names the file alone; the record's cwd places it.
	rel := transcript("Bash", `{"command":"cat SKILL.md"}`, false)
	data, _ := os.ReadFile(rel)
	os.WriteFile(rel, []byte(strings.ReplaceAll(string(data), `"type":"assistant",`, `"type":"assistant","cwd":`+jsonString(filepath.Dir(md))+`,`)), 0o600)
	if out := gateCall(t, "Bash", push, rel); out != "{}" {
		t.Errorf("cat SKILL.md run in the skill's folder should clear the gate, got %s", out)
	}
	if out := gateCall(t, "Bash", push, transcript("Read", string(readInput), true)); !strings.Contains(out, `"deny"`) {
		t.Errorf("a failed read loads nothing, got %s", out)
	}
	// A read of the whole file stops counting once the file is deleted, as it would once the file changed.
	done := transcript("Bash", `{"command":"cat `+shPath(md)+`"}`, false)
	if out := gateCall(t, "Bash", push, done); out != "{}" {
		t.Errorf("a whole read of the SKILL.md counts, got %s", out)
	}
	os.Remove(md)
	if out := gateCall(t, "Bash", push, done); !strings.Contains(out, `"deny"`) {
		t.Errorf("the SKILL.md was deleted after the read: the load no longer counts, got %s", out)
	}
	recs := auditLines(t, home)
	if len(recs) < 2 || recs[0]["satisfied_by"] != "skill-load" || recs[0]["harness"] != "claude-code" || recs[0]["model"] != "claude-sonnet-4-6" {
		t.Errorf("want a skill-load allow with harness and model, got %v", recs)
	}
}

// A deny names the skill's SKILL.md once paws finds it, and a fallback when it doesn't.
func TestDenyNamesTheSkillFile(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "catch-all.md"), "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
	want := `paws (rule catch-all): this needs the "deployer" skill. Load or read it (the deployer skill's SKILL.md), then run the command again.`
	if r := deny(t, "ls"); r != want {
		t.Errorf("no SKILL.md installed: got %q, want %q", r, want)
	}
	md := skillMD(t, "deployer")
	want = `paws (rule catch-all): this needs the "deployer" skill. Load or read it (` + md + `), then run the command again.`
	if r := deny(t, "ls"); r != want {
		t.Errorf("SKILL.md installed: got %q, want %q", r, want)
	}
}

// Sync uploads the harness and model a record carries, and leaves them out when the record has none.
func TestSyncUploadsHarnessAndModel(t *testing.T) {
	home, srv := syncEnv(t)
	appendLines(t, filepath.Join(home, "audit.log"),
		actionLine("2026-10-01T10:00:08Z", `"tool":"Bash","action":"ls","harness":"claude-code","model":"claude-opus-4-7"`),
		actionLine("2026-10-01T10:00:09Z", `"tool":"Bash","action":"ls"`),
	)
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync exit %d: %q", code, out)
	}
	got := decodeSync(t, srv.bodies[0])
	if len(got) != 2 || got[0]["harness"] != "claude-code" || got[0]["model"] != "claude-opus-4-7" {
		t.Fatalf("want harness and model on the first record, got %v", got)
	}
	if _, ok := got[1]["harness"]; ok {
		t.Errorf("a record without a harness uploads none (the portal takes it as claude-code): %v", got[1])
	}
}

// A finished SKILL.md read is logged as the skill load it is, never with the file's path.
func TestSKILLmdReadLogsASkillAction(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	md := skillMD(t, "deployer")
	runGate(t, map[string]any{"hook_event_name": "PostToolUse", "cwd": t.TempDir(), "session_id": "s",
		"tool_name": "Bash", "tool_input": map[string]any{"command": "cat " + shPath(md)}})
	n := 0
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "action" {
			n++
			if rec["tool"] != "Skill" || rec["action"] != "skill" || rec["command"] != nil {
				t.Errorf("want a Skill action with no command, got %v", rec)
			}
		}
	}
	if n != 1 {
		t.Errorf("want one action record, got %d", n)
	}
}

// A skill counts as loaded once the reads that succeeded print every line of its SKILL.md, in any order.
func TestSKILLmdReadsLoadWhenTheyCoverTheFile(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	var body strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&body, "line %d\n", i)
	}
	os.WriteFile(md, []byte(body.String()), 0o644)
	// reads writes a transcript of successful calls, each a Bash command or a Read input as JSON.
	reads := func(calls ...map[string]any) string {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		lines := []string{`{"type":"user","isSidechain":false,"message":{"role":"user","content":"push it"}}`}
		for i, c := range calls {
			name := "Bash"
			if _, ok := c["file_path"]; ok {
				name = "Read"
			}
			in, _ := json.Marshal(c)
			id := fmt.Sprintf("toolu_%d", i)
			lines = append(lines,
				`{"type":"assistant","isSidechain":false,"message":{"content":[{"type":"tool_use","id":"`+id+`","name":"`+name+`","input":`+string(in)+`}]}}`,
				`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"`+id+`","is_error":false,"content":"x"}]}}`)
		}
		os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
		return p
	}
	bash := func(cmd string) map[string]any { return map[string]any{"command": cmd} }
	// Past 2000 lines, a Read without a limit is cut: it doesn't cover a longer file.
	long := skillMD(t, "long-skill")
	os.WriteFile(long, []byte(strings.Repeat("x\n", 2500)), 0o644)
	writeRule(t, filepath.Join(home, "long.md"), "name: long\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: make long\naction:\n  type: require-skill\n  skill: long-skill\n")
	if out := gateCall(t, "Bash", map[string]any{"command": "make long"}, reads(map[string]any{"file_path": long})); !strings.Contains(out, `"deny"`) {
		t.Errorf("a default Read of a 2500-line skill stops at 2000 lines: not loaded, got %s", out)
	}
	if out := gateCall(t, "Bash", map[string]any{"command": "make long"}, reads(map[string]any{"file_path": long}, map[string]any{"file_path": long, "offset": 2001})); out != "{}" {
		t.Errorf("a second Read from line 2001 covers the rest, got %s", out)
	}
	push := map[string]any{"command": "git push"}
	for name, c := range map[string]struct {
		calls  []map[string]any
		loaded bool
	}{
		"1,240p then 241,480p":    {[]map[string]any{bash("sed -n '1,240p' " + shPath(md)), bash("sed -n '241,480p' " + shPath(md))}, true},
		"the chunks out of order": {[]map[string]any{bash("sed -n '241,480p' " + shPath(md)), bash("sed -n '1,240p' " + shPath(md))}, true},
		"1,240p alone":            {[]map[string]any{bash("sed -n '1,240p' " + shPath(md))}, false},
		"head -n 5":               {[]map[string]any{bash("head -n 5 " + shPath(md))}, false},
		"a gap between chunks":    {[]map[string]any{bash("sed -n '1,100p' " + shPath(md)), bash("sed -n '102,300p' " + shPath(md))}, false},
		"head, then tail +201":    {[]map[string]any{bash("head -n 200 " + shPath(md)), bash("tail -n +201 " + shPath(md))}, true},
		"full cat":                {[]map[string]any{bash("cat " + shPath(md))}, true},
		"Read in two parts":       {[]map[string]any{{"file_path": md, "limit": 150}, {"file_path": md, "offset": 151, "limit": 150}}, true},
		"Read of a part":          {[]map[string]any{{"file_path": md, "offset": 100}}, false},
		"Read of the whole file":  {[]map[string]any{{"file_path": md}}, true},
		"awk NR<1 prints nothing": {[]map[string]any{bash("awk 'NR<1' " + shPath(md))}, false},
	} {
		out := gateCall(t, "Bash", push, reads(c.calls...))
		if loaded := out == "{}"; loaded != c.loaded {
			t.Errorf("%s: loaded %v, want %v (%s)", name, loaded, c.loaded, out)
		}
	}
}

// A read made before the SKILL.md changed printed an older version: it doesn't load the skill as it is now.
func TestASKILLmdReadBeforeTheFileChangedDoesntCount(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	in, _ := json.Marshal(map[string]string{"command": "cat " + shPath(md)})
	log := func(at time.Time) string {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		ts := at.UTC().Format(time.RFC3339Nano)
		os.WriteFile(p, []byte(strings.Join([]string{
			`{"type":"user","isSidechain":false,"message":{"role":"user","content":"push it"}}`,
			`{"type":"assistant","isSidechain":false,"timestamp":"` + ts + `","message":{"content":[{"type":"tool_use","id":"toolu_r","name":"Bash","input":` + string(in) + `}]}}`,
			`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_r","is_error":false,"content":"x"}]}}`,
		}, "\n")+"\n"), 0o600)
		return p
	}
	push := map[string]any{"command": "git push"}
	if out := gateCall(t, "Bash", push, log(time.Now().Add(time.Minute))); out != "{}" {
		t.Errorf("a read after the file's last change loads it, got %s", out)
	}
	if out := gateCall(t, "Bash", push, log(time.Now().Add(-time.Hour))); !strings.Contains(out, `"deny"`) {
		t.Errorf("a read from before the file changed doesn't, got %s", out)
	}
	// The same old read echoed in a request blob, which has no time, is still the old read.
	blob := `{"type":"api-request-blob","hash":"h1","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_r","name":"Bash","input":` + string(in) + `}]}}`
	old := log(time.Now().Add(-time.Hour))
	data, _ := os.ReadFile(old)
	lines := strings.SplitN(string(data), "\n", 2) // the blob after the prompt, before the call's own record
	os.WriteFile(old, []byte(lines[0]+"\n"+blob+"\n"+lines[1]), 0o600)
	if out := gateCall(t, "Bash", push, old); !strings.Contains(out, `"deny"`) {
		t.Errorf("a blob copy of a read from before the change doesn't count either, got %s", out)
	}
}

// A read counts only for what reached the agent: Claude Code shows a long output as a 2KB preview, so a cat of a big
// SKILL.md loads it only once later reads cover the rest.
func TestACutReadCoversOnlyWhatTheAgentSaw(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	var body strings.Builder
	for i := 1; i <= 1000; i++ {
		fmt.Fprintf(&body, "rule line %d with enough text to make the file long\n", i)
	}
	os.WriteFile(md, []byte(body.String()), 0o644)
	preview := "<persisted-output>\nOutput too large (52.1KB). Full output saved to: /x/tool-results/b1.txt\n\nPreview (first 2KB):\n"
	for i := 1; i <= 40; i++ {
		preview += fmt.Sprintf("rule line %d with enough text to make the file long\n", i)
	}
	preview += "rule line 41 with eno"
	log := func(results ...[2]string) string { // each a command and the tool_result the agent got
		p := filepath.Join(t.TempDir(), "s.jsonl")
		lines := []string{`{"type":"user","isSidechain":false,"message":{"role":"user","content":"push it"}}`}
		for i, r := range results {
			in, _ := json.Marshal(map[string]string{"command": r[0]})
			out, _ := json.Marshal(r[1])
			id := fmt.Sprintf("toolu_%d", i)
			lines = append(lines,
				`{"type":"assistant","isSidechain":false,"message":{"content":[{"type":"tool_use","id":"`+id+`","name":"Bash","input":`+string(in)+`}]}}`,
				`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"`+id+`","is_error":false,"content":`+string(out)+`}]}}`)
		}
		os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
		return p
	}
	push := map[string]any{"command": "git push"}
	if out := gateCall(t, "Bash", push, log([2]string{"cat " + shPath(md), preview})); !strings.Contains(out, `"deny"`) {
		t.Errorf("a cat shown as a 40-line preview doesn't load a 1000-line skill, got %s", out)
	}
	rest := [2]string{"sed -n '41,1000p' " + shPath(md), "rule line 41 ..."}
	if out := gateCall(t, "Bash", push, log([2]string{"cat " + shPath(md), preview}, rest)); out != "{}" {
		t.Errorf("the preview's 40 lines and lines 41-1000 cover it, got %s", out)
	}
	// tail -n 1000 of the 1000 lines starts at line 1: its preview covers lines 1-40 as cat's does.
	if out := gateCall(t, "Bash", push, log([2]string{"tail -n 1000 " + shPath(md), preview}, rest)); out != "{}" {
		t.Errorf("a cut tail -n 1000 shows lines 1-40; with 41-1000 that covers it, got %s", out)
	}
	claudeCut := "rule line 1\nrule line 2\n... [996 lines truncated] ...\nrule line 999\nrule line 1000\n"
	if out := gateCall(t, "Bash", push, log([2]string{"cat " + shPath(md), claudeCut})); !strings.Contains(out, `"deny"`) {
		t.Errorf("an output Claude Code cut with [N lines truncated] covers only its first lines, got %s", out)
	}
	// A skill line that only mentions a cut, in a sentence, is not one.
	os.WriteFile(md, []byte("Codex can print ... 12 lines truncated ... when output is long.\n"), 0o644)
	if out := gateCall(t, "Bash", push, log([2]string{"cat " + shPath(md), "Codex can print ... 12 lines truncated ... when output is long.\n"})); out != "{}" {
		t.Errorf("a full read of a skill that mentions a cut loads it, got %s", out)
	}
	os.WriteFile(md, []byte(body.String()), 0o644)
	codexCut := "rule line 1\nrule line 2\n…48211 tokens truncated…\nrule line 1000\n"
	if out := gateCall(t, "Bash", push, log([2]string{"cat " + shPath(md), codexCut})); !strings.Contains(out, `"deny"`) {
		t.Errorf("an output cut in the middle covers only its first lines, got %s", out)
	}
}

// A Skill tool load counts only while its SKILL.md is unchanged: once the file changes, the agent loads it again.
func TestSkillLoadBeforeTheSKILLmdChangedIsNoLoad(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "catch-all.md"), "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	at := time.Now().Add(-time.Minute)
	ts := at.UTC().Format(time.RFC3339Nano)
	transcript := filepath.Join(t.TempDir(), "s.jsonl")
	writeFile(t, transcript, `{"type":"user","isSidechain":false,"timestamp":"`+at.Add(-time.Second).UTC().Format(time.RFC3339Nano)+`","message":{"role":"user","content":"deploy"}}`+"\n"+
		`{"type":"assistant","isSidechain":false,"timestamp":"`+ts+`","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Skill","input":{"skill":"deployer"}}]}}`+"\n"+
		`{"type":"user","isSidechain":false,"timestamp":"`+ts+`","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"Launching skill: deployer"}]},"toolUseResult":{"success":true,"commandName":"deployer"}}`+"\n")
	gated := func() bool {
		return strings.Contains(runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "s", "cwd": t.TempDir(),
			"transcript_path": transcript, "tool_name": "Bash", "tool_input": map[string]any{"command": "ls"}}), `"deny"`)
	}
	os.Chtimes(md, at.Add(-time.Hour), at.Add(-time.Hour))
	if gated() {
		t.Error("loaded after the SKILL.md last changed: the call passes")
	}
	os.Chtimes(md, time.Now(), time.Now())
	if !gated() {
		t.Error("the SKILL.md changed after the load: the call needs a new load")
	}
}

// A reader that can run a command or write a file is no plain read of SKILL.md: a catch-all rule gates it like any
// command. Only the print forms pass.
func TestCommandRunningReadsOfSKILLmdAreGated(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "catch-all.md"), "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	gated := func(cmd string) bool {
		return strings.Contains(gateCall(t, "Bash", map[string]any{"command": cmd}, ""), `"deny"`)
	}
	for _, cmd := range []string{
		"sed -n '1,5p;e touch x' " + shPath(md), "sed -n '1e id' " + shPath(md), "sed -n 'w out' " + shPath(md), "sed -n 'W out' " + shPath(md),
		"sed -n 's/a/id/e' " + shPath(md), "sed -n -f s.sed " + shPath(md), "sed -n -e 1p -e 'w out' " + shPath(md),
		`awk '{system("id")}' ` + shPath(md), `awk '{print | "sh"}' ` + shPath(md), `awk '{print > "out"}' ` + shPath(md), `awk 'BEGIN{system("id")}' ` + shPath(md),
		"LESSOPEN='|id %s' less " + shPath(md), "less " + shPath(md), "more " + shPath(md), "bat --pager=sh " + shPath(md), "bat --pager sh " + shPath(md),
		"cat " + shPath(md) + " > out", "cat " + shPath(md) + " 2>/dev/null", "FOO=1 cat " + shPath(md), "PAGER=sh bat " + shPath(md),
	} {
		if !gated(cmd) {
			t.Errorf("not a plain read, so it is gated: %s", cmd)
		}
	}
	for _, cmd := range []string{"sed -n '1,240p' " + shPath(md), "sed -n '10,$p' " + shPath(md), "awk 'NR<=200' " + shPath(md), "bat -p " + shPath(md), "cat " + shPath(md)} {
		if gated(cmd) {
			t.Errorf("a plain read passes: %s", cmd)
		}
	}
}

// A plain read of several SKILL.md files at once (as Codex desktop does: cat a/SKILL.md b/SKILL.md) is a load of
// each skill it prints whole. The read itself is never gated; a read that also prints another file is a command.
func TestReadingSeveralSKILLmdFilesLoadsEach(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: deployer\n")
	writeRule(t, filepath.Join(home, "catch-all.md"), "name: catch-all\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: ^cat\naction:\n  type: require-skill\n  skill: other\n")
	md, other := skillMD(t, "deployer"), skillMD(t, "other")
	notes := filepath.Join(t.TempDir(), "notes.txt")
	writeFile(t, notes, "x\n")
	read := "cat " + shPath(other) + " " + shPath(md)
	if out := gateCall(t, "Bash", map[string]any{"command": read}, ""); out != "{}" {
		t.Errorf("a read of two SKILL.md files is never gated, got %s", out)
	}
	if out := gateCall(t, "Bash", map[string]any{"command": "cat " + shPath(md) + " " + shPath(notes)}, ""); !strings.Contains(out, `"deny"`) {
		t.Errorf("a read that also prints another file is a command the cat rule gates, got %s", out)
	}
	transcript := func(output string) string {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		in, _ := json.Marshal(map[string]string{"command": read})
		res, _ := json.Marshal(output)
		writeFile(t, p, `{"type":"user","isSidechain":false,"message":{"role":"user","content":"push it"}}`+"\n"+
			`{"type":"assistant","isSidechain":false,"message":{"content":[{"type":"tool_use","id":"toolu_r","name":"Bash","input":`+string(in)+`}]}}`+"\n"+
			`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_r","content":`+string(res)+`}]},"toolUseResult":{"stdout":"x"}}`+"\n")
		return p
	}
	push := map[string]any{"command": "git push"}
	if out := gateCall(t, "Bash", push, transcript("# other\n# deployer\n")); out != "{}" {
		t.Errorf("the read loaded deployer, the second file, got %s", out)
	}
	if out := gateCall(t, "Bash", push, transcript("# other\n…400 tokens truncated…\n")); !strings.Contains(out, `"deny"`) {
		t.Errorf("a cut read of several files covers none of them, got %s", out)
	}
}

// head -v and tail -v print a "==> file <==" header, which a cut read would count as a line of the skill: they are
// no plain read of a SKILL.md.
func TestVerboseHeadOrTailIsNoSKILLmdRead(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "catch-all.md"), "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	for _, cmd := range []string{"head -v -n 300 " + shPath(md), "tail -v -n +1 " + shPath(md)} {
		if !strings.Contains(gateCall(t, "Bash", map[string]any{"command": cmd}, ""), `"deny"`) {
			t.Errorf("%s: not a plain read", cmd)
		}
	}
	if strings.Contains(gateCall(t, "Bash", map[string]any{"command": "head -q -n 300 " + shPath(md)}, ""), `"deny"`) {
		t.Error("head -q prints no header: a plain read")
	}
}

// When a personal and a project skill share a name, the deny names the one Claude Code resolves (personal first),
// and only a read of that file loads it: the other copy holds other instructions.
func TestOnlyTheResolvedSkillsReadLoads(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: deployer\n")
	personal := skillMD(t, "deployer")
	repo := t.TempDir()
	project := filepath.Join(repo, ".claude", "skills", "deployer", "SKILL.md")
	writeFile(t, project, "---\nname: deployer\n---\n# other rules\n")
	push := func(read string) string {
		p := filepath.Join(t.TempDir(), "s.jsonl")
		in, _ := json.Marshal(map[string]string{"command": "cat " + read})
		writeFile(t, p, `{"type":"user","isSidechain":false,"message":{"role":"user","content":"push it"}}`+"\n"+
			`{"type":"assistant","isSidechain":false,"message":{"content":[{"type":"tool_use","id":"toolu_r","name":"Bash","input":`+string(in)+`}]}}`+"\n"+
			`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_r","content":"x"}]},"toolUseResult":{"stdout":"x"}}`+"\n")
		return runGate(t, map[string]any{"hook_event_name": "PreToolUse", "cwd": repo, "session_id": "s", "transcript_path": p,
			"tool_name": "Bash", "tool_input": map[string]any{"command": "git push"}})
	}
	if out := push(project); !strings.Contains(out, `"deny"`) {
		t.Errorf("the project copy isn't the skill the deny names, got %s", out)
	}
	if out := push(personal); out != "{}" {
		t.Errorf("a read of the resolved SKILL.md loads it, got %s", out)
	}
}
