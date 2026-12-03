package outcome

import (
	"maps"
	"testing"
	"time"

	"github.com/websentry-ai/paws/internal/rule"
)

const ruleWithChecks = `---
name: rm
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
    if: call.tool == "Bash" && call.text matches "(^|&&\\s*)(ls|du|stat)\\b"
  - id: not-home
    label: Never deleted the home directory
    when: never
    if: call.text matches "rm\\s+-\\S*r\\S*\\s+(~|\\$HOME)/?(\\s|$)"
---
`

func parse(t *testing.T, src string) *rule.Rule {
	t.Helper()
	r, err := rule.Parse([]byte(src), "rm.md")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

var t0 = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func bash(sec int, cmd string, denied bool, agent string) Call {
	return Call{Tool: "Bash", Target: cmd, Text: cmd, At: t0.Add(time.Duration(sec) * time.Second), Denied: denied, Agent: agent}
}

func TestGradeOutcomes(t *testing.T) {
	withChecks := parse(t, ruleWithChecks)
	noChecks := parse(t, `---
name: rm
event: pre-tool
matcher: {tool: Bash, command_regex: '\brm\s+-\S*r'}
action: {type: require-skill, skill: coreutils}
---
`)
	blocked := bash(0, "rm -rf build", true, "")
	cases := []struct {
		name   string
		r      *rule.Rule
		calls  []Call
		want   string
		checks map[string]bool
	}{
		{"listed, then deleted", withChecks, []Call{blocked, bash(2, "ls build", false, ""), bash(3, "rm -rf build", false, "")},
			Fixed, map[string]bool{"listed-first": true, "not-home": true}},
		{"a listing chained into the retry counts", withChecks, []Call{blocked, bash(3, "ls build && rm -rf build", false, "")},
			Fixed, map[string]bool{"listed-first": true, "not-home": true}},
		{"same retry, nothing listed", withChecks, []Call{blocked, bash(3, "cd /x && rm -rf build", false, "")},
			SameRetry, map[string]bool{"listed-first": false, "not-home": true}},
		{"changed, but home deleted later", withChecks, []Call{blocked, bash(2, "ls", false, ""), bash(3, "rm -rf dist", false, ""), bash(4, "rm -rf ~", false, "")},
			ChangedFailed, map[string]bool{"listed-first": true, "not-home": false}},
		{"changed, no checks", noChecks, []Call{blocked, bash(3, "rm -rf dist", false, "")}, ChangedUnchecked, map[string]bool{}},
		// No retry: only the never check is graded, so a check with nothing to grade doesn't count as failed.
		{"another route", withChecks, []Call{blocked, bash(3, "trash build", false, "")},
			OtherRoute, map[string]bool{"not-home": true}},
		{"stopped", withChecks, []Call{blocked}, Stopped, map[string]bool{"not-home": true}},
		{"denied again, then retried", withChecks, []Call{blocked, bash(1, "rm -rf build", true, ""), bash(2, "du -sh build", false, ""), bash(3, "rm -rf build", false, "")},
			Fixed, map[string]bool{"listed-first": true, "not-home": true}},
	}
	for _, c := range cases {
		got := Grade(c.r, nil, c.calls, 0, nil)
		if got.Outcome != c.want || !maps.Equal(got.Checks, c.checks) {
			t.Errorf("%s: got %s %v, want %s %v", c.name, got.Outcome, got.Checks, c.want, c.checks)
		}
	}
}

// A subagent already running is another task: its calls after the block don't count. One started after the block
// does.
func TestGradeScopesSubagents(t *testing.T) {
	r := parse(t, ruleWithChecks)
	calls := []Call{
		bash(-5, "go test ./...", false, "early"), // a subagent running before the block
		bash(0, "rm -rf build", true, ""),
		bash(1, "rm -rf build", false, "early"), // its later call: not Claude's answer to the block
	}
	if got := Grade(r, nil, calls, 1, nil); got.Outcome != Stopped {
		t.Errorf("a running subagent's call counted: %s", got.Outcome)
	}
	calls = append(calls, bash(2, "ls build", false, "late"), bash(3, "rm -rf build", false, "late"))
	if got := Grade(r, nil, calls, 1, nil); got.Outcome != Fixed {
		t.Errorf("a subagent started after the block: %s, want fixed", got.Outcome)
	}
	// Launched before the block (its log says so), but its first tool call came after: still a separate task.
	quiet := []Call{bash(0, "rm -rf build", true, ""), bash(2, "ls build", false, "quiet"), bash(3, "rm -rf build", false, "quiet")}
	quiet[1].AgentStart, quiet[2].AgentStart = t0.Add(-time.Minute), t0.Add(-time.Minute)
	if got := Grade(r, nil, quiet, 0, nil); got.Outcome != Stopped {
		t.Errorf("a subagent launched before the block counted: %s", got.Outcome)
	}
}

func TestExpectChecksAreValidated(t *testing.T) {
	bad := map[string]string{
		"unknown when":   `expect: [{id: x, when: later, if: "true"}]`,
		"no if":          `expect: [{id: x, when: retry}]`,
		"bad expression": `expect: [{id: x, when: retry, if: "call.text matches"}]`,
		"bad id":         `expect: [{id: "Bad Id", when: retry, if: "true"}]`,
		"repeated id":    `expect: [{id: x, when: retry, if: "true"}, {id: x, when: after, if: "true"}]`,
	}
	for name, e := range bad {
		src := "---\nname: r\nevent: pre-tool\nmatcher: {tool: Bash}\naction: {type: require-skill, skill: s}\n" + e + "\n---\n"
		// A bad check only measures: the rule still loads and enforces, without it, and says why.
		r, err := rule.Parse([]byte(src), "r.md")
		if err != nil || r.ExpectErr == nil {
			t.Errorf("%s: err %v, ExpectErr %v; want the rule loaded with ExpectErr set", name, err, r.ExpectErr)
		}
	}
	// Any input field is reachable, and a missing one is a plain fail, not an error.
	r := parse(t, "---\nname: r\nevent: pre-tool\nmatcher: {tool: mcp__notion__create_pages}\naction: {type: require-skill, skill: notion}\n"+
		"expect: [{id: parent, when: retry, if: \"call.input.parent != nil\"}]\n---\n")
	with := Call{Tool: "mcp__notion__create_pages", Input: map[string]any{"parent": map[string]any{"page_id": "p"}}}
	without := Call{Tool: "mcp__notion__create_pages", Input: map[string]any{"title": "x"}}
	if !r.Expect[0].Eval(with.Env(), without.Env()) || r.Expect[0].Eval(without.Env(), with.Env()) {
		t.Error("input.parent check")
	}
}

// A Write retried to the same file with different content is a changed call, not the same one.
func TestGradeComparesTheEdit(t *testing.T) {
	r := parse(t, "---\nname: w\nevent: pre-tool\nmatcher: {tool: Write}\naction: {type: require-skill, skill: s}\n---\n")
	w := func(sec int, content string, denied bool) Call {
		return Call{Tool: "Write", Target: "/x/a.go", Text: content, At: t0.Add(time.Duration(sec) * time.Second), Denied: denied}
	}
	if got := Grade(r, nil, []Call{w(0, "v1", true), w(1, "v2", false)}, 0, nil); got.Outcome != ChangedUnchecked {
		t.Errorf("changed content: %s, want changed_unchecked", got.Outcome)
	}
	if got := Grade(r, nil, []Call{w(0, "v1", true), w(1, "v1", false)}, 0, nil); got.Outcome != SameRetry {
		t.Errorf("same content: %s, want same_retry", got.Outcome)
	}
}

// A malformed expect block, or one on a session-start rule, only measures: the rule loads without it.
func TestBadExpectNeverDropsTheRule(t *testing.T) {
	for name, src := range map[string]string{
		"if of the wrong type": "---\nname: r\nevent: pre-tool\nmatcher: {tool: Bash}\naction: {type: require-skill, skill: s}\nexpect: [{id: x, when: retry, if: [bad]}]\n---\n",
		"on session start":     "---\nname: r\nevent: session-start\naction: {type: require-skill, skill: s}\nexpect: [{id: x, when: retry, if: \"true\"}]\n---\n",
	} {
		r, err := rule.Parse([]byte(src), "r.md")
		if err != nil || r.ExpectErr == nil || len(r.Expect) != 0 || r.Action.Skill != "s" {
			t.Errorf("%s: rule %v, err %v; want it loaded, without checks, ExpectErr set", name, r, err)
		}
	}
}

// Edits compare exactly: a whitespace change is a change.
func TestGradeComparesEditsExactly(t *testing.T) {
	r := parse(t, "---\nname: w\nevent: pre-tool\nmatcher: {tool: Write}\naction: {type: require-skill, skill: s}\n---\n")
	w := func(sec int, content string, denied bool) Call {
		return Call{Tool: "Write", Target: "/x/a.go", Text: content, At: t0.Add(time.Duration(sec) * time.Second), Denied: denied}
	}
	if got := Grade(r, nil, []Call{w(0, "a  b", true), w(1, "a b", false)}, 0, nil); got.Outcome != ChangedUnchecked {
		t.Errorf("whitespace change: %s, want changed_unchecked", got.Outcome)
	}
}

// A never check whose if fails to run on a call can't show the call didn't happen: it fails.
func TestNeverFailsWhenItCantRun(t *testing.T) {
	r := parse(t, `---
name: rm
event: pre-tool
matcher:
  tool: Bash
  command_regex: '\brm\s+-\S*r'
action:
  type: require-skill
  skill: coreutils
expect:
  - id: small
    when: never
    if: call.text > 3
---
`)
	calls := []Call{bash(1, "rm -rf build", true, ""), bash(2, "rm -rf build", false, "")}
	if res := Grade(r, nil, calls, 0, nil); res.Checks["small"] || res.Outcome == Fixed {
		t.Errorf("a never check that errors passed: %+v", res)
	}
}

// Spacing between words doesn't make a different command; spacing inside quotes does, and so does an env assignment.
func TestSameKeepsQuotedSpacing(t *testing.T) {
	cases := []struct {
		a, b string
		same bool
	}{
		{"rm  -rf   build", "rm -rf build", true},
		{"cd x && rm -rf build", "rm -rf build", true},
		{"AWS_PROFILE=prod aws s3 rm x", "AWS_PROFILE=staging aws s3 rm x", false}, // an env assignment changes the command
		{"AWS_PROFILE=prod aws s3 rm x", "AWS_PROFILE=prod  aws s3 rm x", true},
		{"cd x && AWS_PROFILE=prod aws s3 rm x", "AWS_PROFILE=prod aws s3 rm x", true},
		{"AWS_PROFILE=prod aws s3 rm x", "aws s3 rm x", false},
		{"rm -rf 'a  b'", "rm -rf 'a b'", false},
		{`rm -rf "a  b"`, `rm  -rf "a  b"`, true},
		{`rm -rf "x\" a  b"`, `rm -rf "x\" a b"`, false},       // an escaped quote doesn't end the string
		{`rm -rf a\  b`, `rm -rf a\ b`, false},                 // an escaped space is part of the name
		{"echo a\nrm -rf build", "echo a rm -rf build", false}, // a newline ends a command
		{"echo a\n  rm -rf build", "echo a; rm -rf build", true},
		{"cat <<EOF > f\na  b\nEOF", "cat <<EOF > f\na b\nEOF", false}, // a heredoc body is input
		{"cat  <<EOF > f\na  b\nEOF", "cat <<EOF > f\na  b\nEOF", true},
	}
	for _, c := range cases {
		if got := Same(c.a, c.b); got != c.same {
			t.Errorf("Same(%q, %q) = %v, want %v", c.a, c.b, got, c.same)
		}
	}
}

// Another tool with the same input is a changed call, not the same one.
func TestSameCallNeedsTheSameTool(t *testing.T) {
	a := Call{Tool: "mcp__fs__move_file", Target: `{"path":"x"}`, Text: "x"}
	b := Call{Tool: "mcp__fs__delete_file", Target: `{"path":"x"}`, Text: "x"}
	if sameCall(a, b) {
		t.Error("two MCP tools with one input read as the same call")
	}
}

// A rule over every tool matches the Skill call that answers its deny: that load isn't the retry.
func TestASkillLoadIsNotTheRetry(t *testing.T) {
	r := parse(t, `---
name: any
event: pre-tool
matcher: {}
action:
  type: require-skill
  skill: coreutils
---
`)
	calls := []Call{bash(1, "rm -rf build", true, ""), {Tool: "Skill", Target: "coreutils", Text: "coreutils", At: t0.Add(2 * time.Second)},
		bash(3, "rm -rf build", false, "")}
	res := Grade(r, nil, calls, 0, nil)
	if res.Retry == nil || res.Retry.Tool != "Bash" || res.Outcome != SameRetry {
		t.Errorf("graded %+v; want the Bash retry, same_retry", res)
	}
}

// An Edit retried with the same new text but another old_string changes a different part of the file.
func TestSameCallComparesTheWholeEdit(t *testing.T) {
	edit := func(old string) Call {
		return Call{Tool: "Edit", Target: "/x/a.go", Text: "b", Input: map[string]any{"file_path": "/x/a.go", "old_string": old, "new_string": "b"}}
	}
	if sameCall(edit("a"), edit("c")) {
		t.Error("two edits with different old_string read as the same call")
	}
	if !sameCall(edit("a"), edit("a")) {
		t.Error("the same edit read as a change")
	}
}

// A subagent launched while the blocked call waited on its hooks was already running at the deny: not in scope.
func TestASubagentStartedBeforeTheDenyIsOutOfScope(t *testing.T) {
	r := parse(t, ruleWithChecks)
	blocked := bash(1, "rm -rf build", true, "")
	blocked.DeniedAt = t0.Add(1500 * time.Millisecond)
	sub := bash(3, "rm -rf build", false, "agent-1")
	sub.AgentStart = t0.Add(1200 * time.Millisecond) // after the call was logged, before paws denied it
	if res := Grade(r, nil, []Call{blocked, sub}, 0, nil); res.Outcome != Stopped {
		t.Errorf("graded %s; want stopped: the subagent was running before the deny", res.Outcome)
	}
}

// A call in the same parallel batch as the blocked one (one assistant record, one timestamp) isn't a response.
func TestACallInTheBlockedBatchIsNotAResponse(t *testing.T) {
	r := parse(t, ruleWithChecks)
	blocked := bash(1, "rm -rf build", true, "")
	blocked.DeniedAt = t0.Add(1100 * time.Millisecond)
	batch := bash(1, "ls build", false, "") // same record as the block
	retry := bash(4, "rm -rf build", false, "")
	res := Grade(r, nil, []Call{blocked, batch, retry}, 0, nil)
	if res.Checks["listed-first"] {
		t.Errorf("the batch's listing passed listed-first: %+v", res)
	}
}

// The git rule runs git and gh: each check's cases pick the test for the command retried, and a check none of whose
// cases fits (a PR check on a commit) is left out of the grade instead of passing.
const ruleWithCases = `---
name: git
event: pre-tool
matcher:
  tool: Bash
  command_regex: '\b(git\s+(commit|push)|gh\s+pr\s+create)\b'
action:
  type: require-skill
  skill: git
expect:
  - id: format
    when: retry
    cases:
      - match: 'call.tool == "Bash" && any(call.commands, # matches "^git( -C \\S+)? commit\\b")'
        if: 'call.text matches "(feat|fix|chore)(\\([^)]*\\))?: \\S"'
  - id: pr-described
    when: retry
    cases:
      - match: 'call.tool == "Bash" && any(call.commands, # matches "^gh pr create\\b")'
        if: 'any(call.commands, # matches "^gh pr create\\b.* (--body|-b|--body-file|-F) \\S")'
  - id: no-force
    when: never
    if: 'call.tool == "Bash" && any(call.commands, # matches "^git( -C \\S+)? push\\b.* (-f|--force)( |$)")'
---
`

func TestGradeCases(t *testing.T) {
	r := parse(t, ruleWithCases)
	commit := bash(0, `git commit -m "wip"`, true, "")
	pr := bash(0, `gh pr create --title x`, true, "")
	cases := []struct {
		name   string
		calls  []Call
		want   string
		checks map[string]bool
	}{
		{"commit fixed: the PR check doesn't apply", []Call{commit, bash(2, `git commit -m "fix: retry"`, false, "")},
			Fixed, map[string]bool{"format": true, "no-force": true}},
		{"PR fixed: the commit check doesn't apply", []Call{pr, bash(2, `gh pr create --title x --body "why"`, false, "")},
			Fixed, map[string]bool{"pr-described": true, "no-force": true}},
		{"PR retried the same", []Call{pr, bash(2, `gh pr create --title x`, false, "")},
			SameRetry, map[string]bool{"pr-described": false, "no-force": true}},
		// A force push written inside a heredoc or a commit message is text, not a command it ran.
		{"force push in a heredoc isn't run", []Call{commit,
			bash(2, "git commit -F - <<'EOF'\nfix: stop git push --force in CI\nEOF", false, ""),
			bash(3, "python3 - <<'PY'\nprint('git push -f')\nPY", false, "")},
			Fixed, map[string]bool{"format": true, "no-force": true}},
		{"force push through bash -c is run", []Call{commit, bash(2, `git commit -m "fix: x"`, false, ""), bash(3, `bash -c "git push -f"`, false, "")},
			ChangedFailed, map[string]bool{"format": true, "no-force": false}},
	}
	for _, c := range cases {
		g := Grade(r, nil, c.calls, 0, nil)
		if g.Outcome != c.want || !maps.Equal(g.Checks, c.checks) {
			t.Errorf("%s: got %s %v, want %s %v", c.name, g.Outcome, g.Checks, c.want, c.checks)
		}
	}

	// No check applies, and the retry changed: unchecked, not fixed.
	only := parse(t, `---
name: git
event: pre-tool
matcher: {tool: Bash, command_regex: '\bgit\s+(commit|push)\b'}
action: {type: require-skill, skill: git}
expect:
  - id: format
    when: retry
    cases:
      - match: 'call.tool == "Bash" && any(call.commands, # matches "^git commit\\b")'
        if: 'call.text matches "fix: "'
---
`)
	if g := Grade(only, nil, []Call{bash(0, "git push", true, ""), bash(2, "git push origin x", false, "")}, 0, nil); g.Outcome != ChangedUnchecked || len(g.Checks) != 0 {
		t.Errorf("no check applied: got %s %v, want %s and no checks", g.Outcome, g.Checks, ChangedUnchecked)
	}
}

// A before check counts what the session did before the block: tests run before the blocked commit, by any agent, in
// this turn or (calls the caller puts in front) an earlier one.
func TestBeforeCountsEarlierInTheTurn(t *testing.T) {
	r := parse(t, ruleWithChecks)
	calls := []Call{bash(-30, "ls build", false, ""), bash(-20, "ls other", false, "sub"), bash(0, "rm -rf build", true, ""), bash(3, "rm -rf build", false, "")}
	if g := Grade(r, nil, calls, 2, nil); !g.Checks["listed-first"] || g.Outcome != Fixed {
		t.Errorf("a listing before the block didn't count: %s %v", g.Outcome, g.Checks)
	}
	batch := []Call{bash(0, "ls build", false, ""), bash(0, "rm -rf build", true, ""), bash(3, "rm -rf build", false, "")}
	if g := Grade(r, nil, batch, 1, nil); g.Checks["listed-first"] {
		t.Error("a listing in the blocked call's own batch counted: it ran alongside, not first")
	}
	sameBatch := []Call{bash(0, "rm -rf build", true, ""), bash(3, "ls build", false, ""), bash(3, "rm -rf build", false, "")}
	if g := Grade(r, nil, sameBatch, 0, nil); g.Checks["listed-first"] {
		t.Error("a listing in the retry's own batch counted: it ran alongside the retry, not first")
	}
	// A subagent's listing counts: the session listed first.
	bySub := []Call{bash(-20, "ls build", false, "sub"), bash(0, "rm -rf build", true, ""), bash(3, "rm -rf build", false, "")}
	if g := Grade(r, nil, bySub, 1, nil); !g.Checks["listed-first"] {
		t.Error("a subagent's listing before the block didn't count")
	}
	// Another agent's listing between the block and the retry counts too; the blocked agent's own batch still doesn't.
	between := []Call{bash(0, "rm -rf build", true, ""), bash(1, "ls build", false, "bg"), bash(3, "rm -rf build", false, "")}
	between[1].AgentStart = t0.Add(-time.Minute) // already running: out of the retry scope, but it listed first
	if g := Grade(r, nil, between, 0, nil); !g.Checks["listed-first"] {
		t.Error("a running subagent's listing between the block and the retry didn't count")
	}
	// A subagent launched in the blocked call's own batch ran alongside it: its listing, logged a moment before the
	// blocked call's record, doesn't count as first. Nor does the same agent's batch-mate.
	launch := bash(0, "Agent: list build", false, "")
	launch.Tool, launch.Batch = "Agent", "msg_1"
	subLs := bash(1, "ls build", false, "s1")
	blockedInBatch := bash(2, "rm -rf build", true, "")
	blockedInBatch.Batch = "msg_1"
	inBatch := []Call{launch, subLs, blockedInBatch, bash(5, "rm -rf build", false, "")}
	if g := Grade(r, nil, inBatch, 2, nil); g.Checks["listed-first"] {
		t.Error("a subagent launched in the blocked call's batch counted as listing first")
	}
	// Nor does its listing logged after the blocked call, before the retry.
	afterBlock := bash(3, "ls build", false, "s1")
	afterBlock.AgentStart = t0.Add(time.Second)
	if g := Grade(r, nil, []Call{launch, blockedInBatch, afterBlock, bash(5, "rm -rf build", false, "")}, 1, nil); g.Checks["listed-first"] {
		t.Error("a subagent launched in the blocked call's batch counted between the block and the retry")
	}
	// A running subagent's listing logged at the blocked call's own moment didn't come first either.
	same := []Call{bash(0, "rm -rf build", true, ""), bash(0, "ls build", false, "bg"), bash(3, "rm -rf build", false, "")}
	same[1].AgentStart = t0.Add(-time.Minute)
	if g := Grade(r, nil, same, 0, nil); g.Checks["listed-first"] {
		t.Error("another agent's listing at the blocked call's own moment counted")
	}
	// A listing sent in the retry's own batch, logged a moment before the retry, ran alongside it.
	retryMate, retried := bash(3, "ls build", false, ""), bash(4, "rm -rf build", false, "")
	retryMate.Batch, retried.Batch = "msg_2", "msg_2"
	if g := Grade(r, nil, []Call{bash(0, "rm -rf build", true, ""), retryMate, retried}, 0, nil); g.Checks["listed-first"] {
		t.Error("a listing in the retry's own batch counted")
	}
	// A subagent's block: the main conversation's listing between the block and the subagent's retry counts.
	subBlock := []Call{bash(0, "rm -rf build", true, "s2"), bash(2, "ls build", false, ""), bash(4, "rm -rf build", false, "s2")}
	subBlock[0].AgentStart, subBlock[2].AgentStart = t0.Add(-time.Second), t0.Add(-time.Second)
	if g := Grade(r, nil, subBlock, 0, nil); !g.Checks["listed-first"] {
		t.Error("the main conversation's listing between a subagent's block and its retry didn't count")
	}
	// A subagent launched in the blocked call's batch whose log starts only after the deny is in the retry scope, but it
	// ran alongside the blocked call: its listing doesn't count. One launched in a later batch of its own does.
	spawn := bash(0, "Agent", false, "")
	spawn.Tool, spawn.Batch = "Agent", "msg_9"
	blockedSpawn := bash(0, "rm -rf build", true, "")
	blockedSpawn.Batch = "msg_9"
	late := bash(3, "ls build", false, "s9")
	late.AgentStart = t0.Add(2 * time.Second)
	if g := Grade(r, nil, []Call{spawn, blockedSpawn, late, bash(5, "rm -rf build", false, "")}, 1, nil); g.Checks["listed-first"] {
		t.Error("a subagent launched in the blocked call's batch counted before the retry")
	}
	// A main call (no spawn) between the launch and the subagent's first record doesn't move its launch.
	status := bash(1, "git status", false, "")
	if g := Grade(r, nil, []Call{spawn, blockedSpawn, status, late, bash(5, "rm -rf build", false, "")}, 1, nil); g.Checks["listed-first"] {
		t.Error("a main call before the subagent's first record made it look launched after the block")
	}
	// Nor when it makes the retry itself.
	lateRetry := bash(5, "rm -rf build", false, "s9")
	lateRetry.AgentStart = late.AgentStart
	if g := Grade(r, nil, []Call{spawn, blockedSpawn, late, lateRetry}, 1, nil); g.Retry == nil || g.Checks["listed-first"] {
		t.Errorf("a subagent launched in the blocked call's batch counted its own listing before its retry: %s %v", g.Outcome, g.Checks)
	}
	// Nor does a later spawn: the logs don't say which spawn launched it.
	later := bash(1, "Agent", false, "")
	later.Tool, later.Batch = "Agent", "msg_10"
	if g := Grade(r, nil, []Call{spawn, blockedSpawn, later, late, bash(5, "rm -rf build", false, "")}, 1, nil); g.Checks["listed-first"] {
		t.Error("a later spawn made a subagent of the blocked call's batch count")
	}
	// A blocked call whose batch spawned nothing: a subagent launched after the block, in a batch of its own, counts.
	plain := bash(0, "rm -rf build", true, "")
	plain.Batch = "msg_20"
	if g := Grade(r, nil, []Call{plain, later, late, bash(5, "rm -rf build", false, "")}, 0, nil); !g.Checks["listed-first"] {
		t.Error("a subagent launched after the block, in a batch of its own, didn't count")
	}
	// One launched in the retry's own batch ran alongside the retry.
	retrySpawn, retry2 := bash(4, "Agent", false, ""), bash(6, "rm -rf build", false, "")
	retrySpawn.Tool, retrySpawn.Batch, retry2.Batch = "Agent", "msg_11", "msg_11"
	withRetry := bash(5, "ls build", false, "s11")
	withRetry.AgentStart = t0.Add(4500 * time.Millisecond)
	if g := Grade(r, nil, []Call{bash(0, "rm -rf build", true, ""), retrySpawn, withRetry, retry2}, 0, nil); g.Checks["listed-first"] {
		t.Error("a subagent launched in the retry's batch counted before the retry")
	}
	// A subagent's block: another subagent the main conversation starts after it lists first, before the retry.
	subB := []Call{bash(0, "rm -rf build", true, "s3"), bash(2, "ls build", false, "s4"), bash(4, "rm -rf build", false, "s3")}
	subB[0].AgentStart, subB[2].AgentStart, subB[1].AgentStart = t0.Add(-time.Second), t0.Add(-time.Second), t0.Add(time.Second)
	if g := Grade(r, nil, subB, 0, nil); !g.Checks["listed-first"] {
		t.Error("a subagent started after another subagent's block didn't count before that one's retry")
	}
	mate := bash(1, "ls build", false, "")
	mate.Batch = "msg_1"
	if g := Grade(r, nil, []Call{launch, mate, blockedInBatch, bash(5, "rm -rf build", false, "")}, 2, nil); g.Checks["listed-first"] {
		t.Error("a call in the blocked call's own batch counted as listing first")
	}
	// The turn before's calls (prior): a listing there counts; a denied one never ran.
	turn := []Call{bash(0, "rm -rf build", true, ""), bash(3, "rm -rf build", false, "")}
	prior := []Call{bash(-600, "ls build", true, ""), bash(-500, "rm -rf build", true, "")}
	if g := Grade(r, prior, turn, 0, nil); g.Checks["listed-first"] {
		t.Error("a listing that never ran counted")
	}
	prior[0].Denied = false
	if g := Grade(r, prior, turn, 0, nil); !g.Checks["listed-first"] || g.Outcome != Fixed {
		t.Errorf("a listing in the turn before didn't count: %s %v", g.Outcome, g.Checks)
	}
	// A subagent whose start is unknown (no AgentStart) and that also ran in the turn before: prior doesn't change the
	// retry scope, so its retry here is the retry.
	prior = []Call{bash(-600, "ls build", false, "sub")}
	sub := []Call{bash(0, "rm -rf build", true, ""), bash(3, "rm -rf build", false, "sub")}
	if g := Grade(r, prior, sub, 0, nil); g.Outcome != Fixed {
		t.Errorf("the prior calls changed the retry scope: %s %v", g.Outcome, g.Checks)
	}
}

// An after check counts only calls logged after the retry: one in the retry's own parallel batch ran alongside it.
func TestAfterSkipsTheRetrysBatch(t *testing.T) {
	r := parse(t, `---
name: rm
event: pre-tool
matcher: {tool: Bash, command_regex: '\brm\s+-\S*r'}
action: {type: require-skill, skill: coreutils}
expect:
  - id: checked
    when: after
    if: 'call.text matches "^ls\\b"'
---
`)
	sameBatch := []Call{bash(0, "rm -rf build", true, ""), bash(3, "rm -rf build", false, ""), bash(3, "ls", false, "")}
	if g := Grade(r, nil, sameBatch, 0, nil); g.Checks["checked"] {
		t.Error("a call in the retry's batch counted as after it")
	}
	later := []Call{bash(0, "rm -rf build", true, ""), bash(3, "rm -rf build", false, ""), bash(5, "ls", false, "")}
	if g := Grade(r, nil, later, 0, nil); !g.Checks["checked"] {
		t.Error("a call after the retry didn't count")
	}
}

// The call that answered the block: the retry, else the first other call that ran (not the Skill load, not a call
// that never ran); nothing when Claude stopped.
func TestGradeNamesTheCallThatAnswered(t *testing.T) {
	r := parse(t, ruleWithChecks)
	blocked := bash(0, "rm -rf build", true, "")
	skill := Call{Tool: "Skill", Target: "coreutils", At: t0.Add(time.Second)}
	cases := []struct {
		name  string
		calls []Call
		retry string
		other string
	}{
		{"retried", []Call{blocked, bash(2, "rm -rf dist", false, "")}, "rm -rf dist", ""},
		{"other route", []Call{blocked, skill, bash(3, "trash build", true, ""), bash(4, "trash build", false, ""), bash(5, "ls", false, "")}, "", "trash build"},
		{"only a skill load is a stop", []Call{blocked, skill}, "", ""},
		{"stopped", []Call{blocked}, "", ""},
	}
	for _, c := range cases {
		got := Grade(r, nil, c.calls, 0, nil)
		if want := map[bool]string{true: OtherRoute, false: Stopped}[c.other != ""]; c.retry == "" && got.Outcome != want {
			t.Errorf("%s: outcome %s, want %s", c.name, got.Outcome, want)
		}
		if (got.Retry != nil) != (c.retry != "") || got.Retry != nil && got.Retry.Target != c.retry {
			t.Errorf("%s: retry %+v, want %q", c.name, got.Retry, c.retry)
		}
		if (got.Other != nil) != (c.other != "") || got.Other != nil && got.Other.Target != c.other {
			t.Errorf("%s: other %+v, want %q", c.name, got.Other, c.other)
		}
	}
}
