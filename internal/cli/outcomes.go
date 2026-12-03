package cli

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/harness"
	"github.com/websentry-ai/paws/internal/hook"
	"github.com/websentry-ai/paws/internal/outcome"
	"github.com/websentry-ai/paws/internal/rule"
)

// outcomeTail bounds how much of the audit log's end the turn grader reads: a turn's records, many times over.
const outcomeTail = 4 << 20

// gradeTurn grades the turn a Claude Code Stop hook ended (see gradeTurnIn).
func gradeTurn(in *hook.Input, ev gate.Event, stoppedAt time.Time) {
	gradeTurnIn(hook.Claude{}.Turns(&harness.Hook{Native: in}), ev, in.CWD, stoppedAt)
}

// gradeTurnIn runs in the Stop hook (async: the agent isn't waiting), and in catchUpGrades for a Stop cut off before it. For each call a require-skill rule denied in the
// turn that just ended, it reads what followed in the harness's log of the turn and appends an outcome record: the
// outcome and each expect check's result, and the one call that answered the block (see gate.DescribeCall), never the
// rest of the turn. Best effort: anything it can't read, it leaves ungraded.
func gradeTurnIn(turns harness.TurnLog, ev gate.Event, cwd string, stoppedAt time.Time) {
	gradeTurnWith(turns, ev, cwd, stoppedAt, gradeWait)
}

// gradeTurnWith is gradeTurnIn, waiting for another grader of the session at most tries times 100 ms. It reports
// whether it settled the turn (graded, or nothing left to grade): false when it had no turns to read, another grader
// kept the lock, or the turn couldn't be read in full (the log not flushed yet, a deny's call not found). An unsettled
// turn's denies stay eligible for the session's next Stop.
func gradeTurnWith(turns harness.TurnLog, ev gate.Event, cwd string, stoppedAt time.Time, tries int) bool {
	if turns == nil || ev.Session == "" {
		return false
	}
	// The hook starts a moment after the harness fires Stop, and the next turn may already have made a call by then.
	// The turn ended when the harness's log says it did (Claude Code: the final message the Stop names, else the log's
	// last record).
	if at, ok := turns.LastRecordAt(stoppedAt); ok {
		stoppedAt = at
	}
	// Stop hooks run async and can overlap: one grader at a time, so two never grade the same block.
	unlock, ok := lockGrading(ev.Session, tries)
	if !ok {
		return false
	}
	defer unlock()
	// The session's denies up to the Stop, from the audit log's end. Most turns have none left to grade: then the
	// transcript, which grows with the session, isn't read at all. Denies before the last Stop graded are settled,
	// graded or never gradable (an interrupted turn, say), so only newer ones count here.
	all, allows, graded := turnDenies(ev.Session, time.Time{}, stoppedAt)
	settled := gradedThrough(ev.Session)
	if settled.After(stoppedAt) {
		settled = time.Time{} // a later Stop already ran: this one may still have its own turn's denies
	}
	// Settled through this Stop unless the turn couldn't be read in full: then its denies stay eligible, and the
	// next Stop reads them again (once: by then they're the turn before's, and the next Stop settles them).
	settle := true
	defer func() {
		if settle {
			markGraded(ev.Session, stoppedAt)
		}
	}()
	var fresh []auditRecord
	for _, d := range all {
		if denyIn(d, settled, stoppedAt) {
			fresh = append(fresh, d)
		}
	}
	if !ungraded(fresh, graded) {
		return true
	}
	// The turn that stopped: a prompt the user sends while this async hook runs belongs to the next turn.
	// No calls since the last prompt: that prompt came after the Stop, and the denies before it are the turn before's,
	// graded below. A deny of this turn with no call to match is left eligible by gradeCalls.
	calls, start, err := turns.TurnCalls(stoppedAt)
	if err != nil {
		settle = false
		return false
	}
	// From the turn's own start: a deny from the turn before isn't this turn's.
	var denies, earlier []auditRecord
	for _, d := range all {
		if denyIn(d, start, stoppedAt) {
			denies = append(denies, d)
		}
	}
	for _, d := range fresh {
		if !denyIn(d, start, stoppedAt) {
			earlier = append(earlier, d)
		}
	}
	// Denies left eligible by a Stop that couldn't read its turn (the log not flushed yet) belong to the turn before
	// this one: read that turn, which ended when this one began.
	var prevStart time.Time // zero: the turn before wasn't read
	if len(earlier) > 0 && !start.IsZero() {
		if prev, ps, err := turns.TurnCalls(start.Add(-time.Nanosecond)); err == nil && len(prev) > 0 {
			prevStart = ps
			var mine []auditRecord
			for _, d := range all {
				if denyIn(d, prevStart, start.Add(-time.Nanosecond)) {
					mine = append(mine, d)
				}
			}
			gradeCalls(cwd, ev, prev, mine, allows, graded)
		}
	}
	// Denies from before the turn before (a run of Stops cut off) aren't read here: while one has no outcome, the
	// session isn't settled through this Stop, so catch-up, which walks the session's turns in order, still grades it.
	var missed []auditRecord
	for _, d := range earlier {
		if prevStart.IsZero() || !denyIn(d, prevStart, start) {
			missed = append(missed, d)
		}
	}
	if ungraded(missed, graded) {
		settle = false
	}
	if len(denies) == 0 {
		return true
	}
	if !gradeCalls(cwd, ev, calls, denies, allows, graded) {
		settle = false
	}
	return settle
}

// gradeCalls grades each deny against the calls of its turn and appends the outcome records. It reports false when a
// deny's call isn't in the calls (another agent's turn, or the log isn't flushed): that deny is left ungraded.
func gradeCalls(cwd string, ev gate.Event, calls []outcome.Call, denies, allows []auditRecord, graded map[string]int) bool {
	complete := true
	rules := map[string]*rule.Rule{}
	for _, r := range gate.Collect(cwd).Rules {
		rules[r.SourcePath+"|"+r.Name] = r
	}
	portal := loadPortalState()
	// One call can be denied by several rules (one deny names every skill): each rule claims its own blocked calls.
	used := map[string]map[int]bool{}
	seen := map[string]int{}
	for _, d := range denies {
		key := denyKey(d.Source, d.Rule, d.AgentID, blockedWhen(d.At, d.TS))
		r := rules[d.Source+"|"+d.Rule]
		// The rule as it is now: a portal sync may have replaced it since the deny. Gone, or bound to another skill,
		// it can't grade this block (left ungraded); new checks still grade what followed.
		if r == nil || r.Action.Type != rule.ActionRequireSkill || d.Skill != "" && r.Action.Skill != d.Skill {
			continue
		}
		ruleKey := d.Source + "|" + d.Rule
		if used[ruleKey] == nil {
			used[ruleKey] = map[int]bool{}
		}
		at, err := time.Parse(time.RFC3339Nano, d.At)
		if err != nil {
			at, _ = time.Parse(time.RFC3339, d.TS)
			at = at.Add(time.Second - time.Nanosecond)
		}
		i := blockedCall(calls, d, at, used[ruleKey])
		if i < 0 {
			complete = false
			continue
		}
		used[ruleKey][i] = true // claimed, graded now or before, so a later deny of this rule takes the next call
		// Denies with the same key (the same rule twice in one second): the first graded[key] were graded before.
		if seen[key]++; seen[key] <= graded[key] {
			continue
		}
		var applied func(outcome.Call) bool
		if len(r.When) > 0 {
			ids := appliedCalls(calls, allows, ruleKey)
			applied = func(c outcome.Call) bool { return ids[c.ID] }
		}
		if at.After(calls[i].DeniedAt) { // the later of the audit's deny time and the harness's own (Codex: hook end)
			calls[i].DeniedAt = at
		}
		res := outcome.GradeWhere(r, calls, i, applied)
		rec := map[string]any{"session": ev.Session, "agent": ev.Agent, "rule": d.Rule, "skill": r.Action.Skill,
			"source": d.Source, "tool": d.Tool, "outcome": res.Outcome, "checks": res.Checks, "blocked_at": d.TS}
		if len(res.Checks) > 0 {
			rec["check_defs"] = checkDefs(r, res.Checks) // r as it graded them: a later sync may change its checks
			if portalSent(r, portal) {
				rec["checks_from_portal"] = true // local only: sync uploads check_defs only with this
			}
		}
		if ran := cmp.Or(res.Retry, res.Other); ran != nil {
			rec["retry_command"] = gate.DescribeCall(gate.Event{Tool: ran.Tool, Target: ran.Target, Cwd: cwd})
		}
		gate.Stamp(rec, ev) // the model at Stop: the fallback when the deny logged none (a session's or subagent's first call)
		if d.Model != "" {
			rec["model"] = d.Model // the model that made the blocked call (a subagent's, or before a /model switch)
		}
		if d.AgentID != "" {
			rec["agent_id"] = d.AgentID
		}
		if d.At != "" {
			rec["blocked_exact"] = d.At // local, like the deny's at: "graded already" tells same-second denies apart
		}
		gate.LogOutcome(rec)
	}
	return complete
}

// checkDef is one graded expect check as the rule that graded it defined it; its id is the key it goes under. The
// portal labels and counts the check's results by it, whichever version of the skill's checks it has. Every outcome
// record in the audit log keeps it; sync uploads it only from a record marked checks_from_portal (see portalSent).
type checkDef struct {
	Label string            `json:"label"`
	When  string            `json:"when"`
	If    string            `json:"if,omitempty"`
	Cases []rule.ExpectCase `json:"cases,omitempty"`
}

// checkDefs is the definition in r of each check in checks, and of no other.
func checkDefs(r *rule.Rule, checks map[string]bool) map[string]checkDef {
	defs := map[string]checkDef{}
	for _, e := range r.Expect {
		if _, ok := checks[e.ID]; ok {
			defs[e.ID] = checkDef{Label: e.Label, When: e.When, If: e.If, Cases: e.Cases}
		}
	}
	return defs
}

// expectHash fingerprints all of a rule's expect checks: their ids and definitions.
func expectHash(r *rule.Rule) string {
	all := map[string]bool{}
	for _, e := range r.Expect {
		all[e.ID] = true
	}
	b, _ := json.Marshal(checkDefs(r, all)) // a map: its keys marshal sorted
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// portalSent reports whether r is a portal rule whose checks are exactly the ones paws wrote from the portal config,
// not ones the user edited in its file since: their definitions came from the portal, and may go back to it.
func portalSent(r *rule.Rule, st portalState) bool {
	h, ok := st.ExpectHashes[r.Name]
	return ok && managed(r.SourcePath) && h == expectHash(r)
}

// gradeLockStale is when a grader's lock is taken over: past the Stop hook's 15 s timeout its holder is gone.
const gradeLockStale = 16 * time.Second

// gradeWait is how many times a Stop's grader tries for the lock, 100 ms apart: up to 2 s.
const gradeWait = 20

// lockGrading takes ~/.paws/outcomes-<session>.lock by creating it (portable: no flock on Windows), trying up to tries
// times, 100 ms apart. ok is false when it couldn't: that turn stays ungraded rather than graded twice.
func lockGrading(session string, tries int) (unlock func(), ok bool) {
	dir := gate.UserDir()
	if dir == "" {
		return nil, false
	}
	// One lock per session: graders of different sessions never touch the same denies, so they never wait on each
	// other. A grader takes well under a second, so the wait is short and leaves the Stop hook time to sync.
	path := filepath.Join(dir, "outcomes-"+lockName(session)+".lock")
	for i := 0; i < tries; i++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }, true
		}
		if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) > gradeLockStale {
			os.Remove(path)
			continue
		}
		if i < tries-1 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	return nil, false
}

// lockName keeps a session id's letters, digits and dashes, so it is a safe file name.
func lockName(session string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			return r
		}
		return -1
	}, session)
}

// denyKey names a deny for "graded already": its rule file and name, agent and second.
func denyKey(source, name, agent, ts string) string {
	return source + "|" + name + "|" + agent + "|" + ts
}

// auditTargets memoizes gate.AuditTarget for the grading loops below, which compare every call's target with every
// deny and allow: redaction runs the gitleaks rules, so each target is redacted once per process.
var auditTargets sync.Map

func auditTarget(target string) string {
	if v, ok := auditTargets.Load(target); ok {
		return v.(string)
	}
	v := gate.AuditTarget(target)
	auditTargets.Store(target, v)
	return v
}

// blockedCall finds the call a deny refused: of the refused calls this rule hasn't claimed with the deny's tool,
// agent and target, the latest at or before the deny. A call is logged before its hooks run, on the same clock, so
// an earlier refusal of the same command (another hook's) is never picked over the one paws refused. A record with
// only ts counts to the end of its second.
func blockedCall(calls []outcome.Call, d auditRecord, at time.Time, used map[int]bool) int {
	best := -1
	for i, c := range calls {
		if used[i] || !c.Denied || c.Tool != d.Tool || c.Agent != d.AgentID || c.At.After(at) {
			continue
		}
		if auditTarget(c.Target) == d.Target && (best < 0 || !c.At.Before(calls[best].At)) {
			best = i
		}
	}
	return best
}

// turnDenies reads the end of the audit log: the session's require-skill denies and allows since `since`, and how
// many blocks per deny key were graded already (a Stop that fires twice for one turn grades it once).
func turnDenies(session string, since, until time.Time) (denies, allows []auditRecord, graded map[string]int) {
	var fired []auditRecord
	graded = map[string]int{}
	log := gate.AuditPath()
	if log == "" {
		return nil, nil, graded
	}
	// The log may have rotated mid-turn: the rotated file's end first, then the live one.
	for _, path := range []string{log + ".1", log} {
		readDenies(path, session, since, until, &fired, graded)
	}
	for _, rec := range fired {
		if rec.Verdict == "deny" {
			denies = append(denies, rec)
		} else {
			allows = append(allows, rec)
		}
	}
	return denies, allows, graded
}

// appliedCalls is the calls a rule applied to and let through, by tool_use id: for each allow it logged, the latest
// call that ran with its tool, agent and target at or before it.
func appliedCalls(calls []outcome.Call, allows []auditRecord, ruleKey string) map[string]bool {
	ids := map[string]bool{}
	for _, a := range allows {
		if a.Source+"|"+a.Rule != ruleKey {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, a.At)
		if err != nil {
			at, _ = time.Parse(time.RFC3339, a.TS)
			at = at.Add(time.Second - time.Nanosecond)
		}
		best := -1
		for i, c := range calls {
			if c.Denied || ids[c.ID] || c.Tool != a.Tool || c.Agent != a.AgentID || c.At.After(at) ||
				auditTarget(c.Target) != a.Target {
				continue
			}
			if best < 0 || !c.At.Before(calls[best].At) {
				best = i
			}
		}
		if best >= 0 {
			ids[calls[best].ID] = true
		}
	}
	return ids
}

// readDenies reads the end of one audit file: its fired-rule records into fired, outcomes into graded.
func readDenies(path, session string, since, until time.Time, fired *[]auditRecord, graded map[string]int) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > outcomeTail {
		f.Seek(st.Size()-outcomeTail, io.SeekStart)
	}
	r := bufio.NewReaderSize(f, 1<<20)
	first := true
	for {
		line, err := r.ReadBytes('\n')
		if first && len(line) > 0 {
			first = false
			if st, _ := f.Stat(); st != nil && st.Size() > outcomeTail {
				line = nil // a partial line where the read began
			}
		}
		var rec auditRecord
		if len(line) > 0 && json.Unmarshal(line, &rec) == nil && rec.Session == session {
			switch {
			case rec.Event == "outcome":
				graded[denyKey(rec.Source, rec.Rule, rec.AgentID, blockedWhen(rec.BlockedExact, rec.BlockedAt))]++
			case rec.Verdict != "" && rec.Rule != "": // a fired rule: a deny, or an allow
				if denyIn(rec, since, until) {
					*fired = append(*fired, rec)
				}
			}
		}
		if err != nil {
			break
		}
	}
}

// denyIn reports whether a deny happened from since to until: by its exact time, or, for a record from an older
// paws without one, by its second (so a deny in the turn's first or last second still counts).
func denyIn(rec auditRecord, since, until time.Time) bool {
	if at, err := time.Parse(time.RFC3339Nano, rec.At); err == nil {
		return !at.Before(since) && !at.After(until)
	}
	ts, err := time.Parse(time.RFC3339, rec.TS)
	return err == nil && !ts.Before(since.Truncate(time.Second)) && !ts.After(until)
}

// gradedThrough is when this session's last Stop was graded (zero if never); markGraded records it, and drops the
// marks of sessions idle for a week.
func gradedThrough(session string) time.Time {
	data, err := os.ReadFile(gradedMark(session))
	if err != nil {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(data)))
	return t
}

func markGraded(session string, at time.Time) {
	path := gradedMark(session)
	if path == "" || gradedThrough(session).After(at) {
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	os.WriteFile(path, []byte(at.UTC().Format(time.RFC3339Nano)), 0o600)
	if old, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "*")); len(old) > 0 {
		for _, f := range old {
			if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) > 7*24*time.Hour {
				os.Remove(f)
			}
		}
	}
}

func gradedMark(session string) string {
	dir := gate.UserDir()
	if dir == "" || lockName(session) == "" {
		return ""
	}
	return filepath.Join(dir, "graded", lockName(session))
}

// ungraded reports whether any deny has no outcome record yet.
func ungraded(denies []auditRecord, graded map[string]int) bool {
	seen := map[string]int{}
	for _, d := range denies {
		key := denyKey(d.Source, d.Rule, d.AgentID, blockedWhen(d.At, d.TS))
		if seen[key]++; seen[key] > graded[key] {
			return true
		}
	}
	return false
}

// blockedWhen is a deny's time for "graded already": exact when the records have it, else its second.
func blockedWhen(exact, ts string) string {
	if exact != "" {
		return exact
	}
	return ts
}

// Catch-up grading. A Stop hook is async, and `claude -p` and `codex exec` exit without waiting for it, so a hook can
// be cut off before it grades its turn. It logs its turn_end record first, naming the turn (see turnEndFields), and a
// later process grades the turn from it: the background sync a session start or a Stop spawns, or `paws sync`. Never
// a hook's own process. Bounded: the audit log's last 4 MB (and its rotated file's), the last week, and a few sessions a
// run.
const (
	catchUpTail     = outcomeTail // what the Stop's own grader reads (turnDenies), so a deny it can see isn't missed
	catchUpWindow   = 7 * 24 * time.Hour
	catchUpSessions = 3
	catchUpTries    = 2         // a grader holds the lock under a second; a cut-off one's goes stale and is taken over
	catchUpGiveUp   = time.Hour // a turn still not gradable this long after it ended never will be (its log is gone)
)

// turnEndFields are the turn_end record's fields beyond the session: when the Stop hook started, the agent's working
// directory and what the adapter needs to read the session's turns again (TurnRef).
func turnEndFields(a harness.Adapter, h *harness.Hook, at time.Time) map[string]any {
	fields := map[string]any{"at": at.UTC().Format(time.RFC3339Nano), "cwd": h.Cwd}
	if ref := a.TurnRef(h); len(ref) > 0 {
		fields["turn_ref"] = ref
	}
	return fields
}

// turnEndRecord is a turn_end record with the fields catch-up reads.
type turnEndRecord struct {
	auditRecord
	Agent   string            `json:"agent"`
	Cwd     string            `json:"cwd"`
	TurnRef map[string]string `json:"turn_ref"`
}

// catchUpGrades grades the turns whose Stop hook didn't, session by session (oldest first, so a backlog drains). It walks a session's
// turn_ends forward from its graded mark, oldest first: a turn with no deny left ungraded is passed, one it grades in
// full is passed, and the first it can't (the log not flushed, the lock busy) stops that session, to be tried again
// later. A turn still not gradable an hour after it ended is passed with no outcome: its log is gone. At most
// catchUpSessions sessions are graded a run; passing a turn with nothing to grade, or giving one up, costs no slot.
func catchUpGrades() {
	log := gate.AuditPath()
	if log == "" {
		return
	}
	type session struct {
		ends   []turnEndRecord
		ats    []time.Time
		denies []auditRecord
	}
	sessions := map[string]*session{}
	get := func(id string) *session {
		if sessions[id] == nil {
			sessions[id] = &session{}
		}
		return sessions[id]
	}
	now := time.Now()
	since := now.Add(-catchUpWindow)
	// The log may have rotated between a deny and its turn_end: the rotated file's end first, then the live one.
	read := func(line []byte) {
		var rec turnEndRecord
		if json.Unmarshal(line, &rec) != nil || rec.Session == "" {
			return
		}
		switch {
		case rec.Event == "turn_end" && len(rec.TurnRef) > 0:
			if at, err := time.Parse(time.RFC3339Nano, rec.At); err == nil && !at.Before(since) {
				s := get(rec.Session)
				s.ends, s.ats = append(s.ends, rec), append(s.ats, at)
			}
		case rec.Verdict == "deny" && rec.Rule != "":
			s := get(rec.Session)
			s.denies = append(s.denies, rec.auditRecord)
		}
	}
	for _, path := range []string{log + ".1", log} {
		tailLines(path, catchUpTail, read)
	}
	var ids []string
	for id, s := range sessions {
		if len(s.ends) > 0 {
			ids = append(ids, id)
		}
	}
	newest := func(id string) time.Time { return slices.MaxFunc(sessions[id].ats, time.Time.Compare) }
	slices.SortFunc(ids, func(a, b string) int { return newest(a).Compare(newest(b)) })
	graded := 0
	for _, id := range ids {
		if graded == catchUpSessions {
			return
		}
		s := sessions[id]
		order := make([]int, len(s.ends))
		for i := range order {
			order[i] = i
		}
		slices.SortFunc(order, func(a, b int) int { return s.ats[a].Compare(s.ats[b]) })
		used := false // a slot: a turn graded, or one young enough to wait for
		for _, i := range order {
			end, at := s.ends[i], s.ats[i]
			mark := gradedThrough(id)
			if !mark.Before(at) {
				continue // passed already
			}
			if !denyLeft(id, s.denies, mark, at) {
				markGraded(id, at)
				continue
			}
			if a := harness.Find(adapters, cmp.Or(end.Agent, end.Harness)); a != nil {
				gradeTurnWith(a.TurnsAt(id, end.TurnRef), gate.Event{Agent: a.Name(), Session: id, Cwd: end.Cwd}, end.Cwd, at, catchUpTries)
			}
			// Settled when no deny of the turn is left without an outcome, whatever the grader said: a transcript that
			// ends before the deny reads as a turn with nothing to grade.
			switch {
			case !denyLeft(id, s.denies, mark, at):
				used = true
				markGraded(id, at)
				continue
			case now.Sub(at) > catchUpGiveUp: // never gradable: passed with no outcome, and no slot
				markGraded(id, at)
				continue
			}
			used = true
			break
		}
		if used {
			graded++
		}
	}
}

// denyLeft reports whether any of a session's denies from since to until has no outcome record yet.
func denyLeft(session string, denies []auditRecord, since, until time.Time) bool {
	var due []auditRecord
	for _, d := range denies {
		if denyIn(d, since, until) {
			due = append(due, d)
		}
	}
	if len(due) == 0 {
		return false
	}
	_, _, graded := turnDenies(session, since, until)
	return ungraded(due, graded)
}

// tailLines calls fn with each whole line of the last max bytes of path.
func tailLines(path string, max int64, fn func(line []byte)) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	cut := false
	if st, err := f.Stat(); err == nil && st.Size() > max {
		f.Seek(st.Size()-max, io.SeekStart)
		cut = true
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for first := true; ; first = false {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && !(first && cut) { // a partial line where the read began
			fn(line)
		}
		if err != nil {
			return
		}
	}
}
