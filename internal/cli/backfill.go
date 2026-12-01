package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/harness"
)

// The outcome backfill grades the blocks no Stop graded: those an older paws logged before it graded outcomes, wherever
// the session's log is still there. It grades them as the Stop hook would have, with each rule as it is now (see
// gradeCalls), and the outcomes go up with the next sync. It runs a few sessions per background sync until it has read
// every session, then never again; `unbound-paws sync --backfill` runs the rest at once.

const (
	// backfillPerRun bounds the sessions one background run reads: each is a read of the session's log.
	backfillPerRun = 20
	// backfillQuiet is how long a session's log must be idle before its last turn is graded here: a turn that may
	// still be running is the Stop hook's to grade.
	backfillQuiet = time.Hour
)

// backfillState is $PAWS_HOME/backfill.json.
type backfillState struct {
	Before   time.Time `json:"before"`             // the first run: a deny after it is the Stop hook's
	Done     []string  `json:"done,omitempty"`     // the sessions read through
	Finished bool      `json:"finished,omitempty"` // every session read through: the backfill doesn't run again
}

// pastSession is one session's records in the audit log.
type pastSession struct {
	id, harness    string
	denies, allows []auditRecord
	graded         map[string]int // outcomes per deny key, as in turnDenies
	last           string         // the latest deny's time: recent sessions go first
}

// backfillOutcomes grades the past blocks of up to limit sessions (0: every one) and reports how many it graded.
func backfillOutcomes(limit int) int {
	path := backfillPath()
	if path == "" {
		return 0
	}
	st := loadBackfill(path)
	if st.Finished {
		return 0
	}
	if st.Before.IsZero() {
		st.Before = time.Now().UTC()
	}
	todo := pastSessions(st)
	graded, read, open := 0, 0, false
	for _, s := range todo {
		if limit > 0 && read == limit {
			break
		}
		read++
		n, settled := backfillSession(s)
		graded += n
		if settled {
			st.Done = append(st.Done, s.id)
		} else {
			open = true // read again next run
		}
	}
	st.Finished = read == len(todo) && !open
	if data, err := json.Marshal(st); err == nil {
		writeAtomic(path, append(data, '\n'), 0o600)
	}
	return graded
}

func backfillPath() string {
	dir := gate.UserDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "backfill.json")
}

func loadBackfill(path string) backfillState {
	var st backfillState
	data, _ := os.ReadFile(path)
	json.Unmarshal(data, &st)
	return st
}

// pastSessions reads the whole audit log (rotated file first): the sessions not read through yet with a deny up to
// st.Before that no outcome grades, of a harness that can read a past session's log. Recent sessions come first.
func pastSessions(st backfillState) []*pastSession {
	log := gate.AuditPath()
	if log == "" {
		return nil
	}
	byID := map[string]*pastSession{}
	done := map[string]bool{}
	for _, id := range st.Done {
		done[id] = true
	}
	for _, p := range []string{log + ".1", log} {
		readPast(p, st.Before, done, byID)
	}
	var out []*pastSession
	for _, s := range byID {
		if _, ok := harness.Find(adapters, s.harness).(harness.PastSessions); ok && s.ungraded() {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].last > out[j].last || out[i].last == out[j].last && out[i].id < out[j].id
	})
	return out
}

// readPast adds one audit file's fired rules and outcomes to their sessions.
func readPast(path string, before time.Time, done map[string]bool, byID map[string]*pastSession) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		// Most records are tool calls (action records): only fired rules and outcomes are decoded.
		if bytes.Contains(line, []byte(`"verdict":"`)) || bytes.Contains(line, []byte(`"event":"outcome"`)) {
			var rec auditRecord
			if json.Unmarshal(line, &rec) == nil && rec.Session != "" && !done[rec.Session] {
				addPast(byID, rec, before)
			}
		}
		if err != nil {
			break
		}
	}
}

func addPast(byID map[string]*pastSession, rec auditRecord, before time.Time) {
	s := byID[rec.Session]
	if s == nil {
		s = &pastSession{id: rec.Session, harness: "claude-code", graded: map[string]int{}}
		byID[rec.Session] = s
	}
	switch {
	case rec.Event == "outcome":
		s.graded[denyKey(rec.Source, rec.Rule, rec.AgentID, blockedWhen(rec.BlockedExact, rec.BlockedAt))]++
	case rec.Rule == "":
	case rec.Verdict == "deny" && denyIn(rec, time.Time{}, before):
		s.denies = append(s.denies, rec)
		if rec.Harness != "" { // older records have none: they are Claude Code's
			s.harness = rec.Harness
		}
		s.last = max(s.last, blockedWhen(rec.At, rec.TS))
	case rec.Verdict == "allow":
		s.allows = append(s.allows, rec)
	}
}

// ungraded reports whether a deny of the session has no outcome.
func (s *pastSession) ungraded() bool {
	seen := map[string]int{}
	for _, d := range s.denies {
		key := denyKey(d.Source, d.Rule, d.AgentID, blockedWhen(d.At, d.TS))
		if seen[key]++; seen[key] > s.graded[key] {
			return true
		}
	}
	return false
}

// backfillSession grades a session's ungraded denies, turn by turn, and reports how many it graded. settled is false
// when the session should be read again: its grader lock was taken, its log couldn't be read, or its last turn may
// still be running. A deny with no log left, or in a turn the user interrupted, stays ungraded, as at Stop.
func backfillSession(s *pastSession) (graded int, settled bool) {
	past := harness.Find(adapters, s.harness).(harness.PastSessions)
	unlock, ok := lockGrading(s.id) // a Stop of this session grades under the same lock
	if !ok {
		return 0, false
	}
	defer unlock()
	// A Stop may have graded some of these since the log was read: its outcomes are at the log's end.
	_, _, recent := turnDenies(s.id, time.Time{}, time.Time{})
	for key, n := range recent {
		s.graded[key] = max(s.graded[key], n)
	}
	turns, err := past.PastTurns(s.id)
	if err != nil {
		return 0, false
	}
	settled = true
	ev := gate.Event{Session: s.id, Agent: s.harness}
	for i, t := range turns {
		denies := inTurn(s.denies, t)
		if len(denies) == 0 || t.Interrupted {
			continue
		}
		if i == len(turns)-1 && time.Since(t.End) < backfillQuiet {
			settled = false
			continue
		}
		calls, err := t.Calls()
		if err != nil {
			settled = false
			continue
		}
		n, _ := gradeCalls(t.Cwd, ev, calls, denies, inTurn(s.allows, t), s.graded)
		graded += n
	}
	return graded, settled
}

// inTurn is the records fired during turn t.
func inTurn(recs []auditRecord, t harness.PastTurn) []auditRecord {
	var out []auditRecord
	for _, r := range recs {
		if denyIn(r, t.Start, t.End) {
			out = append(out, r)
		}
	}
	return out
}
