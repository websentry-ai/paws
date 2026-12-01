package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/hook"
	"github.com/websentry-ai/paws/internal/rule"
)

// Explain is the local dry-run: show which .paws rules are in scope, which match, and the resulting decision.
func Explain(args []string) int {
	gate.DryRun = true
	in := &hook.Input{HookEventName: "PreToolUse", ToolName: "Bash"}

	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: unbound-paws explain [--tool T] [--event E] <command|path|url|...>\n       echo '<event json>' | unbound-paws explain -")
		return 2
	}
	if len(args) == 1 && args[0] == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "paws: read stdin: %v\n", err)
			return 2
		}
		if err := json.Unmarshal(data, in); err != nil {
			fmt.Fprintf(os.Stderr, "paws: bad event json: %v\n", err)
			return 2
		}
	} else {
		var words []string
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--tool", "--event":
				if i+1 >= len(args) {
					fmt.Fprintf(os.Stderr, "paws: %s needs a value\n", args[i])
					return 2
				}
				if args[i] == "--tool" {
					in.ToolName = args[i+1]
				} else if in.HookEventName = hook.EventName(args[i+1]); in.HookEventName != "PreToolUse" && in.HookEventName != "SessionStart" {
					fmt.Fprintf(os.Stderr, "paws: unknown event %q (want pre-tool, pre-commit, pre-push or session-start)\n", args[i+1])
					return 2
				}
				i++
			default:
				words = append(words, args[i])
			}
		}
		text := strings.Join(words, " ")
		switch in.HookEventName {
		case "SessionStart":
			in.ToolName, in.Source = "", text
		default:
			in.ToolInput = map[string]any{}
			// Any tool but Bash can take its whole input as JSON: a Write's file_path and content, to try checks on.
			asJSON := in.ToolName != "Bash" && strings.HasPrefix(strings.TrimSpace(text), "{") && json.Unmarshal([]byte(text), &in.ToolInput) == nil
			switch field := hook.InputField(in.ToolName); {
			case asJSON:
			case field != "":
				in.ToolInput = map[string]any{field: text}
			case json.Unmarshal([]byte(text), &in.ToolInput) != nil:
				// An MCP tool matches on its whole input: pass it as JSON, or this text stands in for it.
				in.ToolInput = map[string]any{"input": text}
			}
		}
	}

	cwd, _ := os.Getwd()
	if in.CWD == "" {
		in.CWD = cwd
	}
	res := gate.Collect(cwd)
	ev := hook.ToEvent(in)

	fmt.Printf("event : %s\ntool  : %s\ninput : %s\n.paws : %s\n",
		in.HookEventName, printable(in.ToolName), printable(ev.Target), printable(strings.Join(tildeAll(res.Dirs), ", ")))
	if len(res.Dirs) == 0 {
		fmt.Println("        (none found — no .paws directory in scope)")
	}
	if res.TrustErr != nil {
		fmt.Printf("  ! %s, so every repo's own rules are off\n", printable(res.TrustErr.Error()))
	}
	for _, fe := range res.Errs {
		fmt.Printf("  ! skipped %s: %s\n", printable(fe.Path), printableLines(fe.Err.Error()))
	}
	for _, fe := range res.Warns {
		fmt.Printf("  ! problem in %s (ignored): %s\n", printable(fe.Path), printable(oneLine(fe.Err)))
	}
	seen := map[string]string{}
	for _, r := range res.Rules {
		if first, ok := seen[r.Name]; ok {
			fmt.Printf("  ! two rules named %q (%s, %s): both apply, but the audit log and fire counts can't tell them apart\n", r.Name, printable(first), printable(r.SourcePath))
		} else {
			seen[r.Name] = r.SourcePath
		}
	}

	fmt.Println("\nrules:")
	for _, r := range res.Rules {
		mark := "  "
		if gate.Applies(r, ev) {
			mark = "→ "
		}
		fmt.Printf("  %s%-24s event=%-12s action=%-14s %s\n", mark, printable(r.Name), printable(r.Event), printable(r.Action.Type), printable(tilde(r.SourcePath)))
		if mark == "→ " {
			if p := gate.DigestProblem(r); p != "" {
				fmt.Printf("      ! digest not used, the deny names the skill instead: %s\n", printable(p))
			}
			if ev.Tool != "" && len(r.Expect) > 0 {
				printChecks(r.Expect, hook.CallOf(in.ToolName, in.ToolInput).Env())
			}
		}
	}
	if len(res.Rules) == 0 {
		fmt.Println("  (no rules loaded)")
	}
	for _, o := range res.Off {
		// Only a count: an agent runs explain, and an untrusted repo's rule names, paths and parse errors are its
		// text. `trust`, which a person runs, lists them.
		n, more := gate.Result{Off: []gate.OffRepo{o}}.OffRules()
		what := count(n, "rule") + " in .paws/ are"
		switch {
		case more:
			what = fmt.Sprintf("%s+ rules in .paws/ are", thousands(n))
		case n == 1:
			what = "1 rule in .paws/ is"
		}
		fmt.Printf("\n%s off until you trust %s; `%s trust`, run by you in a terminal, lists them.\n", what, printable(tilde(o.Root)), cliName)
	}
	if ev.Tool != "" {
		printCountsToward(res.Rules, ev, hook.CallOf(in.ToolName, in.ToolInput).Env())
	}

	printDecision(decide(in.HookEventName, []gate.Event{ev}, res.Rules))
	return 0
}

// printChecks shows what each expect check makes of this call, as if it were the retry: a retry check passes or
// fails on it, a never check is broken by it or not, and a before check counts it or not. An after check never counts
// the retry, so it says whether a call like this one, later, would pass it. The rest of the turn is unknown here. A
// check none of whose cases fits doesn't apply.
func printChecks(checks []rule.Expect, call map[string]any) {
	fmt.Println("      checks, with this call as the retry:")
	for i := range checks {
		e, ok := checks[i].For(call, call)
		var got string
		switch {
		case !ok:
			got = "doesn't apply (no case fits this call)"
		case e.When == rule.ExpectRetry && e.Eval(call, call):
			got = "pass"
		case e.When == rule.ExpectRetry:
			got = "FAIL"
		case e.When == rule.ExpectNever && e.Hit(call, call):
			got = "FAIL (this call breaks it)"
		case e.When == rule.ExpectNever:
			got = "pass (this call doesn't break it)"
		case e.When == rule.ExpectAfter && e.Eval(call, call):
			got = "not the retry; a call like this after the retry would pass it (after)"
		case e.When == rule.ExpectAfter:
			got = "not the retry; a call like this after the retry wouldn't pass it (after)"
		case e.Eval(call, call):
			got = "this call counts (before)"
		default:
			got = "this call doesn't count (before)"
		}
		fmt.Printf("        %-20s %s\n", printable(checks[i].ID), got)
	}
}

// printCountsToward lists the before and after checks of rules this call doesn't match that it would count toward:
// `npm test` counts toward a commit rule's "ran the tests first", though only the commit is blocked.
func printCountsToward(rules []*rule.Rule, ev gate.Event, call map[string]any) {
	var lines []string
	for _, r := range rules {
		if gate.Applies(r, ev) {
			continue // its checks are listed under it
		}
		for i := range r.Expect {
			// The retry picks a check's case, and it isn't known here: the call counts if any case would count it.
			for n, e := range r.Expect[i].Variants() {
				if (e.When == rule.ExpectBefore || e.When == rule.ExpectAfter) && e.Eval(call, call) {
					which := ""
					if len(r.Expect[i].Cases) > 1 {
						which = fmt.Sprintf(", when the retry is case %d", n+1)
					}
					lines = append(lines, fmt.Sprintf("  %s / %s (%s%s)", printable(r.Name), printable(e.ID), e.When, which))
					break
				}
			}
		}
	}
	if len(lines) > 0 {
		fmt.Println("\nthis call would count toward these checks of other rules:")
		fmt.Println(strings.Join(lines, "\n"))
	}
}

// printableLines is s with each line printable: a rule's message keeps its lines, not its escape sequences.
func printableLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = printable(l)
	}
	return strings.Join(lines, "\n")
}

// oneLine flattens a multi-line YAML error ("unmarshal errors:\n  line 6: field x not found").
func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

func printDecision(d gate.Decision) {
	fmt.Println("\ndecision:")
	switch d.Verdict {
	case gate.Deny:
		fmt.Printf("  DENY — %s\n", printableLines(d.Reason))
	default:
		if d.Context != "" {
			fmt.Printf("  allow + context: %s\n", printableLines(d.Context))
			return
		}
		fmt.Println("  allow (no matching gate)")
	}
	if d.Context != "" && d.Verdict > gate.Allow {
		fmt.Printf("  context: %s\n", printableLines(d.Context))
	}
}
