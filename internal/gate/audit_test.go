package gate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/websentry-ai/paws/internal/rule"
)

func TestLogAuditWritesJSONL(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	r := mustRule(t, skillRule("audited"))
	logAudit(Event{Agent: "claude-code", Tool: "Bash", Target: "ls"}, r, outcome{verdict: Allow, fired: true})

	data, err := os.ReadFile(filepath.Join(home, ".paws", "audit.log"))
	if err != nil {
		t.Fatalf("expected an audit log: %v", err)
	}
	line := strings.TrimSpace(string(data))
	if !strings.Contains(line, `"rule":"audited"`) || !strings.Contains(line, `"verdict":"allow"`) || !strings.Contains(line, `"skill":"s"`) {
		t.Errorf("audit record missing expected fields: %s", line)
	}
}

func TestLogAuditDryRunWritesNothing(t *testing.T) {
	dryRun(t)
	home := t.TempDir()
	setHome(t, home)

	r := mustRule(t, skillRule("audited"))
	logAudit(Event{}, r, outcome{verdict: Allow, fired: true})

	if _, err := os.Stat(filepath.Join(home, ".paws", "audit.log")); !os.IsNotExist(err) {
		t.Error("DryRun must not write the audit log")
	}
}

func TestDecideLogsADeny(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	r := mustRule(t, skillRule("a"))
	ev := Event{Kind: rule.KindTool, Tool: "Bash", Target: "ls", Agent: "claude-code"}
	if d := Decide(ev, []*rule.Rule{r}); d.Verdict != Deny {
		t.Fatalf("an unloaded skill must deny, got %+v", d)
	}
	data, err := os.ReadFile(filepath.Join(home, ".paws", "audit.log"))
	if err != nil || !strings.Contains(string(data), `"verdict":"deny"`) || !strings.Contains(string(data), `"action":"require-skill"`) {
		t.Errorf("the deny should be in the audit log: %s %v", data, err)
	}
}

func TestLogAuditHonorsPawsHome(t *testing.T) {
	setHome(t, t.TempDir())
	custom := filepath.Join(t.TempDir(), "paws-home")
	t.Setenv("PAWS_HOME", custom)

	r := mustRule(t, skillRule("audited"))
	logAudit(Event{Agent: "claude-code", Tool: "Bash", Target: "ls"}, r, outcome{verdict: Allow, fired: true})

	if _, err := os.Stat(filepath.Join(custom, "audit.log")); err != nil {
		t.Errorf("expected audit log under $PAWS_HOME: %v", err)
	}
}

func TestAuditMarksContextAdded(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	r := mustRule(t, "---\nname: s\nevent: session-start\naction:\n  type: require-skill\n  skill: k\n---\n")
	Decide(Event{Kind: rule.KindSession, Target: "startup"}, []*rule.Rule{r})
	data, _ := os.ReadFile(filepath.Join(home, ".paws", "audit.log"))
	if !strings.Contains(string(data), `"context_added":true`) {
		t.Errorf("session-start require-skill should audit context_added, got %s", data)
	}
}

func TestLogTelemetryIsCountOnly(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	LogTelemetry("tool_result", Event{Agent: "claude-code", Session: "s1", Target: "rm -rf /secret"}, map[string]any{"tool": "Bash"})
	data, _ := os.ReadFile(filepath.Join(home, ".paws", "audit.log"))
	line := string(data)
	if !strings.Contains(line, `"event":"tool_result"`) || !strings.Contains(line, `"tool":"Bash"`) || !strings.Contains(line, `"v":2`) {
		t.Errorf("telemetry record missing fields: %s", line)
	}
	if strings.Contains(line, "secret") {
		t.Errorf("telemetry must not carry command text: %s", line)
	}
}

// A paws that holds the rotation lock rotates alone: another process past the size limit leaves the log for it, so
// it can't rename the fresh log over audit.log.1. Once the holder lets go, the next call rotates.
func TestAuditRotationLock(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	old := maxAuditBytes
	maxAuditBytes = 100
	defer func() { maxAuditBytes = old }()
	log := filepath.Join(home, ".paws", "audit.log")
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, ok := rotateLock(log) // another paws, mid-rotation
	if !ok {
		t.Fatal("could not take the rotation lock")
	}
	if _, ok := rotateLock(log); ok {
		t.Fatal("a second holder took the rotation lock")
	}
	for i := 0; i < 5; i++ {
		LogTelemetry("turn_end", Event{Session: "s"}, nil)
	}
	if _, err := os.Stat(log + ".1"); err == nil {
		t.Fatal("rotated while another paws held the rotation lock")
	}
	unlock()
	LogTelemetry("turn_end", Event{Session: "s"}, nil)
	if _, err := os.Stat(log + ".1"); err != nil {
		t.Fatalf("the log should rotate once the lock is free: %v", err)
	}
}

func TestAuditRotates(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	old := maxAuditBytes
	maxAuditBytes = 100
	defer func() { maxAuditBytes = old }()
	for i := 0; i < 5; i++ {
		LogTelemetry("turn_end", Event{Session: "s"}, nil)
	}
	log := filepath.Join(home, ".paws", "audit.log")
	if _, err := os.Stat(log + ".1"); err != nil {
		t.Fatalf("expected a rotated audit.log.1: %v", err)
	}
	if st, _ := os.Stat(log); st.Size() > 200 {
		t.Errorf("current log should have restarted small, is %d bytes", st.Size())
	}
}

// Each log file's first record says when the file began, later than every record of the file before it: sync starts
// the file's positions past it, so they stay the same once that file rotates away.
func TestAuditMarksWhenEachFileBegan(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	log := filepath.Join(home, ".paws", "audit.log")
	starts := func(path string) []string {
		data, _ := os.ReadFile(path)
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var r struct {
				LogStart string `json:"log_start"`
			}
			json.Unmarshal([]byte(line), &r)
			out = append(out, r.LogStart)
		}
		return out
	}
	LogTelemetry("turn_end", Event{Session: "s"}, nil)
	LogTelemetry("turn_end", Event{Session: "s"}, nil)
	first := starts(log)
	if len(first) != 2 || first[0] == "" || first[1] != "" {
		t.Fatalf("log_start on the first record only, got %q", first)
	}
	old := maxAuditBytes
	maxAuditBytes = 10
	defer func() { maxAuditBytes = old }()
	LogTelemetry("turn_end", Event{Session: "s"}, nil)
	if got := starts(log + ".1"); len(got) != 2 || got[0] != first[0] {
		t.Fatalf("the rotated file keeps its own start, got %q", got)
	}
	next := starts(log)
	began := mustTime(t, first[0])
	if len(next) != 1 || next[0] == "" || !mustTime(t, next[0]).After(began) {
		t.Errorf("the new file's first record starts it after the old one: %q after %q", next, first[0])
	}
}

// Files that rotate within one second still start their sync positions in order: a new file's log_start is never
// earlier than where the file before starts its positions.
func TestAuditFilesBegunInOneSecondStartInOrder(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	log := filepath.Join(home, ".paws", "audit.log")
	old := maxAuditBytes
	maxAuditBytes = 10
	defer func() { maxAuditBytes = old }()
	from := func(path string) time.Time {
		data, _ := os.ReadFile(path)
		var r struct {
			TS       string `json:"ts"`
			LogStart string `json:"log_start"`
		}
		json.Unmarshal([]byte(strings.SplitN(string(data), "\n", 2)[0]), &r)
		f, ok := PositionsFrom(r.LogStart, r.TS)
		if !ok {
			t.Fatalf("%s: no log_start or ts in %q", path, data)
		}
		return f
	}
	LogTelemetry("turn_end", Event{Session: "s"}, nil)
	for range 3 {
		before := from(log)
		LogTelemetry("turn_end", Event{Session: "s"}, nil) // rotates: the file just begun becomes audit.log.1
		if after := from(log); !after.After(before) {
			t.Fatalf("the new file's positions start at %v, not after the old file's %v", after, before)
		}
	}
}

// After the clock went back, the file before holds a ts later than now: a new file's log_start is no earlier, so its
// positions still start after every one of that file's.
func TestAuditNewFileStartsAfterAClockSetBack(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	log := filepath.Join(home, ".paws", "audit.log")
	os.MkdirAll(filepath.Dir(log), 0o700)
	ahead := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	os.WriteFile(log+".1", []byte(fmt.Sprintf("{\"ts\":%q,\"log_start\":%q}\n{\"ts\":%q}\n{\"ts\":%q}\n",
		time.Now().UTC().Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339Nano),
		ahead.Format(time.RFC3339), time.Now().UTC().Format(time.RFC3339))), 0o600)
	LogTelemetry("turn_end", Event{Session: "s"}, nil)
	data, _ := os.ReadFile(log)
	var r struct {
		LogStart string `json:"log_start"`
	}
	json.Unmarshal(data, &r)
	if from, ok := PositionsFrom(r.LogStart, ""); !ok || !from.After(ahead) {
		t.Errorf("the new file's positions start at %v, not after the old file's latest ts %v", from, ahead)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestAuditCapsTarget(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	r := mustRule(t, skillRule("a"))
	logAudit(Event{Tool: "Bash", Target: strings.Repeat("x", 10000)}, r, outcome{verdict: Allow, fired: true})
	data, _ := os.ReadFile(filepath.Join(home, ".paws", "audit.log"))
	if len(data) > maxTarget+500 || !strings.Contains(string(data), "[truncated]") {
		t.Errorf("target should be capped, record is %d bytes", len(data))
	}
}

func TestRotationSkipsWhenAnotherProcessRotated(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	old := maxAuditBytes
	maxAuditBytes = 10
	defer func() { maxAuditBytes = old }()
	log := filepath.Join(home, ".paws", "audit.log")
	mustWrite(t, log+".1", "precious rotated history\n")
	// A small fresh log (another process just rotated) must not be rotated over the history.
	LogTelemetry("turn_end", Event{Session: "s"}, nil)
	if got, _ := os.ReadFile(log + ".1"); string(got) != "precious rotated history\n" {
		t.Errorf("audit.log.1 was clobbered: %q", got)
	}
}

// An action record keeps a hash of the call's full input, so paws scan can tell two calls apart without the input.
func TestActionRecordHasTargetHash(t *testing.T) {
	t.Setenv("PAWS_HOME", t.TempDir())
	LogAction(Event{Agent: "claude-code", Tool: "mcp__notion__create_pages", Target: `{"title":"x"}`, Session: "s"})
	data, err := os.ReadFile(AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"target_hash":"`+TargetHash(`{"title":"x"}`)+`"`) || strings.Contains(string(data), `"title"`) {
		t.Errorf("record %s: want the input's hash and not the input", data)
	}
}
