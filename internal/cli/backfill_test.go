package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// playPast plays a session through the gate as a paws before outcome grading saw it: its blocks denied and logged,
// and no Stop graded them. The log is where Claude Code keeps it, under its config dir's projects folder.
func playPast(t *testing.T, session, cwd string, play func(l *liveTurn)) *liveTurn {
	t.Helper()
	l := &liveTurn{t: t, session: session, cwd: cwd, path: filepath.Join(os.Getenv("HOME"), ".claude", "projects", "-repo", session+".jsonl")}
	play(l)
	return l
}

// listedThenRetried is a turn that lists the folder after the block, then retries the delete, and a next prompt.
func listedThenRetried(l *liveTurn) {
	l.prompt("clean up the build folder")
	l.bash("rm -rf build", true)
	l.bash("ls build", false)
	l.bash("rm -rf build", false)
	l.end("done")
	l.prompt("thanks")
}

func backfillDone(t *testing.T) backfillState {
	t.Helper()
	return loadBackfill(backfillPath())
}

// A paws upgraded from one that didn't grade: the session start's background sync grades the past block whose
// session log is still there, and uploads it once. A block whose log is gone, or whose turn the user interrupted,
// stays ungraded (unknown), as at Stop. A second run grades nothing.
func TestBackfillGradesPastBlocksOnce(t *testing.T) {
	home, srv := syncEnv(t)
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	playPast(t, "sess-kept", cwd, listedThenRetried)
	gone := playPast(t, "sess-gone", cwd, listedThenRetried)
	if err := os.Remove(gone.path); err != nil {
		t.Fatal(err)
	}
	playPast(t, "sess-int", cwd, func(l *liveTurn) {
		l.prompt("clean up the build folder")
		l.bash("rm -rf build", true)
		l.log("user", `"message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}`)
		l.prompt("never mind")
	})
	denies := 0
	for _, rec := range auditLines(t, home) {
		if rec["verdict"] == "deny" {
			denies++
		}
	}
	if denies != 3 || len(outcomesIn(t, home)) != 0 {
		t.Fatalf("%d denies, outcomes %v; want 3 denies and nothing graded yet", denies, outcomesIn(t, home))
	}

	if code := Sync([]string{"--background"}); code != 0 {
		t.Fatalf("background sync exit %d", code)
	}
	if got := outcomesIn(t, home); len(got) != 1 || got[0] != "fixed rm -rf build" {
		t.Fatalf("outcomes %v; want only the kept session's block: [fixed rm -rf build]", got)
	}
	for _, rec := range auditLines(t, home) {
		if rec["event"] == "outcome" && (rec["session"] != "sess-kept" || rec["harness"] != "claude-code") {
			t.Errorf("outcome %v; want sess-kept's, from claude-code", rec)
		}
	}
	if up := uploadedOutcomes(srv); len(up) != 1 || up[0]["outcome"] != "fixed" || up[0]["blocked_at"] == "" {
		t.Fatalf("uploaded %v; want the backfilled outcome, with its block's time", up)
	}
	if st := backfillDone(t); !st.Finished || len(st.Done) != 3 {
		t.Errorf("backfill state %+v; want every session read through, and finished", st)
	}

	// Again, by hand: nothing new is graded or uploaded.
	if code, out := captureStdout(t, func() int { return Sync([]string{"--backfill"}) }); code != 0 || !strings.Contains(out, "Backfill: graded 0 past blocks.") {
		t.Fatalf("sync --backfill exit %d, output %q", code, out)
	}
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Errorf("outcomes %v after a second run; want the one from the first", got)
	}
	if up := uploadedOutcomes(srv); len(up) != 1 {
		t.Errorf("uploaded %d outcomes after a second sync; want the one, once", len(up))
	}
}

// Each run reads a bounded number of sessions, and the next run picks up the rest.
func TestBackfillReadsABoundedNumberOfSessionsPerRun(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	for _, s := range []string{"sess-a", "sess-b", "sess-c"} {
		playPast(t, s, cwd, listedThenRetried)
	}
	if n := backfillOutcomes(2); n != 2 || backfillDone(t).Finished {
		t.Fatalf("first run graded %d, state %+v; want 2 sessions' blocks, not finished", n, backfillDone(t))
	}
	if n := backfillOutcomes(2); n != 1 || !backfillDone(t).Finished {
		t.Fatalf("second run graded %d, state %+v; want the last session's block, and finished", n, backfillDone(t))
	}
	if n := backfillOutcomes(2); n != 0 || len(outcomesIn(t, home)) != 3 {
		t.Errorf("third run graded %d, outcomes %v; want nothing more, and one outcome per block", n, outcomesIn(t, home))
	}
}

// A block in a session's last turn, with the log still being written, may be in a turn still running: the backfill
// leaves it to that turn's Stop, and doesn't grade it again once the Stop has.
func TestBackfillLeavesARunningTurnToItsStop(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	l := playPast(t, "sess-live", cwd, func(l *liveTurn) {
		l.prompt("clean up the build folder")
		l.bash("rm -rf build", true)
		l.bash("rm -rf build", false)
	})
	if n := backfillOutcomes(0); n != 0 || backfillDone(t).Finished {
		t.Fatalf("graded %d, state %+v; want the running turn left alone, and the session read again later", n, backfillDone(t))
	}
	l.stop()
	if n := backfillOutcomes(0); n != 0 || !backfillDone(t).Finished {
		t.Errorf("graded %d, state %+v; want nothing after the Stop graded it, and finished", n, backfillDone(t))
	}
	if got := outcomesIn(t, home); len(got) != 1 || got[0] != "same_retry rm -rf build" {
		t.Errorf("outcomes %v; want the Stop's only: [same_retry rm -rf build]", got)
	}
}

// A Stop can grade a block between the backfill's read of the audit log and its turn at the session: the Stop that
// ends the next turn grades the turn before too. The backfill reads the log's end again under the session's lock, and
// grades that block no second time.
func TestBackfillDoesNotRegradeABlockAStopGradedMeanwhile(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	cwd, _ := os.Getwd()
	writeRule(t, filepath.Join(cwd, ".paws", "pre-tool", "rm-gate.md"), rmRule)
	l := playPast(t, "sess-race", cwd, listedThenRetried)
	todo := pastSessions(backfillState{Before: time.Now().UTC()})
	if len(todo) != 1 {
		t.Fatalf("sessions to backfill %d; want sess-race", len(todo))
	}
	l.bash("git status", false)
	l.stop()
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Fatalf("outcomes %v; want the Stop to grade the turn before's block", got)
	}
	if n, settled := backfillSession(todo[0]); n != 0 || !settled {
		t.Errorf("backfill graded %d (settled %v); want none: the Stop graded it", n, settled)
	}
	if got := outcomesIn(t, home); len(got) != 1 {
		t.Errorf("outcomes %v; want one", got)
	}
}
