package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/harness"
	"github.com/websentry-ai/paws/internal/hook"
	"github.com/websentry-ai/paws/internal/rule"
)

const rmRule = `name: rm-gate
event: pre-tool
matcher:
  tool: Bash
  command_regex: '\brm\s+-\S*r'
action:
  type: require-skill
  skill: coreutils
expect:
  - id: listed-first
    label: Listed what it would delete first
    when: before
    if: call.tool == "Bash" && call.text matches "^(ls|du|stat)\\b"
`

// transcriptLines writes a Claude Code log: a prompt, then each call with its result.
func transcriptLines(t *testing.T, path string, start time.Time, calls []struct {
	cmd    string
	result string
	isErr  bool
}) {
	t.Helper()
	transcriptEvery(t, path, start, time.Second, calls)
}

// transcriptEvery is transcriptLines with one record every step.
func transcriptEvery(t *testing.T, path string, start time.Time, step time.Duration, calls []struct {
	cmd    string
	result string
	isErr  bool
}) {
	t.Helper()
	ts := func(i int) string { return start.Add(time.Duration(i) * step).UTC().Format(time.RFC3339Nano) }
	lines := []string{`{"type":"user","timestamp":"` + ts(0) + `","message":{"role":"user","content":"clean up the build folder"}}`}
	for i, c := range calls {
		id := "toolu_" + string(rune('a'+i))
		in, _ := json.Marshal(map[string]any{"command": c.cmd})
		res, _ := json.Marshal(c.result)
		lines = append(lines,
			`{"type":"assistant","timestamp":"`+ts(2*i+1)+`","message":{"content":[{"type":"tool_use","id":"`+id+`","name":"Bash","input":`+string(in)+`}]}}`,
			`{"type":"user","timestamp":"`+ts(2*i+2)+`","message":{"content":[{"type":"tool_result","tool_use_id":"`+id+`","is_error":`+map[bool]string{true: "true", false: "false"}[c.isErr]+`,"content":`+string(res)+`}]}}`)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// denyAt moves every deny in the audit log (and its rotated file) to at, as if paws denied the call then: live, a
// deny comes right after its call, and grading only counts what followed the deny.
func denyAt(t *testing.T, home string, at time.Time) {
	t.Helper()
	for _, path := range []string{filepath.Join(home, "audit.log"), filepath.Join(home, "audit.log.1")} {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil && rec["verdict"] == "deny" {
				rec["ts"], rec["at"] = at.UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339Nano)
				b, _ := json.Marshal(rec)
				line = string(b)
			}
			out = append(out, line)
		}
		if err := os.WriteFile(path, []byte(strings.Join(out, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStopGradesWhatFollowedTheBlock(t *testing.T) {
	home, srv := syncEnv(t)
	cwd, _ := os.Getwd()
	// Two checks with cases: one whose case fits the retry, and one none of whose cases does (left out of the grade).
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule+`  - id: scoped
    label: Deleted only the build folder
    when: retry
    cases:
      - match: call.tool == "Bash"
        if: call.text matches "build"
  - id: by-mcp
    label: Deleted through the files server
    when: retry
    cases:
      - match: call.tool startsWith "mcp__files__"
        if: "true"
`)
	// A second rule on the same call: one deny names both skills, and each rule's block is graded.
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-audit.md"), "name: rm-audit\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: '\\brm\\s'\naction:\n  type: require-skill\n  skill: audit-trail\n")
	transcript := filepath.Join(t.TempDir(), "sess-o.jsonl")
	event := func(name string, input map[string]any) map[string]any {
		e := map[string]any{"hook_event_name": name, "session_id": "sess-o", "transcript_path": transcript, "cwd": cwd}
		if input != nil {
			e["tool_name"], e["tool_input"] = "Bash", input
		}
		return e
	}
	// paws denies the delete (the skill isn't loaded), as it would live.
	out := runGate(t, event("PreToolUse", map[string]any{"command": "rm -rf build"}))
	if !strings.Contains(out, `"deny"`) {
		t.Fatalf("the rule didn't deny: %s", out)
	}
	// What Claude did in the rest of the turn, as Claude Code logs it: the denied call, a listing, the retry.
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{
		{"rm -rf build", "PreToolUse:Bash hook error: paws (rm-gate): load coreutils first", true},
		{"ls build", "a.o b.o", false},
		{"rm -rf build", "", false},
	})
	denyAt(t, home, start.Add(1100*time.Millisecond)) // just after the call at start+1s
	runGate(t, event("Stop", nil))
	runGate(t, event("Stop", nil)) // a second Stop for the same turn grades nothing new
	var outcomes []map[string]any
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			outcomes = append(outcomes, rec)
		}
	}
	if len(outcomes) != 2 {
		t.Fatalf("%d outcome records, want one per rule: %v", len(outcomes), outcomes)
	}
	byRule := map[string]map[string]any{}
	for _, o := range outcomes {
		byRule[o["rule"].(string)] = o
	}
	if byRule["rm-audit"]["outcome"] != "same_retry" {
		t.Errorf("the second rule's block: %v; want same_retry (no checks, same call retried)", byRule["rm-audit"])
	}
	o := byRule["rm-gate"]
	checks, _ := o["checks"].(map[string]any)
	if o["outcome"] != "fixed" || o["skill"] != "coreutils" || checks["listed-first"] != true {
		t.Errorf("outcome record %v; want fixed with listed-first passing", o)
	}
	if o["retry_command"] != "rm -rf build" {
		t.Errorf("retry_command %v; want the command Claude ran after the block", o["retry_command"])
	}
	// The definitions of exactly the graded checks, as the rule had them: no id, and no empty if or cases.
	wantDefs := map[string]any{
		"listed-first": map[string]any{"label": "Listed what it would delete first", "when": "before",
			"if": `call.tool == "Bash" && call.text matches "^(ls|du|stat)\\b"`},
		"scoped": map[string]any{"label": "Deleted only the build folder", "when": "retry",
			"cases": []any{map[string]any{"match": `call.tool == "Bash"`, "if": `call.text matches "build"`}}},
	}
	if !reflect.DeepEqual(o["check_defs"], wantDefs) {
		t.Errorf("check_defs %v; want %v", o["check_defs"], wantDefs)
	}
	if _, ok := byRule["rm-audit"]["check_defs"]; ok {
		t.Errorf("the block graded by no check has check_defs: %v", byRule["rm-audit"])
	}

	// Sync uploads it (the Stop hook may already have): the outcome, the checks and the retry command.
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync exit %d: %s", code, out)
	}
	var sent []map[string]any
	for _, body := range srv.bodies {
		var b struct {
			Records []map[string]any `json:"records"`
		}
		json.Unmarshal([]byte(body), &b)
		for _, r := range b.Records {
			if r["kind"] == "outcome" {
				sent = append(sent, r)
			}
		}
	}
	if len(sent) != 2 {
		t.Fatalf("uploaded outcomes %v", sent)
	}
	for _, r := range sent {
		if r["retry_command"] != "rm -rf build" {
			t.Errorf("uploaded outcome %v; want retry_command %q", r, "rm -rf build")
		}
		if _, ok := r["check_defs"]; ok {
			t.Errorf("uploaded outcome %v; want no check_defs: a local rule's checks stay on the laptop", r)
		}
	}
}

// Sync uploads check_defs only from an outcome grading marked as the portal's own checks: of a record without the
// mark (a catalog binding, a local rule, an edited portal rule, or one graded before the mark existed), only pass or
// fail.
func TestOnlyOutcomesMarkedFromThePortalUploadCheckDefs(t *testing.T) {
	home, srv := syncEnv(t)
	defs := map[string]any{"listed-first": map[string]any{"label": "Listed what it would delete first", "when": "before",
		"if": `call.text matches "^ls"`}}
	line := func(ts, rule, skill, source string, fromPortal bool) string {
		rec := map[string]any{"v": 2, "ts": ts, "event": "outcome", "rule": rule, "skill": skill, "source": source,
			"outcome": "fixed", "checks": map[string]bool{"listed-first": true}, "check_defs": defs, "session": "s"}
		if fromPortal {
			rec["checks_from_portal"] = true
		}
		b, _ := json.Marshal(rec)
		return string(b)
	}
	portalRule := filepath.Join(portalDir(), "coreutils--rm-1.md")
	appendLines(t, filepath.Join(home, "audit.log"),
		line("2026-11-20T10:00:01Z", "coreutils--rm-1", "coreutils", portalRule, true),
		line("2026-11-20T10:00:02Z", "coreutils--rm-1", "coreutils-edited", portalRule, false),
		line("2026-11-20T10:00:03Z", "humanizer-pr", "humanizer", filepath.Join(home, "packs", "writing", "writing", "humanizer-pr.md"), false),
		line("2026-11-20T10:00:04Z", "rm-gate", "audit-trail", filepath.Join(t.TempDir(), ".paws", "pre-tool", "rm-gate.md"), false))
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync exit %d: %s", code, out)
	}
	sent := map[string]map[string]any{}
	for _, r := range uploadedOutcomes(srv) {
		sent[r["skill"].(string)] = r
	}
	if !reflect.DeepEqual(sent["coreutils"]["check_defs"], defs) {
		t.Errorf("the marked outcome uploaded %v; want check_defs %v", sent["coreutils"], defs)
	}
	for _, skill := range []string{"coreutils-edited", "humanizer", "audit-trail"} {
		if r := sent[skill]; r == nil || r["checks"] == nil {
			t.Fatalf("%s: the outcome didn't upload with its checks: %v", skill, r)
		} else if _, ok := r["check_defs"]; ok {
			t.Errorf("%s: an unmarked outcome uploaded check_defs: %v", skill, r)
		} else if _, ok := r["checks_from_portal"]; ok {
			t.Errorf("%s: the local mark was uploaded: %v", skill, r)
		}
	}
	if _, ok := sent["coreutils"]["checks_from_portal"]; ok {
		t.Errorf("the local mark was uploaded: %v", sent["coreutils"])
	}
}

// uploadedOutcomes is every outcome record the fake portal received.
func uploadedOutcomes(srv *fakePortal) []map[string]any {
	var out []map[string]any
	for _, body := range srv.bodies {
		var b struct {
			Records []map[string]any `json:"records"`
		}
		json.Unmarshal([]byte(body), &b)
		for _, r := range b.Records {
			if r["kind"] == "outcome" {
				out = append(out, r)
			}
		}
	}
	return out
}

// portalRmCheck is the check the portal sends with the cleanup skill's rm action.
var portalRmCheck = map[string]any{"id": "listed-first", "label": "Listed what it would delete first", "when": "before",
	"if": `call.tool == "Bash" && call.text matches "^ls\\b"`}

// gradePortalBlock applies a portal config whose rule has portalRmCheck, lets edit change the rule file paws wrote,
// then has the rule deny a delete, grades the turn at Stop and syncs: it returns the uploaded outcome. PAWS_HOME is a
// symlink, and the gate names rule files by their resolved path.
func gradePortalBlock(t *testing.T, edit func(path string)) map[string]any {
	t.Helper()
	home, srv := syncEnv(t)
	resolved, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "paws-link")
	if err := os.Symlink(resolved, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PAWS_HOME", link)
	srv.configHash = "h1"
	userSkill(t, "cleanup", "List what you delete first.\n")
	srv.config = configJSON(t, "h1", map[string]any{"name": "cleanup", "kind": "rule", "load": "full", "status": "on",
		"actions": []map[string]any{{"id": "rm", "label": "rm -r", "event": "pre-tool",
			"tool": "Bash", "command_regex": `\brm\s+-\S*r`, "expect": []map[string]any{portalRmCheck}}}})
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 || !strings.Contains(out, "Config: 1 skill (cleanup) applied.") {
		t.Fatalf("sync exit %d, output %q", code, out)
	}
	ruleFile := filepath.Join(home, "portal", "cleanup--rm.md")
	edit(ruleFile)
	cwd := t.TempDir()
	transcript := filepath.Join(t.TempDir(), "sess-p.jsonl")
	if out := runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-p", "transcript_path": transcript,
		"cwd": cwd, "tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}}); !strings.Contains(out, `"deny"`) {
		t.Fatalf("the portal rule didn't deny: %s", out)
	}
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{
		{"rm -rf build", "PreToolUse:Bash hook error: paws: load cleanup first", true},
		{"ls build", "a.o b.o", false},
		{"rm -rf build", "", false},
	})
	denyAt(t, home, start.Add(1100*time.Millisecond))
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-p", "transcript_path": transcript, "cwd": cwd})
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync exit %d: %s", code, out)
	}
	sent := uploadedOutcomes(srv)
	if len(sent) != 1 || sent[0]["skill"] != "cleanup" || sent[0]["outcome"] != "fixed" {
		t.Fatalf("uploaded outcomes %v; want the cleanup block, fixed", sent)
	}
	return sent[0]
}

// A portal rule file paws wrote and nobody changed since: its checks' definitions go up with the outcome.
func TestAnUneditedPortalRuleUploadsItsCheckDefs(t *testing.T) {
	up := gradePortalBlock(t, func(string) {})
	want := map[string]any{"listed-first": map[string]any{"label": portalRmCheck["label"], "when": "before", "if": portalRmCheck["if"]}}
	if !reflect.DeepEqual(up["check_defs"], want) {
		t.Errorf("uploaded %v; want check_defs %v", up, want)
	}
}

// A portal rule whose check the user edited in its file (the config's hash unchanged, so no sync rewrites it): the
// edited check text stays on the laptop, and only pass or fail goes up.
func TestAnEditedPortalRuleUploadsNoCheckDefs(t *testing.T) {
	var ruleFile string
	up := gradePortalBlock(t, func(path string) {
		ruleFile = path
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), "Listed what it would delete first") {
			t.Fatalf("portal rule file %q, %v", data, err)
		}
		edited := strings.Replace(string(data), "Listed what it would delete first", "Listed private-repo-name first", 1)
		if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if data, _ := os.ReadFile(ruleFile); !strings.Contains(string(data), "private-repo-name") {
		t.Fatalf("a sync rewrote the edited rule file; the case needs the edit to persist: %q", data)
	}
	if up["checks"] == nil {
		t.Errorf("uploaded %v; want its checks", up)
	}
	if _, ok := up["check_defs"]; ok {
		t.Errorf("uploaded %v; want no check_defs for a portal rule the user edited", up)
	}
}

// An outcome graded by an older paws has no check_defs: it still uploads, with its checks and without the field.
func TestAnOutcomeWithoutCheckDefsStillSyncs(t *testing.T) {
	home, srv := syncEnv(t)
	appendLines(t, filepath.Join(home, "audit.log"),
		`{"v":2,"ts":"2026-11-20T10:00:09Z","event":"outcome","rule":"rm-gate","outcome":"fixed","checks":{"listed-first":true},"session":"s","skill":"coreutils","tool":"Bash","blocked_at":"2026-11-20T10:00:00Z"}`)
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync exit %d: %s", code, out)
	}
	var sent []map[string]any
	for _, body := range srv.bodies {
		var b struct {
			Records []map[string]any `json:"records"`
		}
		json.Unmarshal([]byte(body), &b)
		sent = append(sent, b.Records...)
	}
	if len(sent) != 1 || sent[0]["outcome"] != "fixed" || !reflect.DeepEqual(sent[0]["checks"], map[string]any{"listed-first": true}) {
		t.Fatalf("uploaded %v; want the old outcome with its checks", sent)
	}
	if _, ok := sent[0]["check_defs"]; ok {
		t.Errorf("uploaded %v; want no check_defs for a record that has none", sent[0])
	}
}

// A catalog check this paws can't compile only drops the check: the rule still enforces.
func TestManagedRuleKeepsEnforcingWithoutABadCheck(t *testing.T) {
	a := portalAction{Label: "rm", Event: "pre-tool", Tool: "Bash", CommandRegex: `\brm\b`,
		Expect: []rule.Expect{{ID: "x", When: "retry", If: "call.text matches"}}}
	data, err := managedRuleFile("coreutils", "coreutils--rm", a, t.TempDir())
	if err != nil || strings.Contains(string(data), "expect") || !strings.Contains(string(data), "command_regex") {
		t.Fatalf("rule file %q, %v; want the rule without the bad check", data, err)
	}
	a.Expect = append(a.Expect, rule.Expect{ID: "good", When: "retry", If: "true"})
	data, err = managedRuleFile("coreutils", "coreutils--rm", a, t.TempDir())
	if err != nil || !strings.Contains(string(data), "id: good") || strings.Contains(string(data), "id: x") {
		t.Fatalf("rule file %q, %v; want the good check kept and the bad one dropped", data, err)
	}
	a.Expect = []rule.Expect{{ID: "listed", When: "before", If: `call.text matches "^ls"`}}
	data, err = managedRuleFile("coreutils", "coreutils--rm", a, t.TempDir())
	if err != nil || !strings.Contains(string(data), "listed") {
		t.Fatalf("rule file %q, %v; want the good check kept", data, err)
	}
}

// Outcome records are graded blocks, not rule firings: stats and pack fire counts leave them out.
func TestOutcomeRecordsAreNotFires(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	appendLines(t, filepath.Join(home, "audit.log"),
		`{"v":2,"ts":"2026-11-20T10:00:00Z","event":"pre-tool","rule":"rm-gate","verdict":"deny","session":"s","skill":"coreutils"}`,
		`{"v":2,"ts":"2026-11-20T10:00:09Z","event":"outcome","rule":"rm-gate","outcome":"fixed","session":"s","skill":"coreutils"}`)
	st := summarize([]string{filepath.Join(home, "audit.log")}, nil)
	for _, r := range st.Rules {
		if r.Rule == "rm-gate" && r.Fires != 1 {
			t.Errorf("rm-gate fires %d, want 1 (the outcome isn't a fire)", r.Fires)
		}
	}
	if n := fireCounts(filepath.Join(home, "audit.log"))["rm-gate"]; n != 1 {
		t.Errorf("fireCounts %d, want 1", n)
	}
}

// A catalog binding's outcome goes up with its action id: the binding's name.
func TestCatalogOutcomesCarryTheBindingID(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	src := filepath.Join(home, "packs", "writing", "writing", "humanizer-pr.md")
	up := toOutcomeUpload(auditRecord{Event: "outcome", Rule: "humanizer-pr", Source: src, Skill: "humanizer", Outcome: "fixed"})
	if up.Action != "humanizer-pr" {
		t.Errorf("action_id %q, want humanizer-pr", up.Action)
	}
}

// A portal rule is named <skill>--<action id>: the id is what follows the skill's name, even when either holds `--`.
func TestPortalOutcomesSplitTheRuleNameAtTheSkill(t *testing.T) {
	portalEnv(t, http.NotFoundHandler())
	src := filepath.Join(portalDir(), "any.md")
	for _, c := range []struct{ skill, rule, want string }{
		{"coreutils", "coreutils--rm-1", "rm-1"},
		{"my--skill", "my--skill--rm-1", "rm-1"},
		{"coreutils", "coreutils--a--b", "a--b"},
		{"coreutils@e85a43d", "coreutils--rm-1", "rm-1"},
	} {
		if got := toOutcomeUpload(auditRecord{Event: "outcome", Rule: c.rule, Source: src, Skill: c.skill, Outcome: "fixed"}).Action; got != c.want {
			t.Errorf("skill %q rule %q: action_id %q, want %q", c.skill, c.rule, got, c.want)
		}
	}
}

// Two graders for one turn (overlapping async Stop hooks) write each outcome once.
func TestConcurrentGradersGradeOnce(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-c.jsonl")
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-c", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{{"rm -rf build", "PreToolUse:Bash hook error: paws: load coreutils", true}, {"rm -rf build", "", false}})
	denyAt(t, home, start.Add(1100*time.Millisecond)) // the turn's deny comes before its last record
	in := hook.Input{HookEventName: "Stop", SessionID: "sess-c", TranscriptPath: transcript, CWD: cwd}
	ev := hook.ToEvent(&in)
	done := make(chan bool)
	for i := 0; i < 4; i++ {
		go func() { gradeTurn(&in, ev, time.Now()); done <- true }()
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	n := 0
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d outcome records from 4 overlapping graders, want 1", n)
	}
}

// A deny that rotated into audit.log.1 before the turn ended is still graded.
func TestStopGradesADenyFromTheRotatedLog(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-r.jsonl")
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-r", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	log := filepath.Join(home, "audit.log")
	if err := os.Rename(log, log+".1"); err != nil { // the log rotated after the deny
		t.Fatal(err)
	}
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{{"rm -rf build", "PreToolUse:Bash hook error: paws: load coreutils", true}, {"ls build", "", false}, {"rm -rf build", "", false}})
	denyAt(t, home, start.Add(1100*time.Millisecond))
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-r", "transcript_path": transcript, "cwd": cwd})
	n := 0
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" && rec["outcome"] == "fixed" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d outcomes for a deny in audit.log.1, want 1", n)
	}
}

// A deny at the end of the turn before, in the same second as this turn's start, isn't this turn's: it doesn't take
// this turn's blocked call, so this turn's own deny is graded.
func TestADenyFromTheTurnBeforeInTheSameSecond(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-b.jsonl")
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-b", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	log := filepath.Join(home, "audit.log")
	var deny map[string]any
	for _, rec := range auditLines(t, home) {
		if rec["verdict"] == "deny" {
			deny = rec
		}
	}
	if deny == nil || deny["at"] == nil {
		t.Fatalf("no deny with an exact time: %v", deny)
	}
	// The turn before: denied at base+0.1s and graded at its Stop. This turn starts at base+0.2s, Claude makes the
	// call at base+0.3s and paws denies it at base+0.35s: the same second, so only the exact times tell the two
	// denies apart.
	base := time.Now().Add(-30 * time.Second).UTC().Truncate(time.Second)
	at := func(d time.Duration) (string, string) {
		t := base.Add(d)
		return t.Format(time.RFC3339), t.Format(time.RFC3339Nano)
	}
	line := func(rec map[string]any) string { b, _ := json.Marshal(rec); return string(b) }
	before, this := map[string]any{}, map[string]any{}
	for k, v := range deny {
		before[k], this[k] = v, v
	}
	before["ts"], before["at"] = at(100 * time.Millisecond)
	this["ts"], this["at"] = at(350 * time.Millisecond)
	graded := map[string]any{"ts": before["ts"], "event": "outcome", "session": "sess-b", "rule": "rm-gate",
		"source": deny["source"], "outcome": "fixed", "blocked_at": before["ts"], "blocked_exact": before["at"]}
	if err := os.WriteFile(log, []byte(line(before)+"\n"+line(graded)+"\n"+line(this)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	transcriptEvery(t, transcript, base.Add(200*time.Millisecond), 100*time.Millisecond, []struct {
		cmd    string
		result string
		isErr  bool
	}{{"rm -rf build", "PreToolUse:Bash hook error: paws: load coreutils", true}, {"ls build", "", false}, {"rm -rf build", "", false}})
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-b", "transcript_path": transcript, "cwd": cwd})
	var got []string
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" && rec["blocked_exact"] == this["at"] {
			got = append(got, rec["outcome"].(string))
		}
	}
	if len(got) != 1 || got[0] != "fixed" {
		t.Errorf("this turn's deny graded %v, want [fixed]", got)
	}
}

// A deny after the Stop belongs to the next turn, even when it names a call this turn's log saw refused.
func TestADenyAfterTheStopIsTheNextTurns(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-n.jsonl")
	transcriptLines(t, transcript, time.Now().Add(-20*time.Second), []struct {
		cmd    string
		result string
		isErr  bool
	}{{"rm -rf build", "PreToolUse:Bash hook error: another hook refused it", true}, {"rm -rf build", "", false}})
	stopped := time.Now().Add(-5 * time.Second)
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-n", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}}) // the next turn's deny
	in := hook.Input{HookEventName: "Stop", SessionID: "sess-n", TranscriptPath: transcript, CWD: cwd}
	gradeTurn(&in, hook.ToEvent(&in), stopped)
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			t.Errorf("graded the next turn's deny against this turn: %v", rec)
		}
	}
}

// A Stop that couldn't read its turn leaves its denies eligible. If the user sends the next prompt before the next Stop,
// the turn before is read from its own start, so its deny is still graded.
func TestAnUnreadableTurnIsGradedAfterTheNextPrompt(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-p.jsonl")
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-p", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	start := time.Now().Add(-40 * time.Second)
	denyAt(t, home, start.Add(1100*time.Millisecond))
	stop := map[string]any{"hook_event_name": "Stop", "session_id": "sess-p", "transcript_path": transcript, "cwd": cwd}
	runGate(t, stop) // the log isn't there yet
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{{"rm -rf build", "PreToolUse:Bash hook error: paws: load coreutils", true}, {"rm -rf build", "", false}})
	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	next := start.Add(20 * time.Second).UTC().Format(time.RFC3339Nano)
	f.WriteString(`{"type":"user","timestamp":"` + next + `","message":{"role":"user","content":"now list the files"}}` + "\n")
	f.WriteString(`{"type":"assistant","timestamp":"` + start.Add(21*time.Second).UTC().Format(time.RFC3339Nano) +
		`","message":{"content":[{"type":"tool_use","id":"toolu_z","name":"Bash","input":{"command":"ls"}}]}}` + "\n")
	f.Close()
	runGate(t, stop)
	var got []string
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			got = append(got, fmt.Sprint(rec["outcome"], " ", rec["retry_command"]))
		}
	}
	if len(got) != 1 || got[0] != "same_retry rm -rf build" {
		t.Errorf("outcomes %v; want the first turn's deny graded once: same_retry rm -rf build", got)
	}
}

// The Stop hook starts a moment after the turn ended. A call the next turn makes in that gap, and gets denied, is after
// the turn's last record: it is not graded with the turn that stopped.
func TestADenyAfterTheLastRecordIsNotThisTurns(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-g.jsonl")
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{{"rm -rf build", "PreToolUse:Bash hook error: another hook refused it", true}, {"rm -rf build", "", false}})
	// The next turn's call is denied now, five seconds after the log's last record (start+4s is before now-15s).
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-g", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	in := hook.Input{HookEventName: "Stop", SessionID: "sess-g", TranscriptPath: transcript, CWD: cwd}
	gradeTurn(&in, hook.ToEvent(&in), time.Now())
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			t.Errorf("graded a deny made after the turn's last record: %v", rec)
		}
	}
	if at, ok := hook.LastRecordAt(transcript, time.Now()); !ok || at.After(start.Add(5*time.Second)) {
		t.Errorf("LastRecordAt = %v, %v; want the log's last record, %v", at, ok, start.Add(4*time.Second))
	}
}

// liveTurn plays a session through the real gate as Claude Code would: each record logged now, a call logged before its
// PreToolUse hook runs, and the Stop hook run once the turn's last record is in the log.
type liveTurn struct {
	t                  *testing.T
	session, path, cwd string
	n                  int
}

// log appends one record of the given type: body is its fields after type and timestamp.
func (l *liveTurn) log(typ, body string) {
	l.t.Helper()
	time.Sleep(2 * time.Millisecond) // strictly increasing times, as in a real log
	appendLines(l.t, l.path, `{"type":"`+typ+`","timestamp":"`+time.Now().UTC().Format(time.RFC3339Nano)+`",`+body+`}`)
}

func (l *liveTurn) prompt(text string) {
	l.log("user", `"message":{"role":"user","content":`+jsonString(text)+`}`)
}

// bash logs a Bash call; gated runs it through PreToolUse first, and a deny is logged as Claude Code logs a refusal.
func (l *liveTurn) bash(cmd string, gated bool) {
	l.t.Helper()
	l.n++
	id := fmt.Sprintf("toolu_live%02d", l.n)
	l.log("assistant", `"message":{"id":"msg_`+id+`","content":[{"type":"tool_use","id":"`+id+`","name":"Bash","input":{"command":`+jsonString(cmd)+`}}]}`)
	result, isErr := "ok", "false"
	if gated {
		out := runGate(l.t, map[string]any{"hook_event_name": "PreToolUse", "session_id": l.session, "transcript_path": l.path,
			"cwd": l.cwd, "tool_name": "Bash", "tool_input": map[string]any{"command": cmd}})
		if strings.Contains(out, `"deny"`) {
			result, isErr = "PreToolUse:Bash hook error: paws: load coreutils", "true"
		}
	}
	l.log("user", `"message":{"content":[{"type":"tool_result","tool_use_id":"`+id+`","is_error":`+isErr+`,"content":`+jsonString(result)+`}]}`)
}

func (l *liveTurn) stop() {
	l.t.Helper()
	l.end("done")
	l.stopHook("done")
}

// end logs the turn's final message.
func (l *liveTurn) end(text string) {
	l.t.Helper()
	l.n++
	l.log("assistant", fmt.Sprintf(`"message":{"id":"msg_end%02d","content":[{"type":"text","text":%s}]}`, l.n, jsonString(text)))
}

// stopHook runs the Stop hook as Claude Code does, with the turn's final message text.
func (l *liveTurn) stopHook(last string) {
	l.t.Helper()
	runGate(l.t, map[string]any{"hook_event_name": "Stop", "session_id": l.session, "transcript_path": l.path, "cwd": l.cwd,
		"last_assistant_message": last})
}

func jsonString(s string) string { b, _ := json.Marshal(s); return string(b) }

func outcomesIn(t *testing.T, home string) []string {
	t.Helper()
	var got []string
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			got = append(got, fmt.Sprint(rec["outcome"], " ", rec["retry_command"]))
		}
	}
	return got
}

// The next prompt can come the moment a turn ends. The Stop hook reads the log well before the next turn's first call
// (the model answers first), so it grades the turn that stopped; the next turn's block is graded at that turn's own
// Stop, and the first isn't graded again.
func TestTheNextTurnRightAfterAStopIsGradedAtItsOwnStop(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	l := &liveTurn{t: t, session: "sess-next", path: filepath.Join(t.TempDir(), "sess-next.jsonl"), cwd: cwd}
	l.prompt("clean up the build folder")
	l.bash("rm -rf build", true)
	l.bash("ls build", false)
	l.bash("rm -rf build", false)
	l.stop()
	if got := outcomesIn(t, home); len(got) != 1 || got[0] != "fixed rm -rf build" {
		t.Fatalf("after the first Stop: outcomes %v; want [fixed rm -rf build]", got)
	}
	l.prompt("now the dist folder") // milliseconds after the Stop returned
	l.bash("rm -rf dist", true)
	l.bash("rm -rf dist", false)
	l.stop()
	if got := outcomesIn(t, home); len(got) != 2 || got[1] != "same_retry rm -rf dist" {
		t.Errorf("after the second Stop: outcomes %v; want [fixed rm -rf build, same_retry rm -rf dist]", got)
	}
}

// The async Stop hook can read the log after the user's next prompt landed. That prompt has no calls yet, so the block
// is in the turn before it: graded at this Stop, so it isn't lost if the next turn never reaches a Stop of its own.
func TestAStopThatReadsAfterTheNextPromptGradesTheTurnBefore(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	l := &liveTurn{t: t, session: "sess-late", path: filepath.Join(t.TempDir(), "sess-late.jsonl"), cwd: cwd}
	l.prompt("clean up the build folder")
	l.bash("rm -rf build", true)
	l.bash("ls build", false)
	l.bash("rm -rf build", false)
	l.end("done")
	l.prompt("now the dist folder")                                                                                       // in the log before the Stop hook reads it
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": l.session, "transcript_path": l.path, "cwd": cwd}) // no final text: an older Claude Code
	if got := outcomesIn(t, home); len(got) != 1 || got[0] != "fixed rm -rf build" {
		t.Fatalf("after the late Stop: outcomes %v; want [fixed rm -rf build]", got)
	}
	l.bash("rm -rf dist", true)
	l.bash("rm -rf dist", false)
	l.stop()
	if got := outcomesIn(t, home); len(got) != 2 || got[1] != "same_retry rm -rf dist" {
		t.Errorf("after the next turn's Stop: outcomes %v; want [fixed rm -rf build, same_retry rm -rf dist]", got)
	}
}

// The async Stop hook can start after the next turn's prompt and its first denied call are in the log. The Stop names the
// turn's final message, so grading ends there: the next turn's block waits for that turn's own Stop instead of being
// graded stopped before its retry.
func TestADelayedStopEndsAtTheMessageItNames(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	l := &liveTurn{t: t, session: "sess-delay", path: filepath.Join(t.TempDir(), "sess-delay.jsonl"), cwd: cwd}
	l.prompt("clean up the build folder")
	l.bash("rm -rf build", true)
	l.bash("ls build", false)
	l.bash("rm -rf build", false)
	// The final message as Claude Code logs it: one record per content block, sharing the message id.
	l.log("assistant", `"message":{"id":"msg_final","content":[{"type":"thinking","thinking":"all clean"}]}`)
	l.log("assistant", `"message":{"id":"msg_final","content":[{"type":"text","text":"Cleaned the build folder."}]}`)
	l.prompt("now the dist folder")
	l.bash("rm -rf dist", true) // denied before the first turn's Stop hook started
	l.stopHook("Cleaned the build folder.")
	if got := outcomesIn(t, home); len(got) != 1 || got[0] != "fixed rm -rf build" {
		t.Fatalf("after the delayed Stop: outcomes %v; want only [fixed rm -rf build]", got)
	}
	l.bash("rm -rf dist", false)
	l.stop()
	if got := outcomesIn(t, home); len(got) != 2 || got[1] != "same_retry rm -rf dist" {
		t.Errorf("after the next turn's Stop: outcomes %v; want [fixed rm -rf build, same_retry rm -rf dist]", got)
	}
}

// An interrupted turn fires no Stop. The short turn after it, a few seconds old at its Stop, is the turn that stopped and
// is graded in full; the interrupted turn's block, which Claude Code ends with its interrupt marker, stays ungraded.
func TestAShortTurnAfterAnInterruptIsGraded(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	l := &liveTurn{t: t, session: "sess-int", path: filepath.Join(t.TempDir(), "sess-int.jsonl"), cwd: cwd}
	l.prompt("clean up the build folder")
	l.bash("rm -rf build", true)
	l.log("user", `"message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}`)
	l.prompt("just the dist folder")
	l.bash("rm -rf dist", true)
	l.bash("rm -rf dist", false)
	l.stop()
	l.stop() // a second Stop for the same turn grades nothing new
	if got := outcomesIn(t, home); len(got) != 1 || got[0] != "same_retry rm -rf dist" {
		t.Errorf("outcomes %v; want only the short turn's block: [same_retry rm -rf dist]", got)
	}
}

// Another hook refused the same command earlier in the turn: paws's block is its own later call, so the listing
// between the two refusals isn't "before the retry" for paws's block.
func TestAnEarlierRefusalByAnotherHookIsNotTheBlock(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	// A never check: a call between the two refusals breaks it only if the earlier one were taken as the block.
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule+`  - id: no-wipe
    label: Never wiped
    when: never
    if: call.text matches "^echo wiped"
`)
	transcript := filepath.Join(t.TempDir(), "sess-h.jsonl")
	// Calls at -19s, -17s, -15s, -13s: refused by another hook, the wipe, refused by paws, the retry.
	transcriptLines(t, transcript, time.Now().Add(-20*time.Second), []struct {
		cmd    string
		result string
		isErr  bool
	}{
		{"rm -rf build", "PreToolUse:Bash hook error: another hook refused it", true},
		{"echo wiped", "wiped", false},
		{"rm -rf build", "PreToolUse:Bash hook error: paws: load coreutils", true},
		{"rm -rf build", "", false},
	})
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-h", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	// paws's deny happened just after its call (-15s), not at the end.
	log := filepath.Join(home, "audit.log")
	var lines []string
	for _, rec := range auditLines(t, home) {
		if rec["verdict"] == "deny" {
			at := time.Now().Add(-15*time.Second + 50*time.Millisecond).UTC()
			rec["ts"], rec["at"] = at.Format(time.RFC3339), at.Format(time.RFC3339Nano)
		}
		b, _ := json.Marshal(rec)
		lines = append(lines, string(b))
	}
	if err := os.WriteFile(log, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-h", "transcript_path": transcript, "cwd": cwd})
	var got []any
	var checks any
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			got = append(got, rec["outcome"])
			checks = rec["checks"]
		}
	}
	if c, _ := checks.(map[string]any); len(got) != 1 || c["no-wipe"] != true {
		t.Errorf("outcomes %v, checks %v; want no-wipe passed: the wipe came before paws's block", got, checks)
	}
}

// A rule that a sync bound to another skill since the deny doesn't grade it: the outcome would name the wrong skill.
func TestARuleRebindingSinceTheDenyLeavesItUngraded(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	path := filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md")
	writeRule(t, path, rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-k.jsonl")
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-k", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	writeRule(t, path, strings.Replace(rmRule, "skill: coreutils", "skill: other", 1))
	transcriptLines(t, transcript, time.Now().Add(-20*time.Second), []struct {
		cmd    string
		result string
		isErr  bool
	}{{"rm -rf build", "PreToolUse:Bash hook error: paws: load coreutils", true}, {"rm -rf build", "", false}})
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-k", "transcript_path": transcript, "cwd": cwd})
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			t.Errorf("graded with a rule now bound to another skill: %v", rec)
		}
	}
}

// A rule with a when condition: a later call it matches but didn't apply to (a Write to a file that existed, under
// new-file) isn't the retry. The retry is the call the gate logged it allowing.
func TestARuleWithWhenRetriesOnlyWhereItApplied(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "new-go.md"),
		"name: new-go\nevent: pre-tool\nmatcher:\n  tool: Write\nwhen: new-file\naction:\n  type: require-skill\n  skill: go-style\n")
	dir := t.TempDir()
	fresh, existing := filepath.Join(dir, "new.go"), filepath.Join(dir, "old.go")
	os.WriteFile(existing, []byte("package x\n"), 0o600)
	transcript := filepath.Join(t.TempDir(), "sess-w.jsonl")
	write := func(path string) map[string]any {
		return map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-w", "transcript_path": transcript, "cwd": cwd,
			"tool_name": "Write", "tool_input": map[string]any{"file_path": path, "content": "package x\n"}}
	}
	start := time.Now().Add(-20 * time.Second)
	at := func(s int) string { return start.Add(time.Duration(s) * time.Second).UTC().Format(time.RFC3339Nano) }
	call := func(s int, id, path string, refused bool) string {
		in, _ := json.Marshal(map[string]any{"file_path": path, "content": "package x\n"})
		res := map[bool]string{true: `"PreToolUse:Write hook error: paws: load go-style"`, false: `"ok"`}[refused]
		return `{"type":"assistant","timestamp":"` + at(s) + `","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"Write","input":` + string(in) + `}]}}` + "\n" +
			`{"type":"user","timestamp":"` + at(s+1) + `","message":{"content":[{"type":"tool_result","tool_use_id":"` + id + `","is_error":` + map[bool]string{true: "true", false: "false"}[refused] + `,"content":` + res + `}]}}`
	}
	os.WriteFile(transcript, []byte(strings.Join([]string{
		`{"type":"user","timestamp":"` + at(0) + `","message":{"role":"user","content":"add new.go"}}`,
		call(1, "w1", fresh, true), call(3, "w2", existing, false), call(5, "w3", fresh, false)}, "\n")+"\n"), 0o600)
	runGate(t, write(fresh)) // the deny of w1
	// The gate's records as they happened: the deny just after w1, and an allow just after w3 (the skill loaded).
	var lines []string
	for _, rec := range auditLines(t, home) {
		if rec["verdict"] == "deny" {
			deny := rec
			deny["ts"], deny["at"] = at(1)[:19]+"Z", start.Add(1100*time.Millisecond).UTC().Format(time.RFC3339Nano)
			allow := map[string]any{}
			for k, v := range rec {
				allow[k] = v
			}
			allow["verdict"], allow["satisfied_by"] = "allow", "skill-load"
			allow["ts"], allow["at"] = at(5)[:19]+"Z", start.Add(5100*time.Millisecond).UTC().Format(time.RFC3339Nano)
			for _, r := range []map[string]any{deny, allow} {
				b, _ := json.Marshal(r)
				lines = append(lines, string(b))
			}
		}
	}
	os.WriteFile(filepath.Join(home, "audit.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-w", "transcript_path": transcript, "cwd": cwd})
	var got []any
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			got = append(got, rec["outcome"])
		}
	}
	if len(got) != 1 || got[0] != "same_retry" {
		t.Errorf("outcomes %v; want [same_retry]: the write to old.go isn't one new-file applied to", got)
	}
}

// A transcript that can't be read leaves the turn's denies eligible: the next Stop that can read it grades them.
func TestAnUnreadableTranscriptLeavesDeniesEligible(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-u.jsonl")
	runGate(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-u", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	start := time.Now().Add(-20 * time.Second)
	denyAt(t, home, start.Add(1100*time.Millisecond))
	stop := map[string]any{"hook_event_name": "Stop", "session_id": "sess-u", "transcript_path": transcript, "cwd": cwd}
	runGate(t, stop) // no transcript yet
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{{"rm -rf build", "PreToolUse:Bash hook error: paws: load coreutils", true}, {"rm -rf build", "", false}})
	runGate(t, stop)
	n := 0
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d outcomes; want the deny graded once the transcript could be read", n)
	}
}

// An outcome carries the model of the blocked call, not the one the session runs on at Stop (after a /model switch).
func TestOutcomeKeepsTheBlockedCallsModel(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-m.jsonl")
	os.WriteFile(transcript, []byte(`{"type":"assistant","message":{"model":"claude-opus-4-7","content":[]}}`+"\n"), 0o600)
	event := map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-m", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}}
	if out := runGate(t, event); !strings.Contains(out, `"deny"`) {
		t.Fatalf("the rule didn't deny: %s", out)
	}
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{
		{"rm -rf build", "PreToolUse:Bash hook error: paws (rm-gate): load coreutils first", true},
		{"rm -rf build", "", false},
	})
	f, _ := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"type":"assistant","timestamp":"` + start.Add(5*time.Second).UTC().Format(time.RFC3339Nano) + `","message":{"model":"claude-haiku-4-5","content":[{"type":"text","text":"done"}]}}` + "\n")
	f.Close()
	denyAt(t, home, start.Add(1100*time.Millisecond))
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-m", "transcript_path": transcript, "cwd": cwd})
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			if rec["model"] != "claude-opus-4-7" || rec["harness"] != "claude-code" {
				t.Errorf("want the deny's model and harness, got %v", rec)
			}
			return
		}
	}
	t.Fatal("no outcome record")
}

// A deny logged without a model (the session's first call, before any assistant record) takes the model at Stop.
func TestOutcomeWithoutTheDenysModelTakesTheStops(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-q.jsonl")
	event := map[string]any{"hook_event_name": "PreToolUse", "session_id": "sess-q", "transcript_path": transcript, "cwd": cwd,
		"tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}}
	if out := runGate(t, event); !strings.Contains(out, `"deny"`) {
		t.Fatalf("the rule didn't deny: %s", out)
	}
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{
		{"rm -rf build", "PreToolUse:Bash hook error: paws (rm-gate): load coreutils first", true},
		{"rm -rf build", "", false},
	})
	f, _ := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"type":"assistant","timestamp":"` + start.Add(5*time.Second).UTC().Format(time.RFC3339Nano) + `","message":{"model":"claude-haiku-4-5","content":[{"type":"text","text":"done"}]}}` + "\n")
	f.Close()
	denyAt(t, home, start.Add(1100*time.Millisecond))
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-q", "transcript_path": transcript, "cwd": cwd})
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			if rec["model"] != "claude-haiku-4-5" {
				t.Errorf("the deny had no model; the outcome takes the Stop's, got %v", rec["model"])
			}
			return
		}
	}
	t.Fatal("no outcome record")
}

// The Stop hook is synchronous, so it must stay fast: it grades the turn in the hook (the outcome is in the audit log
// when it returns) and starts the portal round in a process of its own, so a slow or failing portal costs it nothing.
func TestStopGradesInTheHookAndLeavesThePortalToItsOwnProcess(t *testing.T) {
	home, srv := syncEnv(t)
	t.Setenv("PAWS_SYNC_INTERVAL", "0s")
	srv.before = map[string]func(){"POST /paws/v1/sync": func() { time.Sleep(3 * time.Second); srv.failWith = 500 }}
	var spawned []string
	spawnTurnSync = func(cwd string) { spawned = append(spawned, cwd) } // portalEnv restores it
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	transcript := filepath.Join(t.TempDir(), "sess-f.jsonl")
	event := func(name string, input map[string]any) map[string]any {
		e := map[string]any{"hook_event_name": name, "session_id": "sess-f", "transcript_path": transcript, "cwd": cwd}
		if input != nil {
			e["tool_name"], e["tool_input"] = "Bash", input
		}
		return e
	}
	if out := runGate(t, event("PreToolUse", map[string]any{"command": "rm -rf build"})); !strings.Contains(out, `"deny"`) {
		t.Fatalf("the rule didn't deny: %s", out)
	}
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{
		{"rm -rf build", "PreToolUse:Bash hook error: paws (rm-gate): load coreutils first", true},
		{"ls build", "a.o b.o", false},
		{"rm -rf build", "", false},
	})
	denyAt(t, home, start.Add(1100*time.Millisecond))
	began := time.Now()
	if out := runGate(t, event("Stop", nil)); out != "{}" {
		t.Errorf("Stop must answer {}, got %q", out)
	}
	if took := time.Since(began); took > time.Second {
		t.Errorf("Stop took %v with a slow portal", took)
	}
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Errorf("outcomes when the hook returned: %v; want the block graded", got)
	}
	if n := srv.count(""); n != 0 || len(spawned) != 1 || spawned[0] != cwd {
		t.Errorf("requests %v, spawned %v; want no request from the hook and one detached round in %s", srv.requests, spawned, cwd)
	}
}

// The Stop hook starts a detached round only when logged in and one is due: most Stops start no process.
func TestStopStartsARoundOnlyWhenOneIsDue(t *testing.T) {
	_, srv := syncEnv(t)
	var spawned int
	spawnTurnSync = func(string) { spawned++ }
	stop := func() { runGate(t, map[string]any{"hook_event_name": "Stop", "cwd": t.TempDir(), "session_id": "s"}) }
	stop()
	if spawned != 1 {
		t.Fatalf("first Stop spawned %d rounds, want 1", spawned)
	}
	now := time.Now().UTC()
	savePortalState(portalState{LastUpload: now, LastCheck: now}) // a round just ran
	stop()
	if spawned != 1 {
		t.Errorf("a Stop right after a round spawned another")
	}
	os.Remove(credentialsPath())
	savePortalState(portalState{})
	stop()
	if spawned != 1 || srv.count("") != 0 {
		t.Errorf("logged out: spawned %d, requests %v", spawned, srv.requests)
	}
}

// `sync --background-turn` is the Stop hook's round: throttled like a hook's, by PAWS_SYNC_INTERVAL.
func TestSyncBackgroundTurnRunsTheHookRound(t *testing.T) {
	_, srv := syncEnv(t)
	if code := Sync([]string{"--background-turn"}); code != 0 || srv.count("POST /paws/v1/sync") == 0 {
		t.Fatalf("exit %d, requests %v", code, srv.requests)
	}
	n := srv.count("")
	Sync([]string{"--background-turn"}) // within PAWS_SYNC_INTERVAL and the check interval: nothing to do
	if srv.count("") != n {
		t.Errorf("a second round right after: %v", srv.requests)
	}
}

// blockedTurn is a finished Claude Code turn in session: paws denied `rm -rf build`, then Claude listed the folder and
// retried. stop is the turn's Stop hook event.
func blockedTurn(t *testing.T, home, cwd, session string) (stop map[string]any) {
	t.Helper()
	transcript := filepath.Join(t.TempDir(), session+".jsonl")
	event := func(name string, input map[string]any) map[string]any {
		e := map[string]any{"hook_event_name": name, "session_id": session, "transcript_path": transcript, "cwd": cwd}
		if input != nil {
			e["tool_name"], e["tool_input"] = "Bash", input
		}
		return e
	}
	if out := runGate(t, event("PreToolUse", map[string]any{"command": "rm -rf build"})); !strings.Contains(out, `"deny"`) {
		t.Fatalf("the rule didn't deny: %s", out)
	}
	start := time.Now().Add(-20 * time.Second)
	transcriptLines(t, transcript, start, []struct {
		cmd    string
		result string
		isErr  bool
	}{
		{"rm -rf build", "PreToolUse:Bash hook error: paws (rm-gate): load coreutils first", true},
		{"ls build", "a.o b.o", false},
		{"rm -rf build", "", false},
	})
	denyAt(t, home, start.Add(1100*time.Millisecond))
	return event("Stop", nil)
}

// cutOffStop is a Stop hook killed right after its first step, as `claude -p` exiting kills an async hook: the
// turn_end record is logged, nothing is graded.
func cutOffStop(t *testing.T, stop map[string]any) {
	t.Helper()
	// A moment after the turn (blockedTurn's log ends 15 s ago), so a next turn can come after it.
	cutOffStopAt(t, stop, time.Now().Add(-10*time.Second))
}

// cutOffStopAt is cutOffStop for a Stop hook that started at at.
func cutOffStopAt(t *testing.T, stop map[string]any, at time.Time) {
	t.Helper()
	data, _ := json.Marshal(stop)
	a := harness.Pick(adapters, "", data)
	h, err := a.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	gate.LogTelemetry("turn_end", h.Calls[0], turnEndFields(a, h, at))
}

// setDenyAt moves the n-th deny in the audit log (0 first) to at, as if paws denied the call then.
func setDenyAt(t *testing.T, home string, n int, at time.Time) {
	t.Helper()
	path := filepath.Join(home, "audit.log")
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for i, seen := 0, 0; i < len(lines); i++ {
		var rec map[string]any
		if json.Unmarshal([]byte(lines[i]), &rec) != nil || rec["verdict"] != "deny" {
			continue
		}
		if seen == n {
			rec["ts"], rec["at"] = at.UTC().Format(time.RFC3339), at.UTC().Format(time.RFC3339Nano)
			b, _ := json.Marshal(rec)
			lines[i] = string(b)
		}
		seen++
	}
	os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// twoBlockedTurns is a session with two finished turns, each with paws's deny of `rm -rf build`, then the listing
// and the retry: turn A from 60 s ago, turn B from 40 s ago. Both Stops were cut off. a and b are the transcripts
// their turn_end records name; full holds both turns, as the session's log does once flushed.
func twoBlockedTurns(t *testing.T, home, cwd, session, a, b string) (full []byte) {
	t.Helper()
	dir := t.TempDir()
	for range 2 {
		in := map[string]any{"hook_event_name": "PreToolUse", "session_id": session, "transcript_path": filepath.Join(dir, "none.jsonl"),
			"cwd": cwd, "tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}}
		if out := runGate(t, in); !strings.Contains(out, `"deny"`) {
			t.Fatalf("the rule didn't deny: %s", out)
		}
	}
	calls := []struct {
		cmd    string
		result string
		isErr  bool
	}{
		{"rm -rf build", "PreToolUse:Bash hook error: paws (rm-gate): load coreutils first", true},
		{"ls build", "a.o b.o", false},
		{"rm -rf build", "", false},
	}
	now := time.Now()
	turnA, turnB := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	transcriptLines(t, turnA, now.Add(-60*time.Second), calls)
	transcriptLines(t, turnB, now.Add(-40*time.Second), calls)
	ra, _ := os.ReadFile(turnA)
	rb, _ := os.ReadFile(turnB)
	full = append(ra, rb...)
	setDenyAt(t, home, 0, now.Add(-58900*time.Millisecond)) // just after each turn's first call
	setDenyAt(t, home, 1, now.Add(-38900*time.Millisecond))
	stop := func(path string) map[string]any {
		return map[string]any{"hook_event_name": "Stop", "session_id": session, "transcript_path": path, "cwd": cwd}
	}
	cutOffStopAt(t, stop(a), now.Add(-50*time.Second))
	cutOffStopAt(t, stop(b), now.Add(-30*time.Second))
	return full
}

// A turn whose Stop hook was cut off is graded at the next session start, and at the next portal round (whose upload
// then carries the outcome).
func TestACutOffStopIsGradedLater(t *testing.T) {
	for _, when := range []string{"session start", "sync"} {
		t.Run(when, func(t *testing.T) {
			home, srv := syncEnv(t)
			cwd, _ := os.Getwd()
			writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
			cutOffStop(t, blockedTurn(t, home, cwd, "sess-cut"))
			if got := outcomesIn(t, home); len(got) != 0 {
				t.Fatalf("graded before catch-up: %v", got)
			}
			if when == "session start" {
				// The hook itself grades nothing: the background sync it spawns does (run here in its place).
				var spawned string
				spawnSessionSync = func(cwd string) { spawned = cwd }
				t.Cleanup(func() { spawnSessionSync = func(string) {} })
				runGate(t, map[string]any{"hook_event_name": "SessionStart", "source": "startup", "session_id": "sess-next", "cwd": cwd})
				if got := outcomesIn(t, home); len(got) != 0 || spawned == "" {
					t.Fatalf("the SessionStart hook graded %v itself, spawned %q; want it left to the background sync", got, spawned)
				}
				if code := Sync([]string{"--background"}); code != 0 { // what the spawned process runs
					t.Fatalf("sync --background exit %d", code)
				}
			} else if code := Sync(nil); code != 0 {
				t.Fatalf("sync exit %d", code)
			}
			if got := outcomesIn(t, home); len(got) != 1 || !strings.HasPrefix(got[0], "fixed") {
				t.Errorf("outcomes %v; want the cut-off turn graded fixed", got)
			}
			if when == "sync" && !strings.Contains(strings.Join(srv.bodies, "\n"), `"outcome":"fixed"`) {
				t.Errorf("the sync didn't upload the outcome: %v", srv.bodies)
			}
		})
	}
}

// Catch-up grades a turn once, and leaves a turn its own Stop graded alone.
func TestCatchUpGradesATurnOnce(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	spawnTurnSync = func(string) {} // no portal round after the Stop below (it would catch up too); portalEnv restores it
	cutOffStop(t, blockedTurn(t, home, cwd, "sess-cut"))
	runGate(t, blockedTurn(t, home, cwd, "sess-ok")) // its Stop runs whole and grades it
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Fatalf("outcomes after the whole Stop: %v", got)
	}
	catchUpGrades()
	catchUpGrades()
	var bySession = map[string]int{}
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" {
			bySession[fmt.Sprint(rec["session"])]++
		}
	}
	if bySession["sess-cut"] != 1 || bySession["sess-ok"] != 1 {
		t.Errorf("outcomes by session %v; want one each", bySession)
	}
}

// A backlog is graded a few sessions per run, oldest first, so one run never pays for all of it.
func TestCatchUpIsBounded(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	for i := 0; i < catchUpSessions+2; i++ {
		cutOffStop(t, blockedTurn(t, home, cwd, fmt.Sprintf("sess-%d", i)))
	}
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != catchUpSessions {
		t.Errorf("one run graded %d turns, want %d", len(got), catchUpSessions)
	}
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != catchUpSessions+2 {
		t.Errorf("two runs graded %d turns, want %d", len(got), catchUpSessions+2)
	}
}

// A turn catch-up can't read in full yet (its transcript not flushed) isn't marked graded: it stays eligible, and the
// session's next Stop grades it, as it would have without catch-up.
func TestCatchUpLeavesAnUnflushedTurnForTheNextStop(t *testing.T) {
	home, _ := syncEnv(t)
	spawnTurnSync = func(string) {} // only the Stop below grades; portalEnv restores it
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	stop := blockedTurn(t, home, cwd, "sess-late")
	cutOffStop(t, stop)
	transcript := stop["transcript_path"].(string)
	flushed, _ := os.ReadFile(transcript)
	os.Remove(transcript) // not written yet when catch-up reads it
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 0 {
		t.Fatalf("graded without the transcript: %v", got)
	}
	// The log lands, and the session goes on: its next turn's Stop grades the turn before.
	next := time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339Nano)
	later := time.Now().Add(-4 * time.Second).UTC().Format(time.RFC3339Nano)
	os.WriteFile(transcript, append(flushed, []byte(`{"type":"user","timestamp":"`+next+`","message":{"role":"user","content":"thanks"}}`+"\n"+
		`{"type":"assistant","timestamp":"`+later+`","message":{"content":[{"type":"text","text":"done"}]}}`+"\n")...), 0o600)
	runGate(t, stop)
	if got := outcomesIn(t, home); len(got) != 1 || !strings.HasPrefix(got[0], "fixed") {
		t.Errorf("outcomes %v; want the earlier turn graded fixed by the next Stop", got)
	}
}

// Catch-up reads the rotated audit log too: a turn whose deny is in audit.log.1 and turn_end in audit.log is graded.
func TestCatchUpReadsTheRotatedLog(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	stop := blockedTurn(t, home, cwd, "sess-rot")
	log := filepath.Join(home, "audit.log")
	if err := os.Rename(log, log+".1"); err != nil { // the deny rotated out
		t.Fatal(err)
	}
	cutOffStop(t, stop)
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Errorf("outcomes %v; want the turn graded across the rotation", got)
	}
}

// Catch-up walks a session's turns in order from its graded mark: every cut-off turn is graded, and the first it
// can't read stops the session there (nothing after it is graded or passed) until it can.
func TestCatchUpWalksASessionsTurnsInOrder(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	full := twoBlockedTurns(t, home, cwd, "sess-two", a, b)
	os.WriteFile(b, full, 0o600) // turn B's log is there, turn A's isn't yet
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 0 {
		t.Fatalf("graded past a turn it couldn't read: %v", got)
	}
	os.WriteFile(a, full, 0o600)
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 2 {
		t.Errorf("outcomes %v; want both turns graded, in one run", got)
	}
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 2 {
		t.Errorf("a second run graded again: %v", got)
	}
}

// A transcript that ends before the turn's deny (not flushed yet) reads as a turn with nothing to grade: catch-up
// doesn't take that as settled, and grades the turn once the log has it.
func TestCatchUpWaitsForATranscriptThatEndsBeforeTheDeny(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	full := twoBlockedTurns(t, home, cwd, "sess-short", path, path)
	turnA := full[:len(full)/2] // only turn A is in the log so far
	os.WriteFile(path, turnA, 0o600)
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Fatalf("outcomes %v; want turn A graded and turn B left for later", got)
	}
	if mark := gradedThrough("sess-short"); !mark.Before(time.Now().Add(-31 * time.Second)) {
		t.Errorf("the mark %v passed turn B, which wasn't graded", mark)
	}
	os.WriteFile(path, full, 0o600)
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 2 {
		t.Errorf("outcomes %v; want turn B graded once its log landed", got)
	}
}

// A turn still not gradable an hour after it ended (its log is gone) is passed with no outcome, and it takes none of
// the run's slots: the newer sessions after it are still graded in the same run.
func TestCatchUpGivesUpOnAnOldUngradableTurn(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	old := blockedTurn(t, home, cwd, "sess-gone")
	setDenyAt(t, home, 0, time.Now().Add(-2*time.Hour))
	os.Remove(old["transcript_path"].(string))
	cutOffStopAt(t, old, time.Now().Add(-2*time.Hour+10*time.Second))
	for i := 0; i < catchUpSessions; i++ {
		cutOffStop(t, blockedTurn(t, home, cwd, fmt.Sprintf("sess-%d", i)))
		setDenyAt(t, home, 0, time.Now().Add(-2*time.Hour)) // blockedTurn moved every deny; put the old one back
	}
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != catchUpSessions {
		t.Errorf("one run graded %d turns, want the %d new ones", len(got), catchUpSessions)
	}
	if mark := gradedThrough("sess-gone"); mark.IsZero() {
		t.Error("the old ungradable turn should be passed")
	}
}

// A prompt's round runs in the UserPromptSubmit hook's own process: it never grades a cut-off turn. The background
// syncs do.
func TestAPromptsRoundDoesNotCatchUp(t *testing.T) {
	home, _ := syncEnv(t)
	t.Setenv("PAWS_SYNC_INTERVAL", "0s")
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	cutOffStop(t, blockedTurn(t, home, cwd, "sess-cut"))
	runGate(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "sess-next", "cwd": cwd, "prompt": "hi"})
	if got := outcomesIn(t, home); len(got) != 0 {
		t.Fatalf("the prompt hook graded %v", got)
	}
	if code := Sync([]string{"--background-turn"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Errorf("outcomes %v; want the background sync to grade the cut-off turn", got)
	}
}

// A run of cut-off Stops, then one that runs whole: that Stop grades its turn and the one before, and leaves the turn
// before that to catch-up instead of settling past it.
func TestAStopDoesNotSettlePastAMissedTurn(t *testing.T) {
	home, _ := syncEnv(t)
	spawnTurnSync = func(string) {} // portalEnv restores it
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	full := twoBlockedTurns(t, home, cwd, "sess-run", path, path) // turns A and B, both Stops cut off
	// Turn C: no block. Its Stop runs whole and reads C and the turn before (B), not A.
	c1 := time.Now().Add(-20 * time.Second).UTC().Format(time.RFC3339Nano)
	c2 := time.Now().Add(-19 * time.Second).UTC().Format(time.RFC3339Nano)
	full = append(full, []byte(`{"type":"user","timestamp":"`+c1+`","message":{"role":"user","content":"thanks"}}`+"\n"+
		`{"type":"assistant","timestamp":"`+c2+`","message":{"content":[{"type":"text","text":"done"}]}}`+"\n")...)
	os.WriteFile(path, full, 0o600)
	runGate(t, map[string]any{"hook_event_name": "Stop", "session_id": "sess-run", "transcript_path": path, "cwd": cwd})
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Fatalf("outcomes after the Stop: %v; want turn B graded", got)
	}
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 2 {
		t.Errorf("outcomes %v; want turn A graded by catch-up", got)
	}
}

// Catch-up reads as far back as the Stop's own grader (4 MB): a deny more than 1 MB of records before its turn_end
// (a long, busy turn) is still graded, not passed.
func TestCatchUpSeesADenyFarBackInTheLog(t *testing.T) {
	home, _ := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	stop := blockedTurn(t, home, cwd, "sess-busy")
	filler := strings.Repeat(actionLine("2026-10-01T10:00:00Z", `"tool":"Bash","action":"ls","command":"ls"`)+"\n", (3<<20)/200)
	appendLines(t, filepath.Join(home, "audit.log"), strings.TrimSuffix(filler, "\n"))
	cutOffStop(t, stop)
	catchUpGrades()
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Errorf("outcomes %v; want the turn graded", got)
	}
}
