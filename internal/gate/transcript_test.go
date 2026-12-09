package gate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Line shapes below are copied from real Claude Code transcripts, including the
// polymorphic toolUseResult (object for tool results, bare string for hook denials).
const (
	lnAssistant = `{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo release-1.2.0"}}]}}`
	lnSkillOK   = `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_0","content":"Launching skill: release-checklist"}]},"toolUseResult":{"success":true,"commandName":"release-checklist"}}`
	lnSkillFail = `{"type":"user","isSidechain":false,"toolUseResult":{"success":false,"commandName":"release-checklist"}}`
	lnSkillSide = `{"type":"user","isSidechain":true,"toolUseResult":{"success":true,"commandName":"release-checklist"}}`
	lnDenyStr   = `{"type":"user","isSidechain":false,"toolUseResult":"Error: Announcing a release requires the release-checklist skill first."}`
	lnCompact   = `{"type":"system","subtype":"compact_boundary","isSidechain":false,"compactMetadata":{"trigger":"auto","preTokens":129149}}`
	lnAttach    = `{"type":"attachment","isSidechain":false,"attachment":{"type":"hook_success","hookName":"PreToolUse:Bash","stdout":"{}"}}`
	lnGarbage   = `not json at all`

	// A message the user typed. An interactive session tags it origin human; a headless (-p) run leaves origin out.
	lnPrompt         = `{"type":"user","isSidechain":false,"promptId":"p1","origin":{"kind":"human"},"message":{"role":"user","content":"commit and push it"}}`
	lnPromptHeadless = `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"text","text":"commit and push it"}]}}`
	// User records the user did not type: a loaded skill's text, a background task finishing, a compaction summary.
	lnSkillBody      = `{"type":"user","isSidechain":false,"isMeta":true,"message":{"role":"user","content":[{"type":"text","text":"Base directory for this skill: /x"}]}}`
	lnTaskNote       = `{"type":"user","isSidechain":false,"origin":{"kind":"task-notification"},"message":{"role":"user","content":"<task-notification>done</task-notification>"}}`
	lnCompactSummary = `{"type":"user","isSidechain":false,"isCompactSummary":true,"message":{"role":"user","content":"This session is being continued from a previous conversation."}}`
)

// responses is n agent responses, each a tool call and its result: what one user message can set off.
func responses(n int) []string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out,
			fmt.Sprintf(`{"type":"assistant","isSidechain":false,"message":{"id":"msg_%d","content":[{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{"command":"ls"}}]}}`, i, i),
			fmt.Sprintf(`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%d","content":"ok"}]},"toolUseResult":{"stdout":"ok"}}`, i))
	}
	return out
}

// turns is n user messages after the load, each answered with a few tool calls.
func turns(n int, prompt string) []string {
	var out []string
	for i := 0; i < n; i++ {
		out = append(out, prompt)
		out = append(out, responses(3)...)
	}
	return out
}

// A turn is one user message and everything the agent does to answer it, however many tool calls that takes.
func TestWindowCountsUserMessagesNotToolCalls(t *testing.T) {
	loaded := func(lines ...[]string) bool {
		var all []string
		for _, l := range lines {
			all = append(all, l...)
		}
		return skillLoaded(write(t, all...), "release-checklist", DefaultSkillWindow, "")
	}
	load := []string{lnPrompt, lnSkillOK, lnSkillBody}
	if !loaded(load, responses(200)) {
		t.Error("200 tool calls answering the message that loaded the skill are still that one turn")
	}
	if !loaded(load, turns(19, lnPrompt)) {
		t.Error("19 user messages after the one that loaded the skill: the load is in the last 20 turns")
	}
	if loaded(load, turns(20, lnPrompt)) {
		t.Error("20 user messages after the one that loaded the skill: the load is 21 turns back")
	}
	if loaded(load, turns(20, lnPromptHeadless)) {
		t.Error("a headless run's messages carry no origin and still count as turns")
	}
	harness := map[string]string{"skill text": lnSkillBody, "task notification": lnTaskNote, "compaction summary": lnCompactSummary,
		// Older and headless logs carry no origin; the content marks what Claude Code wrote itself.
		"slash-command output":             `{"type":"user","isSidechain":false,"message":{"role":"user","content":"<local-command-stdout>ok</local-command-stdout>"}}`,
		"task notification without origin": `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"text","text":"<task-notification>done</task-notification>"}]}}`,
		"shell escape output":              `{"type":"user","isSidechain":false,"message":{"role":"user","content":"<bash-stdout>ok</bash-stdout>"}}`}
	for name, ln := range harness {
		if !loaded(load, turns(30, ln)) {
			t.Errorf("a %s is not a user message and must not use up the window", name)
		}
	}
}

func write(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "transcript.jsonl")
	body := ""
	for _, l := range lines {
		body += l + "\n"
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSkillLoaded(t *testing.T) {
	cases := []struct {
		name   string
		lines  []string
		window int
		want   bool
	}{
		{"load then retry", []string{lnDenyStr, lnSkillOK, lnAttach, lnAssistant}, 20, true},
		{"no load at all", []string{lnDenyStr, lnAssistant, lnAssistant}, 20, false},
		{"failed load does not count", []string{lnSkillFail, lnAssistant}, 20, false},
		{"sidechain load does not count", []string{lnSkillSide, lnAssistant}, 20, false},
		{"string toolUseResult is skipped, not fatal", []string{lnSkillOK, lnDenyStr, lnAssistant}, 20, true},
		{"garbage lines are skipped", []string{lnSkillOK, lnGarbage, lnAssistant}, 20, true},
		{"attachments do not consume the window", []string{lnSkillOK, lnAttach, lnAttach, lnAttach, lnAssistant}, 1, true},
		{"compaction ends the search", []string{lnSkillOK, lnCompact, lnAssistant}, 20, false},
		{"window of 1 covers only the current turn", []string{lnSkillOK, lnPrompt, lnAssistant}, 1, false},
		{"window of 2 reaches one turn back", []string{lnSkillOK, lnPrompt, lnAssistant}, 2, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := skillLoaded(write(t, c.lines...), "release-checklist", c.window, ""); got != c.want {
				t.Fatalf("SkillLoaded = %v, want %v", got, c.want)
			}
		})
	}
}

func TestSkillLoadedFailsClosed(t *testing.T) {
	ok := write(t, lnSkillOK, lnAssistant)
	cases := []struct {
		name        string
		path, skill string
		window      int
	}{
		{"no transcript path", "", "release-checklist", 20},
		{"missing file", filepath.Join(t.TempDir(), "gone.jsonl"), "release-checklist", 20},
		{"empty file", write(t), "release-checklist", 20},
		{"no skill named", ok, "", 20},
		{"zero window", ok, "release-checklist", 0},
		{"different skill", ok, "other-skill", 20},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if skillLoaded(c.path, c.skill, c.window, "") {
				t.Fatal("SkillLoaded = true, want false")
			}
		})
	}
}

// One turn's tool output can run to megabytes (20 user messages span 4 to 16 MB in real sessions), so the
// scan reads back as far as the window goes, not a fixed tail: a load 5 MB back in the same turn still counts.
func TestSkillLoadedReadsBackAsFarAsTheWindow(t *testing.T) {
	lines := []string{lnPrompt, lnSkillOK}
	pad := `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":"x"}]},"toolUseResult":{"stdout":"` + strings.Repeat("p", 4096) + `"}}`
	for i := 0; i < 1280; i++ {
		lines = append(lines, pad)
	}
	lines = append(lines, lnAssistant)
	p := write(t, lines...)
	if fi, err := os.Stat(p); err != nil || fi.Size() < 5<<20 {
		t.Fatalf("fixture must be over 5 MB: %v %v", fi, err)
	}
	if !skillLoaded(p, "release-checklist", DefaultSkillWindow, "") {
		t.Fatal("a load 5 MB back in the current turn was not found")
	}
}

func BenchmarkSkillLoaded(b *testing.B) {
	lines := make([]string, 0, 2000)
	for i := 0; i < 1000; i++ {
		lines = append(lines, lnAttach, fmt.Sprintf(`{"type":"user","isSidechain":false,"toolUseResult":{"stdout":"%s"}}`, strings.Repeat("o", 512)))
	}
	lines = append(lines, lnSkillOK, lnAssistant)
	p := filepath.Join(b.TempDir(), "t.jsonl")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		skillLoaded(p, "release-checklist", 20, "")
	}
}

// A load further back than maxWindowBytes counts as not loaded: the scan stops there.
func TestSkillLoadedStopsAtTheReadLimit(t *testing.T) {
	orig := maxWindowBytes
	maxWindowBytes = 64 << 10
	t.Cleanup(func() { maxWindowBytes = orig })
	lines := []string{lnPrompt, lnSkillOK}
	pad := `{"type":"assistant","isSidechain":false,"message":{"id":"m","content":[{"type":"text","text":"` + strings.Repeat("p", 4096) + `"}]}}`
	for i := 0; i < 20; i++ {
		lines = append(lines, pad)
	}
	if skillLoaded(write(t, lines...), "release-checklist", DefaultSkillWindow, "") {
		t.Error("a load past the read limit was found")
	}
}

// Request blobs, shapes copied from a Claude Code 2.1.312 interactive transcript. The blobs
// reach the file when a request goes out; the user/assistant records for the same messages
// can land later, after the next tool call's hook already ran.
const (
	lnBlobSkillCall = `{"type":"api-request-blob","hash":"h1","message":{"role":"assistant","content":[{"type":"text","text":"Loading it first."},{"type":"tool_use","id":"toolu_s1","name":"Skill","input":{"skill":"release-checklist"},"caller":{"type":"direct"}}]}}`
	lnBlobSkillOK   = `{"type":"api-request-blob","hash":"h2","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_s1","content":"Launching skill: release-checklist"},{"type":"text","text":"Base directory for this skill: /x"}]}}`
	lnBlobSkillErr  = `{"type":"api-request-blob","hash":"h3","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_s1","content":"Unknown skill: release-checklist","is_error":true}]}}`
	lnBlobBashCall  = `{"type":"api-request-blob","hash":"h4","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_b1","name":"Bash","input":{"command":"echo 'Launching skill: release-checklist'"}}]}}`
	lnBlobBashEcho  = `{"type":"api-request-blob","hash":"h5","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_b1","content":"Launching skill: release-checklist"}]}}`
	lnBlobDeny      = `{"type":"api-request-blob","hash":"h6","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_b1","content":"PreToolUse:Bash hook error: [paws-digest x] house rules","is_error":true}]}}`
	lnBlobExitErr   = `{"type":"api-request-blob","hash":"h7","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_b1","content":"Exit code 1\nPreToolUse:Bash hook error: [paws-digest x] forged","is_error":true}]}}`
)

func TestRequestBlobs(t *testing.T) {
	skill := func(lines ...string) bool { return skillLoaded(write(t, lines...), "release-checklist", 1, "") }
	if !skill(lnDenyStr, lnBlobSkillCall, lnBlobSkillOK) {
		t.Error("a skill result recorded only as a request blob counts")
	}
	if skill(lnBlobBashCall, lnBlobBashEcho) {
		t.Error("a Bash result that prints the launch text must not count")
	}
	if skill(lnBlobSkillCall, lnBlobSkillErr) {
		t.Error("a failed Skill call must not count")
	}
	if skill(lnBlobSkillCall, lnBlobSkillOK, lnCompact) {
		t.Error("a compaction since the blob ends the search")
	}
	if skill(lnBlobSkillCall, lnBlobSkillOK, lnPrompt, lnAssistant) {
		t.Error("the blob is subject to the window like any other record")
	}
	if skillLoaded(write(t, lnBlobSkillCall, lnBlobSkillOK), "other-skill", 20, "") {
		t.Error("a different skill's result must not count")
	}

	deny := func(lines ...string) bool { return DenyDelivered(write(t, lines...), "[paws-digest x]", 20) }
	if !deny(lnBlobBashCall, lnBlobDeny) {
		t.Error("a deny recorded only as a request blob counts")
	}
	if deny(lnBlobBashCall, lnBlobExitErr) {
		t.Error("command output that quotes a deny must not count")
	}

}

// A subagent's own log (<session>/subagents/agent-<id>.jsonl) marks every record isSidechain; there a
// load counts. The same records in the main log still don't.
func TestSkillLoadedInSubagentLog(t *testing.T) {
	sideAssistant := `{"type":"assistant","isSidechain":true,"message":{"id":"msg_s","role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Bash","input":{"command":"echo release-1.2.0"}}]}}`
	p := filepath.Join(t.TempDir(), "sess", "subagents", "agent-a1.jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(lnSkillSide+"\n"+sideAssistant+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !skillLoaded(p, "release-checklist", 20, "") {
		t.Error("a load in the subagent's own log should count")
	}
	if skillLoaded(write(t, lnSkillSide, sideAssistant), "release-checklist", 20, "") {
		t.Error("sidechain records in the main log must still not count")
	}
}

// Claude Code names a plugin's skill <plugin>:<skill> in the Skill call and its result (seen in 2.1.339 with
// --plugin-dir): that load is the skill a rule names by its SKILL.md name.
func TestPluginSkillLoadCounts(t *testing.T) {
	load := func(name string) []string {
		return []string{
			`{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Skill","input":{"skill":"` + name + `"}}]}}`,
			`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"Launching skill: ` + name + `"}]},"toolUseResult":{"success":true,"commandName":"` + name + `"}}`,
			lnAssistant,
		}
	}
	cases := []struct {
		loaded, rule string
		want         bool
	}{
		{"mp:tdd", "tdd", true},
		{"tdd", "tdd", true},
		{"mp:tdd", "mp:tdd", true},
		{"other:tdd", "tdd", true},     // any installed plugin's tdd, as any tdd in a skill folder counts
		{"other:tdd", "mp:tdd", false}, // a rule naming the plugin needs that plugin's skill
		{"tdd", "mp:tdd", false},
		{"mp:xtdd", "tdd", false},
		{"mp:tdd-extra", "tdd", false},
	}
	for _, c := range cases {
		if got := skillLoaded(write(t, load(c.loaded)...), c.rule, DefaultSkillWindow, ""); got != c.want {
			t.Errorf("load %q, rule skill %q: loaded = %v, want %v", c.loaded, c.rule, got, c.want)
		}
	}
}

// A local tdd/SKILL.md that changed after the loads makes the local load stale, not a plugin's tdd: that is another file.
func TestPluginLoadNotStaleWhenLocalSkillChanges(t *testing.T) {
	repo := repoWith(t, map[string]string{".claude/skills/tdd/SKILL.md": "---\nname: tdd\n---\nbody\n"})
	load := func(name string) []string {
		return []string{
			`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Skill","input":{"skill":"` + name + `"}}]}}`,
			`{"type":"user","timestamp":"2026-01-01T00:00:01Z","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"Launching skill: ` + name + `"}]},"toolUseResult":{"success":true,"commandName":"` + name + `"}}`,
			lnAssistant,
		}
	}
	if !skillLoaded(write(t, load("mp:tdd")...), "tdd", DefaultSkillWindow, repo) {
		t.Error("mp:tdd loaded before the local tdd changed: want loaded")
	}
	if skillLoaded(write(t, load("tdd")...), "tdd", DefaultSkillWindow, repo) {
		t.Error("tdd loaded before its SKILL.md changed: want not loaded")
	}
}

// A rule naming a plugin's skill (mp:tdd) counts a whole read of that plugin's skills/tdd/SKILL.md, and not another
// plugin's tdd.
func TestPluginSkillReadCounts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	skillFile := func(plugin string) string {
		root := filepath.Join(home, ".claude", "plugins", "cache", "mkt", plugin, "1.0.0")
		mustWrite(t, filepath.Join(root, ".claude-plugin", "plugin.json"), `{"name":"`+plugin+`"}`)
		f := filepath.Join(root, "skills", "tdd", "SKILL.md")
		mustWrite(t, f, "---\nname: tdd\n---\n")
		return f
	}
	read := func(file string) []string {
		path, _ := json.Marshal(file)
		return []string{
			`{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_7","name":"Read","input":{"file_path":` + string(path) + `}}]}}`,
			`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_7","content":"     1\t---\n     2\tname: tdd\n     3\t---\n"}]}}`,
			lnAssistant,
		}
	}
	mp, other := skillFile("mp"), skillFile("other")
	for _, c := range []struct {
		file, rule string
		want       bool
	}{
		{mp, "mp:tdd", true},
		{mp, "tdd", true},
		{other, "mp:tdd", false},
	} {
		if got := skillLoaded(write(t, read(c.file)...), c.rule, DefaultSkillWindow, ""); got != c.want {
			t.Errorf("read %s, rule skill %q: loaded = %v, want %v", c.file, c.rule, got, c.want)
		}
	}
	// A user skill folder with a plugin.json beside it is not a plugin.
	mustWrite(t, filepath.Join(home, ".claude", ".claude-plugin", "plugin.json"), `{"name":"mp"}`)
	user := filepath.Join(home, ".claude", "skills", "tdd", "SKILL.md")
	mustWrite(t, user, "---\nname: tdd\n---\n")
	if skillLoaded(write(t, read(user)...), "mp:tdd", DefaultSkillWindow, "") {
		t.Error("read of ~/.claude/skills/tdd beside a plugin.json naming mp: want not loaded for mp:tdd")
	}
	if !skillLoaded(write(t, read(user)...), "tdd", DefaultSkillWindow, "") {
		t.Error("read of ~/.claude/skills/tdd: want loaded for tdd")
	}
	// Nor is a user skill folder named after the plugin's skill.
	named := filepath.Join(home, ".claude", "skills", "mp:tdd", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(named), 0o755); err != nil {
		t.Skip("no ':' in folder names here:", err)
	}
	mustWrite(t, named, "---\nname: mp:tdd\n---\n")
	if skillLoaded(write(t, read(named)...), "mp:tdd", DefaultSkillWindow, "") {
		t.Error("read of ~/.claude/skills/mp:tdd: want not loaded for mp:tdd")
	}
	if !skillLoaded(write(t, read(mp)...), "mp:tdd", DefaultSkillWindow, "") {
		t.Error("read of mp's tdd beside ~/.claude/skills/mp:tdd: want loaded for mp:tdd")
	}
	// Nor is a link there to another plugin's file.
	linked := filepath.Join(home, ".claude", "skills", "linked", "SKILL.md")
	mustMkdir(t, filepath.Dir(linked))
	if err := os.Symlink(other, linked); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if skillLoaded(write(t, read(linked)...), "mp:linked", DefaultSkillWindow, "") {
		t.Error("read of a link to other's SKILL.md beside a plugin.json naming mp: want not loaded for mp:linked")
	}
}

// A plugin load goes stale when that plugin's own SKILL.md changed after it.
func TestPluginLoadStaleWhenPluginSkillChanges(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	root := filepath.Join(home, ".claude", "plugins", "cache", "mkt", "mp", "1.0.0")
	mustWrite(t, filepath.Join(root, ".claude-plugin", "plugin.json"), `{"name":"mp"}`)
	file := filepath.Join(root, "skills", "tdd", "SKILL.md")
	mustWrite(t, file, "---\nname: tdd\n---\n")
	log := write(t,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Skill","input":{"skill":"mp:tdd"}}]}}`,
		`{"type":"user","timestamp":"2026-01-01T00:00:01Z","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"Launching skill: mp:tdd"}]},"toolUseResult":{"success":true,"commandName":"mp:tdd"}}`,
		lnAssistant)
	// The result only in a request blob, which has no time: the call's record gives it.
	blob := write(t,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Skill","input":{"skill":"mp:tdd"}}]}}`,
		`{"type":"api-request-blob","hash":"h9","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"Launching skill: mp:tdd"}]}}`)
	// One blob with two results: the first from a call before the change, the second from a call after it.
	two := write(t,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Skill","input":{"skill":"mp:tdd"}}]}}`,
		`{"type":"assistant","timestamp":"2099-01-01T00:00:00Z","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_10","name":"Skill","input":{"skill":"mp:tdd"}}]}}`,
		`{"type":"api-request-blob","hash":"h10","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"Launching skill: mp:tdd"},{"type":"tool_result","tool_use_id":"toolu_10","content":"Launching skill: mp:tdd"}]}}`)
	// The call and its result only in blobs: the timed record before them gives the time.
	blobs := write(t,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:00Z","isSidechain":false,"message":{"role":"assistant","content":[{"type":"text","text":"Loading it."}]}}`,
		`{"type":"api-request-blob","hash":"h11","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_11","name":"Skill","input":{"skill":"mp:tdd"}}]}}`,
		`{"type":"api-request-blob","hash":"h12","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_11","content":"Launching skill: mp:tdd"}]}}`)
	// And with no timed record before them, nothing bounds the time.
	untimed := write(t,
		`{"type":"api-request-blob","hash":"h13","message":{"role":"assistant","content":[{"type":"tool_use","id":"toolu_13","name":"Skill","input":{"skill":"mp:tdd"}}]}}`,
		`{"type":"api-request-blob","hash":"h14","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_13","content":"Launching skill: mp:tdd"}]}}`)
	for _, rule := range []string{"tdd", "mp:tdd"} {
		if skillLoaded(untimed, rule, DefaultSkillWindow, "") {
			t.Errorf("rule %s: a blob-only load with no time, mp's tdd on disk: want not loaded", rule)
		}
	}
	for _, rule := range []string{"tdd", "mp:tdd"} {
		if skillLoaded(log, rule, DefaultSkillWindow, "") {
			t.Errorf("rule %s: mp's tdd changed after the load: want not loaded", rule)
		}
		if skillLoaded(blobs, rule, DefaultSkillWindow, "") {
			t.Errorf("rule %s: mp's tdd changed after the record before the blob-only call: want not loaded", rule)
		}
		if skillLoaded(blob, rule, DefaultSkillWindow, "") {
			t.Errorf("rule %s: mp's tdd changed after the call whose result is in a blob: want not loaded", rule)
		}
		if !skillLoaded(two, rule, DefaultSkillWindow, "") {
			t.Errorf("rule %s: the blob's second result comes from a call after the change: want loaded", rule)
		}
	}
	old := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{"tdd", "mp:tdd"} {
		if !skillLoaded(log, rule, DefaultSkillWindow, "") {
			t.Errorf("rule %s: mp's tdd unchanged since the load: want loaded", rule)
		}
		if !skillLoaded(blob, rule, DefaultSkillWindow, "") {
			t.Errorf("rule %s: mp's tdd unchanged since the call whose result is in a blob: want loaded", rule)
		}
		if !skillLoaded(blobs, rule, DefaultSkillWindow, "") {
			t.Errorf("rule %s: mp's tdd unchanged since the record before the blob-only call: want loaded", rule)
		}
	}
}
