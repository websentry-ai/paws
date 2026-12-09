package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakePortal is the portal API. /sync answers with statuses[i] (200 once they run out) and
// reports configHash; /config/hash and /config serve configHash and config. failWith, when set,
// answers every request with that status. Every request is listed in requests.
type fakePortal struct {
	t           *testing.T
	mu          sync.Mutex
	statuses    []int
	failWith    int
	configHash  string
	config      string
	bodies      []string // /sync bodies
	auths       []string
	requests    []string
	loginBody   map[string]string // the /device/token request
	loginEmail  string            // account_email in the /device/token reply; "" leaves it out, like an older portal
	replaced    []string          // `replaces` of each /device/replace request, with its Authorization after a space
	replaceWith int               // the /device/replace status (0 is 200); 404 is a portal from before it
	onReplace   func()            // runs when /device/replace is asked, before it answers
	before      map[string]func() // runs before answering "METHOD /path", as if it happened while the request waited
	triggers    string            // the /catalog/triggers reply
	histories   []string
}

func (s *fakePortal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.Method+" "+r.URL.Path)
	if f := s.before[r.Method+" "+r.URL.Path]; f != nil {
		f()
	}
	if s.failWith != 0 {
		w.WriteHeader(s.failWith)
		io.WriteString(w, `{"error":"boom"}`)
		return
	}
	hash := s.configHash
	if hash == "" {
		hash = "h0"
	}
	switch r.Method + " " + r.URL.Path {
	case "POST /paws/v1/sync":
		b, _ := io.ReadAll(r.Body)
		i := len(s.bodies)
		s.bodies = append(s.bodies, string(b))
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		status := http.StatusOK
		if i < len(s.statuses) {
			status = s.statuses[i]
		}
		w.WriteHeader(status)
		if status != http.StatusOK {
			io.WriteString(w, `{"error":"unknown token"}`)
			return
		}
		fmt.Fprintf(w, `{"accepted":%d,"rejected":0,"config_hash":%q}`, len(decodeSync(s.t, string(b))), hash)
	case "GET /paws/v1/config/hash":
		fmt.Fprintf(w, `{"config_hash":%q}`, hash)
	case "GET /paws/v1/config":
		cfg := s.config
		if cfg == "" {
			cfg = fmt.Sprintf(`{"config_hash":%q,"skills":[]}`, hash)
		}
		io.WriteString(w, cfg)
	case "GET /paws/v1/catalog/triggers":
		io.WriteString(w, s.triggers)
	case "POST /paws/v1/history":
		b, _ := io.ReadAll(r.Body)
		s.histories = append(s.histories, string(b))
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		io.WriteString(w, `{"saved":true}`)
	case "POST /paws/v1/device/replace":
		if s.onReplace != nil {
			s.onReplace()
		}
		if s.replaceWith != 0 {
			s.replaced = append(s.replaced, "failed")
			w.WriteHeader(s.replaceWith)
			io.WriteString(w, `{"error":"boom"}`)
			return
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		s.replaced = append(s.replaced, body["replaces"]+" "+r.Header.Get("Authorization"))
		io.WriteString(w, `{"replaced":true}`)
	case "POST /paws/v1/device/logout":
		s.auths = append(s.auths, r.Header.Get("Authorization"))
		io.WriteString(w, `{"logged_out":true}`)
	case "POST /paws/v1/device/code":
		io.WriteString(w, `{"device_code":"dev-123","user_code":"WXYZ-4823","verification_uri":"https://portal.example/device","interval":1,"expires_in":600}`)
	case "POST /paws/v1/device/token": // confirmed at once
		s.loginBody = nil // Decode merges into a map it already has
		json.NewDecoder(r.Body).Decode(&s.loginBody)
		if s.loginEmail != "" {
			json.NewEncoder(w).Encode(map[string]any{"status": "ok", "token": "tok-login", "device_id": 7, "account_email": s.loginEmail})
			return
		}
		io.WriteString(w, `{"status":"ok","token":"tok-login","device_id":7}`)
	default:
		s.t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

// count returns how many requests matched method+path ("" counts them all).
func (s *fakePortal) count(req string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.requests {
		if req == "" || r == req {
			n++
		}
	}
	return n
}

func decodeSync(t *testing.T, body string) []map[string]any {
	t.Helper()
	var b struct{ Records []map[string]any }
	if err := json.Unmarshal([]byte(body), &b); err != nil {
		t.Fatalf("bad sync body %q: %v", body, err)
	}
	return b.Records
}

// syncEnv is a logged-in PAWS_HOME talking to a fakePortal.
func syncEnv(t *testing.T, statuses ...int) (string, *fakePortal) {
	t.Helper()
	srv := &fakePortal{t: t, statuses: statuses}
	home := portalEnv(t, srv)
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	if err := writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-abc"}); err != nil {
		t.Fatal(err)
	}
	return home, srv
}

func appendLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		fmt.Fprintln(f, l)
	}
}

// ruleRecord is an audit log rule record as logAudit writes it, target and session included.
func ruleRecord(ts, name, verdict, satisfiedBy, session, source, skill string) string {
	rec := map[string]any{
		"v": 2, "ts": ts, "agent": "claude-code", "event": "pre-tool", "tool": "Bash",
		"target": "gh pr create --body 'SECRET-TEXT'", "rule": name, "action": "require-skill",
		"verdict": verdict, "source": source, "session": session,
	}
	if satisfiedBy != "" {
		rec["satisfied_by"] = satisfiedBy
	}
	if skill != "" {
		rec["skill"] = skill
	}
	b, _ := json.Marshal(rec)
	return string(b)
}

// writeRule writes a rule file with this frontmatter and trusts the repo it's in.
func writeRule(t *testing.T, path, frontmatter string) {
	t.Helper()
	writeFile(t, path, "---\n"+frontmatter+"---\n")
	trustRulesAt(t, path)
}

// actionLine is an audit action record as gate.LogAction writes it.
func actionLine(ts, fields string) string {
	return `{"v":2,"ts":"` + ts + `","agent":"claude-code","event":"action","session":"sess-9",` + fields + `}`
}

func TestSyncUploadsRuleAndActionRecords(t *testing.T) {
	home, srv := syncEnv(t)
	catalogRule := filepath.Join(home, "packs", "writing", "writing", "humanizer-pr.md")
	writeRule(t, catalogRule, "name: humanizer-pr\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: \\bgh\\s+pr\\s+create\\b\naction:\n  type: require-skill\n  skill: humanizer\n")
	userRule := filepath.Join(home, "my-rule.md")
	writeRule(t, userRule, "name: my-rule\nevent: pre-tool\nmatcher:\n  command_regex: private-regex\naction:\n  type: require-skill\n  skill: tdd\n")
	portalRule := filepath.Join(home, "portal", "git--commit.md")
	if err := os.MkdirAll(filepath.Dir(portalRule), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(portalRule, []byte("---\nname: git--commit\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git commit\naction:\n  type: require-skill\n  skill: git\n---\nMake a commit\n"), 0o644)
	gone := filepath.Join(home, "deleted.md")
	readRule := `{"v":2,"ts":"2026-10-01T10:00:10Z","event":"pre-tool","tool":"Read","target":` + jsonString(filepath.Join(home, "notes.txt")) + `,"rule":"my-rule","action":"require-skill","verdict":"deny","source":` + jsonString(userRule) + `,"session":"sess-3","skill":"tdd"}`

	appendLines(t, filepath.Join(home, "audit.log"),
		ruleRecord("2026-10-01T10:00:00Z", "humanizer-pr", "deny", "", "sess-1", catalogRule, "humanizer"),
		`{"v":2,"ts":"2026-10-01T10:00:01Z","event":"skill_invoked","skill":"humanizer","session":"sess-1"}`,
		ruleRecord("2026-10-01T10:00:02Z", "humanizer-pr", "allow", "skill-load", "sess-1", catalogRule, "humanizer"),
		ruleRecord("2026-10-01T10:00:03Z", "humanizer-pr", "allow", "skill-load", "sess-2", catalogRule, "humanizer"),
		ruleRecord("2026-10-01T10:00:04Z", "my-rule", "allow", "skill-load", "sess-2", userRule, ""), // pre-skill-field record
		ruleRecord("2026-10-01T10:00:05Z", "gone", "deny", "", "sess-2", gone, ""),                   // skill unknowable: dropped
		ruleRecord("2026-10-01T10:00:06Z", "s3", "allow", "digest-delivered", "sess-2", gone, "aws-s3"),
		`{"v":2,"ts":"2026-10-01T10:00:07Z","event":"turn_end","session":"sess-2"}`,
		`{"v":2,"ts":"2026-10-01T10:00:08Z","event":"tool_result","tool":"Bash","session":"sess-2"}`,
		actionLine("2026-10-01T10:00:08Z", `"tool":"Bash","action":"git commit","command":"git commit -m 'x'"`),
		actionLine("2026-10-01T10:00:09Z", `"tool":"Edit","action":"edit migrations/**","file":"migrations/0001.sql"`),
		actionLine("2026-10-01T10:00:09Z", `"tool":"Read","action":"read","file":`+jsonString(filepath.Join(home, "stray.txt"))), // absolute: dropped
		actionLine("2026-10-01T10:00:09Z", `"tool":"mcp__claude_ai_Gmail__create_draft","action":"gmail create-draft","mcp":{"server":"claude_ai_Gmail","tool":"create_draft","class":"send"}`),
		readRule, // a Read rule: its target is a path, never sent as command
		ruleRecord("2026-10-01T10:00:11Z", "git--commit", "deny", "", "sess-3", portalRule, "git"),
		`not json`,
	)

	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync exit %d: %q", code, out)
	}
	if len(srv.bodies) == 0 || srv.auths[0] != "Bearer tok-abc" {
		t.Fatalf("want a request with the bearer token, got %d %v", len(srv.bodies), srv.auths)
	}
	body := srv.bodies[0]
	for _, leak := range []string{"sess-", home, strings.Trim(jsonString(home), `"`), `"target"`, `"session"`, `"source"`, `"agent"`, `"binding"`} {
		if strings.Contains(body, leak) {
			t.Errorf("payload leaks %q: %s", leak, body)
		}
	}
	// A user's own rule shows in the inventory, but its regex never rides on its records.
	if records, _, _ := strings.Cut(body, `"inventory"`); strings.Contains(records, "private-regex") {
		t.Errorf("a user rule's matcher was uploaded with its records: %s", records)
	}
	bash := `"command":"gh pr create --body 'SECRET-TEXT'","tool":"Bash"`
	// The log's first record goes up 2 s late, at the start of its file's positions (see syncPositions).
	want := []string{
		`{"kind":"rule","ts":"2026-10-01T10:00:02Z","seq":1,"event":"pre-tool","skill":"humanizer","matcher":"tool=Bash command_regex=\\bgh\\s+pr\\s+create\\b",` + bash + `,"verdict":"deny","already_loaded":false}`,
		`{"kind":"rule","ts":"2026-10-01T10:00:02Z","seq":2,"event":"pre-tool","skill":"humanizer","matcher":"tool=Bash command_regex=\\bgh\\s+pr\\s+create\\b",` + bash + `,"verdict":"allow","already_loaded":false,"satisfied_by":"skill-load"}`,
		`{"kind":"rule","ts":"2026-10-01T10:00:03Z","seq":1,"event":"pre-tool","skill":"humanizer","matcher":"tool=Bash command_regex=\\bgh\\s+pr\\s+create\\b",` + bash + `,"verdict":"allow","already_loaded":true,"satisfied_by":"skill-load"}`,
		`{"kind":"rule","ts":"2026-10-01T10:00:04Z","seq":1,"event":"pre-tool","skill":"tdd",` + bash + `,"verdict":"allow","already_loaded":true,"satisfied_by":"skill-load"}`,
		`{"kind":"rule","ts":"2026-10-01T10:00:06Z","seq":1,"event":"pre-tool","skill":"aws-s3",` + bash + `,"verdict":"allow","already_loaded":false,"satisfied_by":"digest-delivered"}`,
		`{"kind":"action","ts":"2026-10-01T10:00:08Z","seq":1,"tool":"Bash","action":"git commit","command":"git commit -m 'x'"}`,
		`{"kind":"action","ts":"2026-10-01T10:00:09Z","seq":1,"tool":"Edit","action":"edit migrations/**","file":"migrations/0001.sql"}`,
		`{"kind":"action","ts":"2026-10-01T10:00:09Z","seq":2,"tool":"Read","action":"read"}`,
		`{"kind":"action","ts":"2026-10-01T10:00:09Z","seq":3,"tool":"mcp__claude_ai_Gmail__create_draft","action":"gmail create-draft","mcp":{"server":"claude_ai_Gmail","tool":"create_draft","class":"send"}}`,
		`{"kind":"rule","ts":"2026-10-01T10:00:10Z","seq":1,"event":"pre-tool","skill":"tdd","tool":"Read","verdict":"deny","already_loaded":false}`,
		`{"kind":"rule","ts":"2026-10-01T10:00:11Z","seq":1,"event":"pre-tool","skill":"git","action_label":"Make a commit","matcher":"tool=Bash command_regex=git commit",` + bash + `,"verdict":"deny","already_loaded":false}`,
	}
	got := decodeSync(t, body)
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d: %s", len(got), len(want), body)
	}
	for i, w := range want {
		var wm map[string]any
		if err := json.Unmarshal([]byte(w), &wm); err != nil {
			t.Fatalf("want %d: %v", i, err)
		}
		gb, _ := json.Marshal(got[i])
		wb, _ := json.Marshal(wm)
		if string(gb) != string(wb) {
			t.Errorf("record %d:\n got %s\nwant %s", i, gb, wb)
		}
	}
	var envelope struct {
		Applied   *string `json:"applied_config_hash"`
		Inventory struct {
			Skills []string
			Rules  []inventoryRule
		}
	}
	json.Unmarshal([]byte(body), &envelope)
	if envelope.Applied != nil {
		t.Errorf("applied_config_hash before any apply = %q, want null", *envelope.Applied)
	}
	rules := fmt.Sprint(envelope.Inventory.Rules)
	if !strings.Contains(rules, "{git--commit git [Make a commit]}") || !strings.Contains(rules, "{humanizer-pr humanizer [gh pr create]}") {
		t.Errorf("inventory rules: %s", rules)
	}
}

// sentRecords lists the skill (rule records) of each /sync request that carried records.
func sentRecords(t *testing.T, bodies []string) [][]string {
	var sent [][]string
	for _, b := range bodies {
		var names []string
		for _, r := range decodeSync(t, b) {
			names = append(names, r["skill"].(string))
		}
		if len(names) > 0 {
			sent = append(sent, names)
		}
	}
	return sent
}

func TestSyncUploadsEachRecordOnce(t *testing.T) {
	home, srv := syncEnv(t)
	log := filepath.Join(home, "audit.log")
	rec := func(ts, name string) string { return ruleRecord(ts, name, "deny", "", "s", "", name) }
	appendLines(t, log, rec("2026-10-01T10:00:00Z", "a"), rec("2026-10-01T10:00:00Z", "b"))
	if code, _ := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatal("first sync failed")
	}
	// c shares a's and b's second: the cursor must count, not just compare timestamps.
	appendLines(t, log, rec("2026-10-01T10:00:00Z", "c"), rec("2026-10-01T10:00:01Z", "d"))
	if code, _ := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatal("second sync failed")
	}
	code, out := captureStdout(t, func() int { return Sync(nil) })
	if code != 0 || !strings.Contains(out, "Nothing new to upload.") {
		t.Errorf("third sync: exit %d %q", code, out)
	}
	// Rotation: audit.log becomes audit.log.1; only the new file's record is new.
	os.Rename(log, log+".1")
	appendLines(t, log, rec("2026-10-01T10:00:02Z", "e"))
	if code, _ := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatal("sync after rotation failed")
	}

	// Every sync posts (an empty one carries the inventory); only record-carrying ones count here.
	if sent := sentRecords(t, srv.bodies); fmt.Sprint(sent) != "[[a b] [c d] [e]]" {
		t.Errorf("requests carried %v, want [[a b] [c d] [e]]", sent)
	}
}

// A batch whose answer never came goes up again with the same ts and seq on each record, so the portal, which may have
// stored it already, can store it once.
func TestSyncResendsAFailedBatchWithTheSamePositions(t *testing.T) {
	home, srv := syncEnv(t, http.StatusBadGateway)
	rec := func(ts, name string) string { return ruleRecord(ts, name, "deny", "", "s", "", name) }
	appendLines(t, filepath.Join(home, "audit.log"), rec("2026-10-01T09:00:00Z", "first"),
		rec("2026-10-01T10:00:00Z", "a"), rec("2026-10-01T10:00:00Z", "b"), rec("2026-10-01T10:00:01Z", "c"))
	if code, _ := capture(t, &os.Stderr, func() int { return Sync(nil) }); code == 0 {
		t.Fatal("a 502 must fail the sync")
	}
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("second sync: exit %d %q", code, out)
	}
	positions := func(body string) string {
		var p []string
		for _, r := range decodeSync(t, body) {
			p = append(p, fmt.Sprintf("%s#%v", r["ts"], r["seq"]))
		}
		return strings.Join(p, " ")
	}
	want := "2026-10-01T09:00:02Z#1 2026-10-01T10:00:00Z#1 2026-10-01T10:00:00Z#2 2026-10-01T10:00:01Z#1"
	for i, b := range srv.bodies[:2] {
		if got := positions(b); got != want {
			t.Errorf("request %d carried %s, want %s", i, got, want)
		}
	}
}

// Parallel hooks can log a second out of order. A record logged after a later one goes up with that one's ts, so
// positions only grow in log order: nothing is sent twice, and a straggler appended after a sync still goes up.
func TestSyncKeepsRecordsLoggedOutOfOrder(t *testing.T) {
	home, srv := syncEnv(t)
	log := filepath.Join(home, "audit.log")
	rec := func(ts, name string) string { return ruleRecord(ts, name, "deny", "", "s", "", name) }
	appendLines(t, log, rec("2026-10-01T09:00:00Z", "first"), rec("2026-10-01T10:00:01Z", "late"), rec("2026-10-01T10:00:00Z", "early"))
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync: exit %d %q", code, out)
	}
	appendLines(t, log, rec("2026-10-01T10:00:00Z", "straggler"))
	for range 2 {
		if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
			t.Fatalf("sync: exit %d %q", code, out)
		}
	}
	var got []string
	for _, b := range srv.bodies {
		for _, r := range decodeSync(t, b) {
			got = append(got, fmt.Sprintf("%s@%s#%v", r["skill"], r["ts"], r["seq"]))
		}
	}
	want := "[first@2026-10-01T09:00:02Z#1 late@2026-10-01T10:00:01Z#1 early@2026-10-01T10:00:01Z#2 straggler@2026-10-01T10:00:01Z#3]"
	if fmt.Sprint(got) != want {
		t.Errorf("uploaded %v, want %s", got, want)
	}
}

// A record keeps its position when the log rotates and the file before its own is gone: a sync that could not run
// while a whole log filled (logged out, offline) still sends every record its last round had not. A file from an older
// paws, with no log_start, starts 2 s past its first record.
func TestSyncKeepsPositionsWhenTheOldLogRotatesAway(t *testing.T) {
	home, srv := syncEnv(t)
	log := filepath.Join(home, "audit.log")
	rec := func(ts, name string) string { return ruleRecord(ts, name, "deny", "", "s", "", name) }
	appendLines(t, log, rec("2026-10-01T09:00:00Z", "a1"), rec("2026-10-01T10:00:01Z", "a2"))
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync: exit %d %q", code, out)
	}
	// The log rotates. b0's hook took its ts 5 s before it appended, b1's before a2's hook appended; the hook that
	// opened the new file wrote when it began (log_start). Nothing syncs while the new log fills.
	os.Rename(log, log+".1")
	b0 := strings.Replace(rec("2026-10-01T09:59:56Z", "b0"), "{", `{"log_start":"2026-10-01T10:00:01.5Z",`, 1)
	appendLines(t, log, b0, rec("2026-10-01T10:00:00Z", "b1"), rec("2026-10-01T10:00:01Z", "b2"), rec("2026-10-01T10:00:05Z", "b3"))
	before := pendingSync([]string{log + ".1", log}, syncCursor{})
	// It rotates again: the file with a1 and a2 is gone.
	os.Rename(log, log+".1")
	appendLines(t, log, rec("2026-10-01T11:00:00Z", "c1"))
	after := pendingSync([]string{log + ".1", log}, syncCursor{})
	positions := func(recs []pendingRecord) (p []syncCursor) {
		for _, r := range recs {
			p = append(p, r.after)
		}
		return p
	}
	if b, a := positions(before[2:]), positions(after[:4]); fmt.Sprint(b) != fmt.Sprint(a) {
		t.Errorf("b0-b3 moved when the old log went: %v, then %v", b, a)
	}
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync: exit %d %q", code, out)
	}
	var got []string
	for _, b := range srv.bodies {
		for _, r := range decodeSync(t, b) {
			got = append(got, r["skill"].(string))
		}
	}
	if want := "[a1 a2 b0 b1 b2 b3 c1]"; fmt.Sprint(got) != want {
		t.Errorf("uploaded %v, want %s", got, want)
	}
}

// A cursor an older paws saved holds its last record's own ts and count. The first sync after the upgrade takes it as
// that record's position now, so the records it uploaded are not sent again, and the cursor it saves is a position.
func TestSyncTakesTheCursorAnOlderPawsSaved(t *testing.T) {
	home, srv := syncEnv(t)
	rec := func(ts, name string) string { return ruleRecord(ts, name, "deny", "", "s", "", name) }
	appendLines(t, filepath.Join(home, "audit.log"),
		rec("2026-10-01T10:00:00Z", "a"), rec("2026-10-01T10:00:00Z", "b"), rec("2026-10-01T10:00:01Z", "c"))
	writePrivate(filepath.Join(home, "sync-state.json"), syncCursor{TS: "2026-10-01T10:00:00Z", N: 2}) // a and b went up
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync: exit %d %q", code, out)
	}
	var got []string
	for _, b := range srv.bodies {
		for _, r := range decodeSync(t, b) {
			got = append(got, r["skill"].(string))
		}
	}
	if fmt.Sprint(got) != "[c]" {
		t.Errorf("uploaded %v, want [c]", got)
	}
	if cur, _ := loadSyncCursor(filepath.Join(home, "sync-state.json")); cur != (syncCursor{TS: "2026-10-01T10:00:02Z", N: 3, V: 2}) {
		t.Errorf("saved %+v, want c's position", cur)
	}
}

func TestSyncBatchesAndResumesAfterRevokedLogin(t *testing.T) {
	home, srv := syncEnv(t, http.StatusOK, http.StatusUnauthorized)
	var lines []string
	for i := range 2500 {
		lines = append(lines, ruleRecord(fmt.Sprintf("2026-10-01T10:%02d:%02dZ", i/60%60, i%60), fmt.Sprintf("r%04d", i), "deny", "", "s", "", fmt.Sprintf("r%04d", i)))
	}
	appendLines(t, filepath.Join(home, "audit.log"), lines...)

	code, errOut := capture(t, &os.Stderr, func() int { return Sync(nil) })
	if code != 1 || !strings.Contains(errOut, "Your login was revoked and its portal rules were removed. Run `") {
		t.Fatalf("401 must stop the sync: exit %d, stderr %q", code, errOut)
	}
	if len(srv.bodies) != 2 {
		t.Fatalf("sync must stop at the 401, sent %d requests", len(srv.bodies))
	}
	// The 401 logged this machine out; log in again and the upload resumes at the cursor.
	if err := writePrivate(filepath.Join(home, "credentials.json"), credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-new"}); err != nil {
		t.Fatal(err)
	}
	if code, _ := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatal("sync after re-login failed")
	}

	sizes := []int{}
	seen := map[string]bool{}
	for i, b := range srv.bodies {
		recs := decodeSync(t, b)
		if len(recs) == 0 {
			continue // the post-apply report
		}
		sizes = append(sizes, len(recs))
		if i == 1 {
			continue // rejected with 401: not counted as sent
		}
		for _, r := range recs {
			name := r["skill"].(string)
			if seen[name] {
				t.Errorf("%s uploaded twice", name)
			}
			seen[name] = true
		}
	}
	if fmt.Sprint(sizes) != "[1000 1000 1000 500]" || len(seen) != 2500 {
		t.Errorf("batch sizes %v, %d distinct records; want [1000 1000 1000 500] and 2500", sizes, len(seen))
	}
}

func TestSyncDryRunSendsNothing(t *testing.T) {
	home, srv := syncEnv(t)
	var lines []string
	for i := range 25 {
		lines = append(lines, ruleRecord(fmt.Sprintf("2026-10-01T10:00:%02dZ", i), fmt.Sprintf("r%02d", i), "deny", "", "s", "", fmt.Sprintf("r%02d", i)))
	}
	appendLines(t, filepath.Join(home, "audit.log"), lines...)

	code, out := captureStdout(t, func() int { return Sync([]string{"--dry-run"}) })
	if code != 0 {
		t.Fatalf("dry-run exit %d", code)
	}
	if len(srv.bodies) != 0 {
		t.Errorf("dry-run sent %d requests", len(srv.bodies))
	}
	if recs := decodeSync(t, out); len(recs) != 20 || recs[0]["skill"] != "r00" {
		t.Errorf("dry-run should print the first 20 records, got %d: %s", len(recs), out)
	}
	if _, err := os.Stat(filepath.Join(home, "sync-state.json")); !os.IsNotExist(err) {
		t.Error("dry-run must not move the cursor")
	}
	// The real sync afterwards still sends all 25.
	captureStdout(t, func() int { return Sync(nil) })
	if sent := sentRecords(t, srv.bodies); len(sent) != 1 || len(sent[0]) != 25 {
		t.Errorf("sync after dry-run sent %v", srv.bodies)
	}
}

func TestSyncRequiresLogin(t *testing.T) {
	srv := &fakePortal{t: t}
	home := portalEnv(t, srv)
	appendLines(t, filepath.Join(home, "audit.log"), ruleRecord("2026-10-01T10:00:00Z", "a", "deny", "", "s", "", "k"))

	code, errOut := capture(t, &os.Stderr, func() int { return Sync(nil) })
	if code != 1 || !strings.Contains(errOut, "paws login` first.") || len(srv.bodies) != 0 {
		t.Errorf("not logged in: exit %d, stderr %q, %d requests", code, errOut, len(srv.bodies))
	}
}

// An upload that finishes after the login changed doesn't move sync's cursor, and stops.
func TestUploadKeepsTheCursorWhenTheLoginChanged(t *testing.T) {
	home, srv := syncEnv(t)
	appendLines(t, filepath.Join(home, "audit.log"), ruleRecord("2026-10-01T10:00:00Z", "r", "deny", "", "s", "", "r"))
	srv.before = map[string]func(){"POST /paws/v1/sync": func() {
		writePrivate(filepath.Join(home, "credentials.json"), credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-carol"})
	}}
	var errOut string
	code, _ := captureStdout(t, func() int {
		var code int
		code, errOut = capture(t, &os.Stderr, func() int { return Sync(nil) })
		return code
	})
	if code != 1 || !strings.Contains(errOut, "the login on this laptop changed while this ran") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(home, "sync-state.json")); !os.IsNotExist(err) {
		t.Errorf("the cursor moved for a login that left: %v", err)
	}
}

// A round that checked its login before a switch uploads nothing once the laptop belongs to another login: the
// records stay pending, and the next sync (the new login's) sends them.
func TestUploadSendsNothingAfterTheLoginChanged(t *testing.T) {
	home, srv := syncEnv(t)
	appendLines(t, filepath.Join(home, "audit.log"), ruleRecord("2026-10-01T10:00:00Z", "r", "deny", "", "s", "", "r"))
	creds, _ := loadCredentials()
	recs, err := pendingRecords()
	if err != nil || len(recs) != 1 {
		t.Fatalf("pending %v %v", recs, err)
	}
	// The switch lands after the round read its records, before its upload.
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: creds.API, Token: "tok-new"})
	if _, err := uploadRecords(creds, "", t.TempDir(), recs, true); !errors.Is(err, errLoginChanged) {
		t.Errorf("err %v, want errLoginChanged", err)
	}
	if srv.count("POST /paws/v1/sync") != 0 {
		t.Errorf("uploaded with the old token: %v", srv.requests)
	}
	captureStdout(t, func() int { return Sync(nil) }) // the new login's sync
	if sent := sentRecords(t, srv.bodies); len(sent) != 1 || len(sent[0]) != 1 || srv.auths[0] != "Bearer tok-new" {
		t.Errorf("the record must go out once, with the new login: %v %v", sent, srv.auths)
	}
}

// A manual sync while a hook's detached round is uploading waits for the round, then reads the cursor it moved:
// every record goes up once.
func TestSyncWaitsForAHookRoundInProgress(t *testing.T) {
	home, srv := syncEnv(t)
	rec := func(ts, name string) string { return ruleRecord(ts, name, "deny", "", "s", "", name) }
	appendLines(t, filepath.Join(home, "audit.log"), rec("2026-10-01T10:00:00Z", "a"), rec("2026-10-01T10:00:01Z", "b"))
	inFlight, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	srv.before = map[string]func(){"POST /paws/v1/sync": func() {
		once.Do(func() { close(inFlight); <-release }) // the hook round's upload, held open
	}}
	cwd := t.TempDir()
	// Stdout is redirected once, around both: a capture inside a goroutine would swap os.Stdout under the other.
	captureStdout(t, func() int {
		// The hook round, as the detached process runs it: hold the round lock, upload what's pending, let go. (Its
		// shorter portal client isn't swapped in: in one test process that swap would race this sync's requests.)
		unlock, ok := lockSyncRound()
		if !ok {
			t.Fatal("couldn't take the round lock")
		}
		creds, _ := loadCredentials()
		hook := make(chan struct{})
		go func() {
			defer close(hook)
			defer unlock()
			recs, _ := pendingRecords()
			uploadRecords(creds, "", cwd, recs, true)
		}()
		<-inFlight
		done := make(chan int)
		go func() { done <- Sync(nil) }()
		select {
		case <-done:
			t.Error("sync finished while the hook round held the lock")
		case <-time.After(300 * time.Millisecond):
		}
		close(release)
		<-hook
		if code := <-done; code != 0 {
			t.Errorf("sync exit %d", code)
		}
		return 0
	})
	if sent := sentRecords(t, srv.bodies); fmt.Sprint(sent) != "[[a b]]" {
		t.Errorf("requests carried %v, want each record once: [[a b]]", sent)
	}
}

// A round that holds the lock longer than paws sync waits: sync gives up with a message and sends nothing.
func TestSyncGivesUpOnARoundThatKeepsTheLock(t *testing.T) {
	_, srv := syncEnv(t)
	old := syncWait
	syncWait = 200 * time.Millisecond
	t.Cleanup(func() { syncWait = old })
	unlock, ok := lockSyncRound()
	if !ok {
		t.Fatal("couldn't take the round lock")
	}
	defer unlock()
	code, errOut := capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return Sync(nil) }); return c })
	if code != 1 || !strings.Contains(errOut, "another paws sync is still running") || srv.count("POST /paws/v1/sync") != 0 {
		t.Errorf("exit %d, stderr %q, requests %v", code, errOut, srv.requests)
	}
}

// A deny early in a new log file goes up a second past its own ts (its position). Its outcome's blocked_at moves with
// it, so the portal, which pairs the two by the second, still finds the deny.
func TestSyncMovesBlockedAtWithItsDeny(t *testing.T) {
	home, srv := syncEnv(t)
	deny := strings.Replace(ruleRecord("2026-10-01T10:00:00Z", "rm-gate", "deny", "", "s", "", "coreutils"), "{",
		`{"log_start":"2026-10-01T10:00:00.4Z",`, 1)
	outcome := `{"v":2,"ts":"2026-10-01T10:00:09Z","event":"outcome","rule":"rm-gate","outcome":"fixed","session":"s","skill":"coreutils","tool":"Bash","blocked_at":"2026-10-01T10:00:00Z"}`
	appendLines(t, filepath.Join(home, "audit.log"), deny, outcome)
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatalf("sync: exit %d %q", code, out)
	}
	var denyTS, blockedAt any
	for _, b := range srv.bodies {
		for _, r := range decodeSync(t, b) {
			if r["kind"] == "outcome" {
				blockedAt = r["blocked_at"]
			} else {
				denyTS = r["ts"]
			}
		}
	}
	if denyTS != "2026-10-01T10:00:01Z" || blockedAt != denyTS {
		t.Errorf("deny went up at %v, its outcome's blocked_at %v: want both 2026-10-01T10:00:01Z", denyTS, blockedAt)
	}
}
