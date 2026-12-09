package gate

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/websentry-ai/paws/internal/filelock"
	"github.com/websentry-ai/paws/internal/rule"
)

// DryRun suppresses side effects (audit writes) for `paws explain`.
var DryRun bool

func auditPath() string {
	dir := UserDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "audit.log")
}

// logAudit appends a JSONL record of a fired rule. Best-effort, never blocks.
func logAudit(ev Event, r *rule.Rule, oc outcome) {
	if DryRun {
		return
	}
	path := auditPath()
	if path == "" {
		return
	}
	now := time.Now().UTC()
	rec := map[string]any{
		"ts": now.Format(time.RFC3339),
		// The same moment to the nanosecond, kept locally (sync uploads ts): grading tells a deny at the very start
		// of a turn from one at the end of the turn before it, in the same second.
		"at":      now.Format(time.RFC3339Nano),
		"agent":   ev.Agent,
		"event":   r.Event,
		"tool":    ev.Tool,
		"target":  capTarget(redact(ev.Target)),
		"rule":    r.Name,
		"action":  r.Action.Type,
		"verdict": verdictName(oc.verdict),
		"source":  r.SourcePath,
		"session": ev.Session,
	}
	if r.Action.Type == rule.ActionRequireSkill {
		rec["skill"] = r.Action.Skill // the bound skill, so `paws sync` needn't re-read the rule file
	}
	if oc.satisfiedBy != "" {
		rec["satisfied_by"] = oc.satisfiedBy
	}
	if oc.digestErr != "" {
		rec["digest_error"] = oc.digestErr
	}
	if oc.context != "" {
		rec["context_added"] = true // session-start require-skill: allowed, but the agent got text
	}
	if ev.AgentID != "" {
		rec["agent_id"] = ev.AgentID
	}
	if ev.AgentType != "" {
		rec["agent_type"] = ev.AgentType
	}
	Stamp(rec, ev)
	appendAudit(path, rec)
}

// Stamp adds the harness and the model the call ran on, when known. agent stays beside harness for older readers.
func Stamp(rec map[string]any, ev Event) {
	if ev.Agent != "" {
		rec["harness"] = ev.Agent
	}
	if m := ev.session().Model(); m != "" {
		rec["model"] = m
	}
}

// maxTarget bounds the matched text kept per record; a heredoc can be megabytes. Above maxCommand, so an uploaded
// command can reach its full 4 KB.
const maxTarget = 8192

func capTarget(s string) string {
	if len(s) <= maxTarget {
		return s
	}
	return cutUTF8(s, maxTarget) + "…[truncated]"
}

// AuditSchema versions the record shape: v2 adds turn_end, tool_result and skill_invoked.
const AuditSchema = 2

// maxAuditBytes rotates the log: past it, audit.log becomes audit.log.1 (replacing the old one).
var maxAuditBytes int64 = 50 << 20

// LogTelemetry appends a count-only record (turn_end, tool_result, skill_invoked). It never
// carries command, prompt or file text. Best-effort, never blocks.
func LogTelemetry(event string, ev Event, fields map[string]any) {
	if DryRun {
		return
	}
	path := auditPath()
	if path == "" {
		return
	}
	rec := map[string]any{"ts": time.Now().UTC().Format(time.RFC3339), "agent": ev.Agent, "event": event, "session": ev.Session}
	if ev.AgentID != "" {
		rec["agent_id"] = ev.AgentID
	}
	for k, v := range fields {
		rec[k] = v
	}
	Stamp(rec, ev)
	appendAudit(path, rec)
}

func appendAudit(path string, rec map[string]any) {
	rec["v"] = AuditSchema
	// 0600/0700: the log holds raw matched command/prompt text, which can carry secrets.
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	if st, err := f.Stat(); err == nil && st.Size() > maxAuditBytes {
		// Parallel tool calls run several paws at once. One at a time, under a lock, rotates, and only while
		// its file is still the one at path; the others see a new file (or none) and just reopen, so a second
		// rename can never clobber audit.log.1 with the fresh log. The file is closed first: Windows won't
		// rename a file this process still has open, and the log would grow forever.
		f.Close()
		if unlock, ok := rotateLock(path); ok {
			if cur, err := os.Stat(path); err == nil && os.SameFile(st, cur) {
				os.Rename(path, path+".1")
			}
			unlock()
		}
		if f, err = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err != nil {
			return
		}
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() == 0 {
		rec["log_start"] = newLogStart(path + ".1").Format(time.RFC3339Nano)
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	f.Chmod(0o600) // O_CREATE only sets mode on first creation, not on an existing looser file.
	f.Write(append(line, '\n'))
}

// PositionsFrom is the second where sync starts the positions of a log file (see cli.syncPositions), given the
// log_start and ts of its first record: the second after log_start, or 2 s past ts for a file from a paws that wrote
// no log_start. ok is false when that time doesn't parse.
func PositionsFrom(logStart, ts string) (from time.Time, ok bool) {
	start, after := ts, 2*time.Second
	if logStart != "" {
		start, after = logStart, time.Second
	}
	t, err := time.Parse(time.RFC3339, start)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC().Truncate(time.Second).Add(after), true
}

// newLogStart is the log_start of a new log file, whose first record a hook writes now: the time now, after any
// rotation, so later than the ts of every record in the file before it (prev), unless the clock went back. It is never
// earlier than prev's latest ts, nor than where prev's positions start, so the new file's positions all come after
// prev's. It reads the whole of prev, about 200 ms for a full 50 MB file, once per rotation.
func newLogStart(prev string) time.Time {
	start := time.Now().UTC()
	f, err := os.Open(prev)
	if err != nil {
		return start
	}
	defer f.Close()
	rd := bufio.NewReader(f)
	first := true
	for {
		line, err := rd.ReadBytes('\n')
		var r struct {
			TS       string `json:"ts"`
			LogStart string `json:"log_start"`
		}
		if json.Unmarshal(line, &r) == nil && r.TS != "" {
			if first {
				if from, ok := PositionsFrom(r.LogStart, r.TS); ok && from.After(start) {
					start = from
				}
				first = false
			}
			if t, err := time.Parse(time.RFC3339, r.TS); err == nil && t.After(start) {
				start = t // a ts the clock set back since: positions start the second after
			}
		}
		if err != nil {
			return start
		}
	}
}

// rotateLock takes the kernel lock on the lock file beside path (flock on unix, LockFileEx on Windows) without
// waiting; ok is false while another paws holds it. The kernel drops the lock of a paws that dies, so no lock goes
// stale and nobody removes the file: one paws can never delete a lock another holds.
func rotateLock(path string) (unlock func(), ok bool) {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if locked, err := filelock.TryLock(f); err != nil || !locked {
		f.Close()
		return nil, false
	}
	return func() {
		filelock.Unlock(f)
		f.Close()
	}, true
}

// AuditTarget is a call's target as a rule record keeps it: secrets masked, cut to maxTarget.
func AuditTarget(target string) string { return capTarget(redact(target)) }

// LogOutcome appends an outcome record: what followed a block, graded when its turn ended (see cli/outcomes.go).
func LogOutcome(rec map[string]any) {
	if DryRun {
		return
	}
	if p := auditPath(); p != "" {
		rec["event"] = "outcome"
		if _, ok := rec["ts"]; !ok {
			rec["ts"] = time.Now().UTC().Format(time.RFC3339)
		}
		appendAudit(p, rec)
	}
}

// AuditPath is where the audit log lives ("" if no user dir resolves).
func AuditPath() string { return auditPath() }

func verdictName(v Verdict) string {
	if v == Deny {
		return "deny"
	}
	return "allow"
}
