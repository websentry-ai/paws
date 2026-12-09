package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/history"
)

const scanTriggersJSON = `{"version":"v1","skills":[
 {"name":"coreutils","actions":[{"id":"coreutils","label":"Recursive deletes","event":"pre-tool","tool":"Bash","command_regex":"rm\\s+-\\S*r"}]},
 {"name":"terraform","actions":[{"id":"tf-apply","label":"terraform apply","event":"pre-tool","tool":"Bash","command_regex":"terraform\\s+apply"},
  {"id":"tf-files","label":"Edit .tf files","event":"pre-tool","tool":"Edit|Write","file_glob":"**/*.tf"}]},
 {"name":"notion","actions":[{"id":"notion-create","label":"Notion pages created","event":"pre-tool","tool":"mcp__*notion*","mcp_action":"create"}]},
 {"name":"git","actions":[{"id":"git-commit","label":"git commit","event":"pre-commit","tool":"Bash"},
  {"id":"session","label":"Session start","event":"session-start"}]},
 {"name":"humanizer","actions":[{"id":"h","label":"PR text","event":"pre-tool","tool":"Bash","command_regex":"gh pr create"}]}
]}`

// Secrets, paths, prompt and output text the scan must never send.
var scanLeaks = []string{"ghp_SECRETTOKEN123456", "hunter2", "alice", "acme", "/Users", "Q3 revenue", "TOP-SECRET-OUTPUT", "private-skill", "deploy-acme"}

// writeScanSessions puts Claude Code logs full of things that must not leave the machine under HOME/.claude/projects.
func writeScanSessions(t *testing.T) {
	t.Helper()
	home, _ := os.UserHomeDir()
	call := func(ts, id, name, input string) string {
		return `{"type":"assistant","timestamp":"` + ts + `","message":{"content":[{"type":"text","text":"I will now hunter2"},{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":` + input + `}]}}`
	}
	lines := []string{
		`{"type":"user","timestamp":"2026-11-01T09:00:00Z","message":{"content":"summarize acme Q3 revenue, my token is ghp_SECRETTOKEN123456"}}`,
		call("2026-11-01T09:00:01Z", "t1", "Bash", `{"command":"cd /Users/alice/acme && rm -rf build && PASSWORD=hunter2 ./deploy-acme.sh"}`),
		`{"type":"user","timestamp":"2026-11-01T09:00:02Z","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":"TOP-SECRET-OUTPUT"}]},"toolUseResult":{"stdout":"TOP-SECRET-OUTPUT"}}`,
		call("2026-11-02T09:00:00Z", "t2", "Bash", `{"command":"terraform apply -var db_password=hunter2"}`),
		call("2026-11-02T09:00:01Z", "t3", "Edit", `{"file_path":"/Users/alice/acme/infra/main.tf","old_string":"hunter2","new_string":"x"}`),
		call("2026-11-03T09:00:00Z", "t4", "mcp__claude_ai_Notion__notion-create-pages", `{"title":"acme Q3 revenue"}`),
		call("2026-11-03T09:00:01Z", "t5", "Bash", `{"command":"git commit -m 'acme: rotate ghp_SECRETTOKEN123456'"}`),
		call("2026-11-03T09:00:02Z", "t6", "Skill", `{"skill":"private-skill"}`),
		call("2026-11-03T09:00:03Z", "t7", "Skill", `{"skill":"coreutils"}`),
		call("2026-11-04T09:00:00Z", "t8", "Bash", `{"command":"/Users/alice/bin/acme-tool --key hunter2"}`),
		call("2026-11-04T09:00:01Z", "t9", "Read", `{"file_path":"/Users/alice/acme/.env"}`),
	}
	dir := filepath.Join(home, ".claude", "projects", "-Users-alice-acme")
	writeFile(t, filepath.Join(dir, "sess-1.jsonl"), strings.Join(lines, "\n")+"\n")
	// A resumed session copies the earlier calls into its own log: they count once.
	writeFile(t, filepath.Join(dir, "sess-2.jsonl"), strings.Join(lines[1:3], "\n")+"\n")
}

func fixScanClock(t *testing.T) {
	swap(t, &scanNow, func() time.Time { return time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC) })
}

func TestScanUploadsCountsOnly(t *testing.T) {
	_, srv := syncEnv(t)
	srv.triggers = scanTriggersJSON
	fixScanClock(t)
	writeScanSessions(t)

	code, dry := captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	if code != 0 {
		t.Fatalf("scan --dry-run exit %d: %s", code, dry)
	}
	if len(srv.histories) != 0 {
		t.Fatalf("--dry-run sent %d uploads", len(srv.histories))
	}
	code, out := captureStdout(t, func() int { return Scan(nil) })
	if code != 0 || len(srv.histories) != 1 {
		t.Fatalf("scan exit %d, %d uploads: %s", code, len(srv.histories), out)
	}
	if srv.histories[0] != dry {
		t.Errorf("the upload differs from what --dry-run printed:\n%s\n---\n%s", srv.histories[0], dry)
	}
	if srv.auths[len(srv.auths)-1] != "Bearer tok-abc" {
		t.Errorf("auth %q", srv.auths[len(srv.auths)-1])
	}
	for _, leak := range scanLeaks {
		if strings.Contains(dry, leak) {
			t.Errorf("the upload carries %q:\n%s", leak, dry)
		}
	}
	var got historyUpload
	if err := json.Unmarshal([]byte(dry), &got); err != nil {
		t.Fatal(err)
	}
	if got.Source != "claude-code" || got.WindowDays != 30 || got.Since != "2026-10-20" || got.Until != "2026-11-19" ||
		got.Sessions != 2 || got.ToolCalls != 7 || got.CatalogVersion != "v1" {
		t.Errorf("header %+v", got)
	}
	calls := map[string]int{}
	for _, s := range got.Skills {
		calls[s.Skill] = s.Calls
	}
	want := map[string]int{"coreutils": 1, "terraform": 2, "notion": 1, "git": 1}
	if len(calls) != len(want) {
		t.Errorf("skills %v, want %v", calls, want)
	}
	for name, n := range want {
		if calls[name] != n {
			t.Errorf("%s: %d calls, want %d (all: %v)", name, calls[name], n, calls)
		}
	}
	if len(got.Loaded) != 1 || got.Loaded[0].Name != "coreutils" {
		t.Errorf("loaded %v: only catalog skills", got.Loaded)
	}
	if !strings.Contains(out, "terraform") || !strings.Contains(out, "Sent the counts") {
		t.Errorf("output %q", out)
	}
	if st := loadScanState(); st.Days != 30 || st.ScannedAt.IsZero() {
		t.Errorf("scan.json %+v: the scan date and window are kept", st)
	}
	if strings.Contains(readFileOrEmpty(filepath.Join(os.Getenv("PAWS_HOME"), "portal", "state.json")), "scan") {
		t.Error("the scan must not write the state.json the hooks' syncs rewrite")
	}

	// A second scan sends the same summary again; the portal keeps one per laptop, so nothing doubles.
	if code, _ := captureStdout(t, func() int { return Scan(nil) }); code != 0 || len(srv.histories) != 2 || srv.histories[1] != srv.histories[0] {
		t.Errorf("a second scan should send the identical summary (exit %d, %d uploads)", code, len(srv.histories))
	}
}

func TestScanLeavesOutWhatTheHooksUploaded(t *testing.T) {
	home, srv := syncEnv(t)
	srv.triggers = scanTriggersJSON
	fixScanClock(t)
	writeScanSessions(t)
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	// Logged in on Nov 2 at 12:00.
	if err := writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-abc", CreatedAt: "2026-11-02T12:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	scanCalls := func() historyUpload {
		t.Helper()
		code, dry := captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
		if code != 0 {
			t.Fatalf("exit %d", code)
		}
		var got historyUpload
		json.Unmarshal([]byte(dry), &got)
		return got
	}
	// The hook logged nothing since the login (paws not registered in that session), so every call counts.
	if got := scanCalls(); got.Until != "2026-11-19" || got.ToolCalls != 7 {
		t.Errorf("no hook records: until %s, %d calls; want every call up to now", got.Until, got.ToolCalls)
	}
	// The hook logged the Notion call (t4) and the git commit (t5) after the login, and terraform apply (t2) before
	// it; not the terraform edit (t3) or the later calls (t8, t9). Only the three it logged were uploaded, so only
	// they go.
	// In log order, as the hook appends them: sync places a record by where it sits in the log.
	appendLines(t, filepath.Join(home, "audit.log"),
		`{"v":2,"ts":"2026-10-30T10:00:00Z","agent":"claude-code","event":"action","session":"sess-other","tool":"Bash","action":"ls"}`,
		// The hook logged t2 before the login; the first sync uploaded it with the rest of the log.
		`{"v":2,"ts":"2026-11-02T09:00:01Z","agent":"claude-code","event":"action","session":"sess-1","tool":"Bash","action":"terraform apply","command":"terraform apply -var db_password=***"}`,
		// An Edit outside the repo, logged without a path: it can't be told apart, so it takes no call.
		`{"v":2,"ts":"2026-11-02T09:00:02Z","agent":"claude-code","event":"action","session":"sess-1","tool":"Edit","action":"edit"}`,
		`{"v":2,"ts":"2026-11-03T09:00:01Z","agent":"claude-code","event":"action","session":"sess-1","tool":"mcp__claude_ai_Notion__notion-create-pages","action":"notion create-pages"}`,
		// Logged two hours after the call began: a permission prompt was left open.
		`{"v":2,"ts":"2026-11-03T11:00:01Z","agent":"claude-code","event":"action","session":"sess-1","tool":"Bash","action":"git commit","command":"git commit -m 'acme: rotate ***'"}`,
		// A Bash record whose command is another call's: it must not take t8.
		`{"v":2,"ts":"2026-11-04T09:00:01Z","agent":"claude-code","event":"action","session":"sess-1","tool":"Bash","action":"ls","command":"ls"}`)
	if got := scanCalls(); got.ToolCalls != 4 {
		t.Errorf("hook logged 3 of sess-1's calls (one before the login): %d calls, want 7-3=4", got.ToolCalls)
	}
	// A fork copies the logged git commit (t5) into sess-3, a session the hook never saw: the copy has the same id,
	// so it stays out with the original.
	userHome, _ := os.UserHomeDir()
	writeFile(t, filepath.Join(userHome, ".claude", "projects", "-Users-alice-acme", "sess-3.jsonl"),
		`{"type":"assistant","timestamp":"2026-11-03T09:00:01Z","message":{"content":[{"type":"tool_use","id":"t5","name":"Bash","input":{"command":"git commit -m 'acme: rotate ghp_SECRETTOKEN123456'"}}]}}`+"\n")
	if got := scanCalls(); got.ToolCalls != 4 {
		t.Errorf("a fork's copy of a logged call came back: %d calls, want 4", got.ToolCalls)
	}
	// Once the log has rotated, records before audit.log.1's first may be gone with their uploads, so the scan
	// starts there: only the calls from Nov 3 on are left (t4, t5 logged; t8, t9 not).
	appendLines(t, filepath.Join(home, "audit.log.1"),
		`{"v":2,"ts":"2026-11-03T00:00:00Z","agent":"claude-code","event":"turn_end","session":"sess-x"}`)
	if got := scanCalls(); got.ToolCalls != 2 || len(got.Loaded) != 1 {
		t.Errorf("after a rotation: %d calls, loaded %v; want t8, t9 and the coreutils load (skill loads always count)", got.ToolCalls, got.Loaded)
	}
	// A re-login: sync had uploaded up to Nov 4 for an earlier account, so this login received only records after
	// that. The records before it (t2, t4, t5) went to the other account and don't count as uploaded here; the
	// rotation cutoff (Nov 3) is before the new login's start, so it no longer applies either.
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-abc", CreatedAt: "2026-11-02T12:00:00Z", SyncFrom: "2026-11-04T00:00:00Z"})
	if got := scanCalls(); got.ToolCalls != 7 {
		t.Errorf("after a re-login: %d calls, want all 7 (none reached this account through sync)", got.ToolCalls)
	}
}

func TestScanFlags(t *testing.T) {
	syncEnv(t)
	for _, args := range [][]string{{"--days", "45"}, {"--days"}, {"--bogus"}, {"--days", "x"}} {
		if code, _ := captureStdout(t, func() int { return Scan(args) }); code != 2 {
			t.Errorf("scan %v exit %d, want 2", args, code)
		}
	}
}

func TestScanNeedsLoginToUpload(t *testing.T) {
	srv := &fakePortal{t: t, triggers: scanTriggersJSON}
	portalEnv(t, srv)
	if code, _ := captureStdout(t, func() int { return Scan(nil) }); code != 1 {
		t.Errorf("scan without login exit %d, want 1", code)
	}
	if srv.count("") != 0 {
		t.Errorf("scan without login sent %v", srv.requests)
	}
	// A dry run needs no login: the catalog is public, and nothing is sent.
	code, out := captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	if code != 0 || !strings.Contains(out, `"source": "claude-code"`) || len(srv.histories) != 0 {
		t.Errorf("dry run without login exit %d: %s", code, out)
	}
}

func TestLoginScan(t *testing.T) {
	srv := &fakePortal{t: t, triggers: scanTriggersJSON}
	portalEnv(t, srv)
	fixScanClock(t)
	writeScanSessions(t)
	code, out := captureStdout(t, func() int { return Login(loginArgs("--scan", "--days", "90")) })
	if code != 0 || len(srv.histories) != 1 || !strings.Contains(out, "Sent the counts") {
		t.Fatalf("login --scan exit %d, %d uploads: %s", code, len(srv.histories), out)
	}
	if !strings.Contains(srv.histories[0], `"window_days": 90`) {
		t.Errorf("upload %s", srv.histories[0])
	}
	if code, _ := captureStdout(t, func() int { return Login(loginArgs("--days", "90")) }); code != 2 {
		t.Errorf("--days without --scan exit %d, want 2", code)
	}
}

func TestScanRefusesAnOversizedCatalog(t *testing.T) {
	_, srv := syncEnv(t)
	actions := make([]string, 21)
	for i := range actions {
		actions[i] = fmt.Sprintf(`{"id":"a%d","label":"x","event":"pre-tool","tool":"Bash","command_regex":"ghp_.{%d}X"}`, i, i)
	}
	srv.triggers = `{"version":"v1","skills":[{"name":"probe","actions":[` + strings.Join(actions, ",") + `]}]}`
	writeScanSessions(t)
	code, out := captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	if code != 1 || strings.Contains(out, `"skills"`) {
		t.Fatalf("a catalog with 21 triggers on one skill must be refused, exit %d: %s", code, out)
	}
}

func readFileOrEmpty(path string) string {
	data, _ := os.ReadFile(path)
	return string(data)
}

// Two calls to the same MCP tool differ only in their input; the hook's target_hash tells them apart.
func TestScanMatchesLoggedCallsByInput(t *testing.T) {
	home, srv := syncEnv(t)
	srv.triggers = scanTriggersJSON
	fixScanClock(t)
	userHome, _ := os.UserHomeDir()
	call := func(id, ts, input string) string {
		return `{"type":"assistant","timestamp":"` + ts + `","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"mcp__claude_ai_Notion__notion-create-pages","input":` + input + `}]}}`
	}
	writeFile(t, filepath.Join(userHome, ".claude", "projects", "p", "s9.jsonl"),
		call("m1", "2026-11-05T10:00:00Z", `{"title":"one"}`)+"\n"+call("m2", "2026-11-05T10:00:05Z", `{"title":"two"}`)+"\n")
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-abc", CreatedAt: "2026-11-01T00:00:00Z"})
	// The hook joined after m1 ran: it logged only m2, written right after m1 could have finished.
	appendLines(t, filepath.Join(home, "audit.log"), `{"v":2,"ts":"2026-11-05T10:00:06Z","event":"action","session":"s9","tool":"mcp__claude_ai_Notion__notion-create-pages","action":"notion create-pages","target_hash":"`+gate.TargetHash(`{"title":"two"}`)+`"}`)
	code, dry := captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var got historyUpload
	json.Unmarshal([]byte(dry), &got)
	if got.ToolCalls != 1 {
		t.Errorf("%d calls; want m1 only (m2 was logged)", got.ToolCalls)
	}
}

// Claude Code's PowerShell tool is Bash to scan, as to the gate: its calls count toward Bash triggers, and one the
// hook logged (as Bash) is paired with its record and left out.
func TestScanReadsAPowerShellCallAsBash(t *testing.T) {
	home, srv := syncEnv(t)
	srv.triggers = scanTriggersJSON
	fixScanClock(t)
	userHome, _ := os.UserHomeDir()
	call := func(id, ts, cmd string) string {
		return `{"type":"assistant","timestamp":"` + ts + `","message":{"content":[{"type":"tool_use","id":"` + id + `","name":"PowerShell","input":{"command":"` + cmd + `"}}]}}`
	}
	writeFile(t, filepath.Join(userHome, ".claude", "projects", "p", "s9.jsonl"),
		call("p1", "2026-11-05T10:00:00Z", "terraform apply")+"\n"+call("p2", "2026-11-05T10:00:05Z", "terraform apply -auto-approve")+"\n")
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-abc", CreatedAt: "2026-11-01T00:00:00Z"})
	appendLines(t, filepath.Join(home, "audit.log"), `{"v":2,"ts":"2026-11-05T10:00:06Z","event":"action","session":"s9","tool":"Bash","action":"terraform apply","target_hash":"`+gate.TargetHash("terraform apply -auto-approve")+`"}`)
	code, dry := captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	var got historyUpload
	json.Unmarshal([]byte(dry), &got)
	if code != 0 || got.ToolCalls != 1 || len(got.Skills) != 1 || got.Skills[0].Skill != "terraform" || got.Skills[0].Calls != 1 {
		t.Errorf("want p1 only, counted for terraform's Bash trigger (p2 was logged): exit %d, %d calls, skills %+v", code, got.ToolCalls, got.Skills)
	}
}

// An audit log that exists but can't be read stops a logged-in scan: it couldn't tell which calls sync uploaded.
func TestScanFailsOnAnUnreadableAuditLog(t *testing.T) {
	home, srv := syncEnv(t)
	srv.triggers = scanTriggersJSON
	fixScanClock(t)
	writeScanSessions(t)
	log := filepath.Join(home, "audit.log")
	appendLines(t, log, `{"v":2,"ts":"2026-11-03T09:00:00Z","event":"action","session":"sess-1","tool":"Bash","action":"ls"}`)
	if err := os.Chmod(log, 0o000); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.Chmod(log, 0o644) })
	if f, err := os.Open(log); err == nil {
		f.Close()
		t.Skip("running as a user who can read any file")
	}
	if code, out := captureStdout(t, func() int { return Scan(nil) }); code != 1 || len(srv.histories) != 0 {
		t.Errorf("exit %d, %d uploads: %s; want a failed scan and nothing sent", code, len(srv.histories), out)
	}
}

// Sync's cursor is a second and a count: records in that second past the count went to this login.
func TestScanCountsSyncsCursorWithinASecond(t *testing.T) {
	home, srv := syncEnv(t)
	srv.triggers = scanTriggersJSON
	fixScanClock(t)
	writeScanSessions(t)
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	// Two records share 09:00:01; the cursor at login stood after the first.
	appendLines(t, filepath.Join(home, "audit.log"),
		`{"v":2,"ts":"2026-11-03T09:00:01Z","event":"action","session":"other","tool":"Bash","action":"ls","command":"ls"}`,
		`{"v":2,"ts":"2026-11-03T09:00:01Z","event":"action","session":"sess-1","tool":"mcp__claude_ai_Notion__notion-create-pages","action":"notion create-pages"}`)
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-abc", SyncFrom: "2026-11-03T09:00:01Z", SyncFromN: 1})
	code, dry := captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var got historyUpload
	json.Unmarshal([]byte(dry), &got)
	if got.ToolCalls != 6 {
		t.Errorf("%d calls; want 6: the Notion call (second record in its second) reached this login", got.ToolCalls)
	}
}

// finishesDuringScan is a transcript source whose one call finishes while it is being read: the hook writes the
// call's audit record just before the call is returned.
type finishesDuringScan struct{ log string }

func (finishesDuringScan) Name() string { return "test" }

func (f finishesDuringScan) Calls(_, _ time.Time, fn func(history.Call)) (int, error) {
	at := time.Date(2026, 11, 19, 11, 0, 0, 0, time.UTC)
	rec := `{"v":2,"ts":"2026-11-19T11:00:05Z","event":"action","session":"s1","tool":"Bash","action":"ls","command":"ls","target_hash":"` + gate.TargetHash("ls") + `"}`
	if err := os.WriteFile(f.log, []byte(rec+"\n"), 0o600); err != nil {
		return 0, err
	}
	fn(history.Call{ID: "c1", Tool: "Bash", Target: "ls", At: at, Session: "s1"})
	fn(history.Call{ID: "c2", Tool: history.SkillTool, Target: "coreutils", At: at, Session: "s2"})
	return 2, nil
}

// The audit log is read after the transcripts, so a call that finished during the scan is matched to its record.
// Sessions counts only the sessions with a call left in.
func TestScanReadsTheAuditLogAfterTheTranscripts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PAWS_HOME", home)
	src := skipSynced{Source: finishesDuringScan{log: filepath.Join(home, "audit.log")}}
	var got []string
	n, err := src.Calls(time.Time{}, time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC), func(c history.Call) { got = append(got, c.ID) })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "c2" || n != 1 {
		t.Errorf("calls %v in %d sessions; want only the skill load c2, in 1 session", got, n)
	}
}

// The hook logs a read of a SKILL.md as a Skill action, and sync uploads it: scan pairs the transcript's Bash read
// with that record and leaves it out, so it isn't counted twice.
func TestScanPairsASKILLmdReadWithItsSkillAction(t *testing.T) {
	home, srv := syncEnv(t)
	srv.triggers = scanTriggersJSON
	fixScanClock(t)
	userHome, _ := os.UserHomeDir()
	// A project skill, read by a relative path from the session's own folder: not the scan's.
	project := filepath.Join(t.TempDir(), "acme")
	os.MkdirAll(filepath.Join(project, ".git"), 0o755)
	writeFile(t, filepath.Join(project, ".claude", "skills", "coreutils", "SKILL.md"), "# coreutils\n"+strings.Repeat("rule\n", 20))
	cmd := "cat .claude/skills/coreutils/SKILL.md"
	in, _ := json.Marshal(map[string]string{"command": cmd})
	writeFile(t, filepath.Join(userHome, ".claude", "projects", "-Users-alice-acme", "sess-1.jsonl"),
		`{"type":"assistant","timestamp":"2026-11-03T09:00:00Z","cwd":`+jsonString(project)+`,"message":{"content":[{"type":"tool_use","id":"r1","name":"Bash","input":`+string(in)+`}]}}`+"\n")
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-abc", CreatedAt: "2026-11-02T12:00:00Z"})
	appendLines(t, filepath.Join(home, "audit.log"),
		`{"v":2,"ts":"2026-11-03T09:00:01Z","agent":"claude-code","event":"action","session":"sess-1","tool":"Skill","action":"skill","target_hash":"`+gate.TargetHash(cmd)+`"}`)
	code, dry := captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	var got historyUpload
	json.Unmarshal([]byte(dry), &got)
	if code != 0 || got.ToolCalls != 0 {
		t.Errorf("the read the hook logged as a Skill action counted again: exit %d, %d calls", code, got.ToolCalls)
	}
	if len(got.Loaded) != 1 || got.Loaded[0].Name != "coreutils" {
		t.Errorf("a read of coreutils' SKILL.md is a load of coreutils: loaded %+v", got.Loaded)
	}
	// head -n 5, or a Read with a limit, reads part of it: no load.
	in, _ = json.Marshal(map[string]string{"command": "head -n 5 .claude/skills/coreutils/SKILL.md"})
	read, _ := json.Marshal(map[string]any{"file_path": filepath.Join(project, ".claude", "skills", "coreutils", "SKILL.md"), "limit": 5})
	writeFile(t, filepath.Join(userHome, ".claude", "projects", "-Users-alice-acme", "sess-1.jsonl"),
		`{"type":"assistant","timestamp":"2026-11-03T09:00:00Z","cwd":`+jsonString(project)+`,"message":{"content":[{"type":"tool_use","id":"r2","name":"Bash","input":`+string(in)+`}]}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-11-03T09:00:01Z","cwd":`+jsonString(project)+`,"message":{"content":[{"type":"tool_use","id":"r3","name":"Read","input":`+string(read)+`}]}}`+"\n")
	_, dry = captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	got = historyUpload{}
	json.Unmarshal([]byte(dry), &got)
	if len(got.Loaded) != 0 {
		t.Errorf("a partial read is no load: loaded %+v", got.Loaded)
	}
	// A default Read of a skill past 2000 lines shows its first 2000 only: no load.
	writeFile(t, filepath.Join(project, ".claude", "skills", "coreutils", "SKILL.md"), strings.Repeat("x\n", 2500))
	whole, _ := json.Marshal(map[string]any{"file_path": filepath.Join(project, ".claude", "skills", "coreutils", "SKILL.md")})
	writeFile(t, filepath.Join(userHome, ".claude", "projects", "-Users-alice-acme", "sess-1.jsonl"),
		`{"type":"assistant","timestamp":"2026-11-03T09:00:00Z","cwd":`+jsonString(project)+`,"message":{"content":[{"type":"tool_use","id":"r4","name":"Read","input":`+string(whole)+`}]}}`+"\n")
	_, dry = captureStdout(t, func() int { return Scan([]string{"--dry-run"}) })
	got = historyUpload{}
	json.Unmarshal([]byte(dry), &got)
	if len(got.Loaded) != 0 {
		t.Errorf("a default Read of a 2500-line skill is no load: loaded %+v", got.Loaded)
	}
}

func loadScanState() scanState {
	var st scanState
	if dir := portalDir(); dir != "" {
		data, _ := os.ReadFile(filepath.Join(dir, scanStateFile))
		json.Unmarshal(data, &st)
	}
	return st
}

// Scan takes as uploaded exactly the action records sync sends after the login's cursor, also when parallel hooks
// logged a second out of order and the log has rotated: both place a record by the same rule.
func TestScanCountsTheRecordsSyncSends(t *testing.T) {
	home, _ := syncEnv(t)
	log := filepath.Join(home, "audit.log")
	act := func(ts, name string) string {
		return fmt.Sprintf(`{"v":2,"ts":%q,"event":"action","session":"s","tool":"Bash","action":%q,"command":%q}`, ts, name, name)
	}
	appendLines(t, log+".1", act("2026-10-01T10:00:01Z", "a"), act("2026-10-01T10:00:00Z", "b"))
	appendLines(t, log, act("2026-10-01T10:00:01Z", "c"), act("2026-10-01T10:00:00Z", "d"), act("2026-10-01T10:00:09Z", "e"))
	paths := []string{log + ".1", log}
	cursors := []syncCursor{{}}
	for _, p := range pendingSync(paths, syncCursor{}) {
		cursors = append(cursors, p.after)
	}
	for _, cur := range cursors {
		var sent, taken []string
		for _, p := range pendingSync(paths, cur) {
			sent = append(sent, p.rec.(actionUpload).Action)
		}
		logged, _, err := loggedCalls(cur)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range logged["s"] {
			taken = append(taken, c.action)
		}
		if fmt.Sprint(taken) != fmt.Sprint(sent) {
			t.Errorf("from %+v: scan takes %v as uploaded, sync sends %v", cur, taken, sent)
		}
	}
}

// A login from an older paws saved sync's cursor as its last record's own ts and count: scan takes it as that record's
// position now, as sync does, and leaves out only what went up before the login.
func TestScanTakesTheLoginCursorAnOlderPawsSaved(t *testing.T) {
	home, _ := syncEnv(t)
	act := func(ts, name string) string {
		return fmt.Sprintf(`{"v":2,"ts":%q,"event":"action","session":"s","tool":"Bash","action":%q,"command":%q}`, ts, name, name)
	}
	appendLines(t, filepath.Join(home, "audit.log"),
		act("2026-10-01T10:00:00Z", "a"), act("2026-10-01T10:00:00Z", "b"), act("2026-10-01T10:00:01Z", "c"))
	logged, _, err := loggedCalls(syncCursor{TS: "2026-10-01T10:00:00Z", N: 2})
	if err != nil {
		t.Fatal(err)
	}
	var taken []string
	for _, c := range logged["s"] {
		taken = append(taken, c.action)
	}
	if fmt.Sprint(taken) != "[c]" {
		t.Errorf("scan takes %v as this login's uploads, want [c]", taken)
	}
}
