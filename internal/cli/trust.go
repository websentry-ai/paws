package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/rule"
)

// agentMarkers are environment variables an agent harness sets in the commands its agent runs: Claude Code sets
// CLAUDECODE=1, Codex sets CODEX_THREAD_ID (and CODEX_SANDBOX inside its sandbox).
var agentMarkers = []string{"CLAUDECODE", "CODEX_THREAD_ID", "CODEX_SANDBOX"}

// agentEnv is the first agent marker set in the environment, "" when none is: paws runs from an agent's command.
func agentEnv() string {
	for _, k := range agentMarkers {
		if os.Getenv(k) != "" {
			return k
		}
	}
	return ""
}

// byPerson reports whether a person runs paws in a terminal: stdin and stdout are a terminal, and no agent's
// marker is set. It is a speed bump, not a boundary: an agent with a shell can fake a terminal or edit the file.
func byPerson() bool { return interactive() && agentEnv() == "" }

// Trust is `paws trust [path]`: list the repo's own rules, ask, and turn them on.
func Trust(args []string) int {
	path, ok := trustPath(args)
	if !ok {
		fmt.Fprintln(os.Stderr, "usage: unbound-paws trust [path]")
		return 2
	}
	if k := agentEnv(); k != "" {
		fmt.Fprintf(os.Stderr, "paws: %s is set, so an agent runs this. Trusting a repo turns on its rules: run `%s trust` yourself, in your terminal.\n", k, cliName)
		return 1
	}
	if !interactive() {
		fmt.Fprintf(os.Stderr, "paws: `%s trust` asks you to confirm: run it in a terminal.\n", cliName)
		return 1
	}
	t := gate.LoadTrusted()
	var roots []string // the roots this trust turns on
	for _, r := range trustRoots(path, gate.Collect(path)) {
		if !t.Has(r) {
			roots = append(roots, r)
		}
	}
	if len(roots) == 0 {
		fmt.Printf("%s is already trusted: its rules in .paws/ run.\n", printable(tilde(gate.TrustRootAt(path))))
		return 0
	}
	// Every rule the trust turns on, in every .paws folder of the repo: not only the ones in scope here.
	n, err := trustListing(roots, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v; nothing trusted.\n", err)
		return 1
	}
	if n == 0 {
		fmt.Printf("%s has no rules in .paws/ yet.\n\n", printable(tilde(roots[0])))
	}
	yes, err := askTrust()
	if err != nil {
		fmt.Fprintln(os.Stderr, "paws: no answer; nothing trusted.")
		return 1
	}
	if !yes {
		fmt.Println("Nothing trusted.")
		return 0
	}
	if err := setTrust(roots, true); err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	for _, r := range roots {
		fmt.Printf("Trusted %s: its rules in .paws/ run from the next tool call.\n", printable(tilde(r)))
	}
	return 0
}

// trustListing prints every rule that trusting roots turns on, but those chosen says the person just chose, and
// returns how many rule files it printed. It fails when a repo's listing is incomplete (a folder it can't read, or too
// many folders): a trust never goes ahead on a partial listing.
func trustListing(roots []string, chosen func(path string) bool) (int, error) {
	total, notes := 0, []string(nil)
	defer func() { fmt.Print(strings.Join(notes, "")) }() // after every root's rules, before the question
	for _, root := range roots {
		o, err := gate.RootRules(root)
		if err != nil { // an incomplete listing: a rule it couldn't show might run later, so never trust on it
			return total, fmt.Errorf("%s, so not every rule this trust turns on can be shown", printable(err.Error()))
		}
		if chosen != nil {
			o.Rules = slices.DeleteFunc(o.Rules, func(r *rule.Rule) bool { return chosen(r.SourcePath) })
			o.Errs = slices.DeleteFunc(o.Errs, func(fe gate.FileError) bool { return chosen(fe.Path) })
		}
		notes = append(notes, nestedNote(o))
		if o.Files() == 0 {
			continue
		}
		total += o.Files()
		fmt.Printf("%s has %s in .paws/ that paws runs only once you trust this repo:\n", printable(tilde(o.Root)), count(o.Files(), "rule"))
		for _, r := range o.Rules {
			fmt.Println()
			for _, l := range describeRule(r, o.Root) {
				fmt.Println("  " + l)
			}
		}
		for _, fe := range o.Errs {
			fmt.Printf("\n  ! %s doesn't parse, so it won't run: %s\n", printable(relTo(o.Root, fe.Path)), printable(oneLine(fe.Err)))
		}
		fmt.Println()
	}
	return total, nil
}

// nestedNote says which nested repos a listing of root left out: their rules need their own trust.
func nestedNote(o gate.OffRepo) string {
	if len(o.Nested) == 0 {
		return ""
	}
	var names []string
	for _, n := range o.Nested[:min(5, len(o.Nested))] {
		names = append(names, printable(relTo(o.Root, n)))
	}
	more := ""
	if len(o.Nested) > 5 {
		more = fmt.Sprintf(" and %d more", len(o.Nested)-5)
	}
	return fmt.Sprintf("Not listed: %s nested in %s (%s%s). Each is its own repo: trust it there to turn its rules on.\n",
		count(len(o.Nested), "repo"), printable(tilde(o.Root)), strings.Join(names, ", "), more)
}

// askTrust says what trust does and asks y/N on stdin; err when no answer comes.
func askTrust() (bool, error) {
	fmt.Println("A trusted repo's rules can block the agent's tool calls and add text to its context. Later changes to")
	fmt.Println("them run without asking again; `" + cliName + " untrust` turns them off.")
	fmt.Print("\nTrust this repo's rules? [y/N] ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		fmt.Println()
		return false, err
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes", nil
}

// trustOnSetup trusts root for a person setting paws up in it (init, add --project): at once when the repo has no
// rules but those the person just chose (chosen, may be nil), else after the same listing and y/N as trust. On no,
// or a repo too big to list, the rules stay off and it says how to trust them later.
func trustOnSetup(root string, chosen func(path string) bool) {
	if gate.LoadTrusted().Has(root) {
		return
	}
	fmt.Println()
	n, err := trustListing([]string{root}, chosen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
	}
	if n > 0 && err == nil {
		yes, aerr := askTrust()
		err = aerr
		if aerr == nil && !yes {
			err = errCancelled
		}
	}
	if err != nil {
		fmt.Printf("This repo's rules stay off until you trust it: run `%s trust` in your terminal.\n", cliName)
		return
	}
	if err := setTrust([]string{root}, true); err != nil {
		fmt.Fprintf(os.Stderr, "paws: trust %s: %v\n", tilde(root), err)
		return
	}
	fmt.Printf("Trusted this repo's own rules (.paws/ in %s). `%s untrust` turns them off.\n", printable(tilde(root)), cliName)
}

// Untrust is `paws untrust [path]`: turn the repo's own rules off again.
func Untrust(args []string) int {
	path, ok := trustPath(args)
	if !ok {
		fmt.Fprintln(os.Stderr, "usage: unbound-paws untrust [path]")
		return 2
	}
	if k := agentEnv(); k != "" {
		fmt.Fprintf(os.Stderr, "paws: %s is set, so an agent runs this. Untrusting a repo turns off its rules: run `%s untrust` yourself, in your terminal.\n", k, cliName)
		return 1
	}
	if !interactive() {
		fmt.Fprintf(os.Stderr, "paws: `%s untrust` turns a repo's rules off: run it in a terminal.\n", cliName)
		return 1
	}
	// Every trusted root whose rules apply here: the repo's, and outside a repo each folder above with a trusted .paws.
	t, err := gate.ReadTrusted()
	if err != nil { // never "already off" on a file paws can't read: say so, as setTrust does
		fmt.Fprintf(os.Stderr, "paws: %v; fix or delete it, then run `%s untrust` again\n", printable(err.Error()), cliName)
		return 1
	}
	res := gate.Collect(path)
	var had []string
	for _, r := range append(trustRoots(path, res), res.Trusted...) {
		if t.Has(r) && !slices.Contains(had, r) {
			had = append(had, r)
		}
	}
	if len(had) == 0 {
		fmt.Println("This repo isn't trusted: its rules in .paws/ are already off.")
		return 0
	}
	if err := setTrust(had, false); err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	for _, r := range had {
		o, _ := gate.RootRules(r)
		fmt.Printf("Untrusted %s: paws no longer runs its %s in .paws/.\n", printable(tilde(r)), count(o.Files(), "rule"))
	}
	return 0
}

// trustPath is trust's folder argument, cwd when there is none.
func trustPath(args []string) (string, bool) {
	switch {
	case len(args) > 1 || len(args) == 1 && strings.HasPrefix(args[0], "-"):
		return "", false
	case len(args) == 1:
		abs, err := filepath.Abs(args[0])
		if st, serr := os.Stat(abs); err != nil || serr != nil || !st.IsDir() {
			// Say what's wrong with the path, not just the usage line.
			fmt.Fprintf(os.Stderr, "paws: %s is not a folder\n", printable(args[0]))
			return "", false
		}
		return abs, true
	}
	cwd, _ := os.Getwd()
	return cwd, true
}

// trustRoots are the repo's own trust root, then those of the untrusted .paws folders in scope at path: trusting a
// repo with no rules yet trusts the rules it gets later.
func trustRoots(path string, res gate.Result) []string {
	roots := []string{gate.TrustRootAt(path)}
	for _, o := range res.Off {
		if !slices.Contains(roots, o.Root) {
			roots = append(roots, o.Root)
		}
	}
	return roots
}

// setTrust adds or removes roots in the trust file, a 0600 file in the 0700 user dir. It holds trustLock while it
// reads and rewrites the file, so two trust or untrust runs can't lose each other's change, and writes a temp file
// renamed over the old one, so a hook reading meanwhile sees the old file or the new one, never half of one. A file
// that doesn't read is never overwritten: the person fixes or deletes it.
func setTrust(roots []string, on bool) error {
	path := gate.TrustFile()
	if path == "" {
		return fmt.Errorf("no home directory for %s; set PAWS_HOME", "trusted.json")
	}
	unlock, err := trustLock(path)
	if err != nil {
		return err
	}
	defer unlock()
	t, err := gate.ReadTrusted()
	if err != nil {
		return fmt.Errorf("%v; fix or delete it, then run `%s trust` again", err, cliName)
	}
	for _, r := range roots {
		switch {
		case on && !t.Has(r):
			t.Repos = append(t.Repos, r)
		case !on:
			t.Repos = slices.DeleteFunc(t.Repos, func(x string) bool { return x == r })
		}
	}
	slices.Sort(t.Repos)
	if t.Repos == nil {
		t.Repos = []string{}
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(data, '\n'), 0o600)
}

// trustLockStale is the age past which the trust file's lock is taken to be left by a run that died: a live run
// holds it for a read and a rename.
const trustLockStale = 30 * time.Second

// trustLock takes <trust file>.lock (see createLock), waiting up to 5 s for another trust or untrust to finish.
func trustLock(path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	unlock, ok := createLock(path+".lock", trustLockStale, 100, 50*time.Millisecond)
	if !ok {
		return nil, fmt.Errorf("%s is busy: another trust or untrust is running; try again", path)
	}
	return unlock, nil
}

// createLock takes the lock at path by creating the file, which only one process can do. (A lock file, not flock:
// paws builds for Windows too.) It tries up to tries times, pause apart, and takes over a lock older than stale, left
// by a run that died. ok is false when another process still holds it.
func createLock(path string, stale time.Duration, tries int, pause time.Duration) (unlock func(), ok bool) {
	for i := 0; i < tries; i++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }, true
		}
		if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) > stale {
			os.Remove(path)
			continue
		}
		time.Sleep(pause)
	}
	return nil, false
}

// describeRule is what trust shows of one rule, every value printable: a rule's text is the repo's, not paws's.
func describeRule(r *rule.Rule, root string) []string {
	lines := []string{printable(r.Name) + "  (" + printable(relTo(root, r.SourcePath)) + ")",
		"  event:   " + printable(r.Event)}
	var m []string
	for _, kv := range [][2]string{{"tool", r.Matcher.Tool}, {"command_regex", r.Matcher.CommandRegex},
		{"file_glob", r.Matcher.FileGlob}, {"mcp_action", r.Matcher.MCPAction}} {
		if kv[1] != "" {
			m = append(m, kv[0]+"="+printable(kv[1]))
		}
	}
	if len(m) > 0 {
		lines = append(lines, "  matcher: "+strings.Join(m, " "))
	}
	lines = append(lines, "  action:  "+printable(r.Action.Type)+" "+printable(r.Action.Skill))
	if r.Action.DenyMessage != "" {
		lines = append(lines, "  deny message: "+printable(strings.ReplaceAll(r.Action.DenyMessage, "\n", " ")))
	}
	if r.Action.Message != "" {
		lines = append(lines, "  message: "+printable(strings.ReplaceAll(r.Action.Message, "\n", " ")))
	}
	if r.Action.OnMiss == rule.OnMissDigest {
		lines = append(lines, "  digest:  "+printable(r.Action.Digest)+" (a deny hands the agent this text in place of the deny message):")
		text, problem := gate.Digest(r)
		switch {
		case problem != "":
			lines = append(lines, "    ! can't be used now ("+printable(problem)+"); the deny names the skill until it can")
		default:
			shown, cut := capRunes(text, maxDigestShown)
			for _, l := range strings.Split(shown, "\n") {
				lines = append(lines, "    | "+printable(l))
			}
			if cut > 0 {
				lines = append(lines, fmt.Sprintf("    ... %d more characters not shown; the agent gets them all (%s)", cut, printable(relTo(filepath.Dir(r.SourcePath), filepath.Join(filepath.Dir(r.SourcePath), r.Action.Digest)))))
			}
		}
	}
	return lines
}

// maxDigestShown is how much of a digest trust prints.
const maxDigestShown = 2000

// capRunes is s cut to max runes, and how many runes were cut.
func capRunes(s string, max int) (string, int) {
	r := []rune(s)
	if len(r) <= max {
		return s, 0
	}
	return string(r[:max]), len(r) - max
}

// relTo is p relative to root when it is inside it, else p with ~.
func relTo(root, p string) string {
	if rel, err := filepath.Rel(root, gate.RealPath(p)); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return tilde(p)
}

// offNotice is the one line a session start shows the user when repos in scope have rules that are off; "" when
// none are. It names no rule: a rule's text is the repo's.
func offNotice(res gate.Result) string {
	n, more := res.OffRules()
	if n == 0 && !more {
		return ""
	}
	rules, verb := count(n, "rule"), "are"
	switch {
	case more && n == 0: // it stopped counting before it found one: there may be any number further in
		rules = ""
	case more: // it stopped counting: at least n
		rules = fmt.Sprintf("%s+ rules", thousands(n))
	case n == 1:
		verb = "is"
	}
	msg := fmt.Sprintf("paws: this repo has %s that %s off until you trust it. Run `%s trust` in your terminal.", rules, verb, cliName)
	if rules == "" {
		msg = fmt.Sprintf("paws: this repo's .paws folder is too large to count; its rules are off until you trust it. Run `%s trust` in your terminal.", cliName)
	}
	if res.TrustErr != nil {
		msg += "\npaws: " + printable(res.TrustErr.Error()) + ", so every repo's own rules are off; fix or delete it, then run `" + cliName + " trust`."
	}
	return msg
}

// thousands is n with a comma between each group of three digits: 1,000.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// trustReason is the deny for an agent's command that runs paws trust or untrust.
const trustReason = "paws: only the user turns a repo's own rules on or off. Ask them to run `" + cliName + " trust` (or untrust) in their terminal."

// pawsWord is paws or unbound-paws as a word of its own (not a folder in a path, not part of a longer name);
// trustWord is trust or untrust as a word.
var (
	pawsWord  = regexp.MustCompile(`(?i)(?:^|[^\w./-])(?:unbound-)?paws(?:\.exe)?(?:@\S*)?(?:$|[^\w./-])`)
	trustWord = regexp.MustCompile(`(?i)\b(?:un)?trust\b`)
)

// updateReason is the deny for an agent's command that runs paws update.
const updateReason = "paws: only the user updates paws, since it gates the agent. Ask them to run `" + cliName + " update` in their terminal."

// runsUpdate reports whether a Bash command runs `paws update`: a command whose program is paws or unbound-paws (a
// path to it, npx with a version, a variable when the line names paws) with update among its arguments, read with the
// shell parser, so quoted text that only mentions it (echo 'paws update', a commit message) doesn't count. It looks
// through sudo, env, script and the like, and inside sh -c and eval. A line the parser can't read counts when it
// names paws and update.
func runsUpdate(command string) bool {
	f, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return pawsWord.MatchString(command) && regexp.MustCompile(`\bupdate\b`).MatchString(command)
	}
	found := false
	var visit func(node syntax.Node, depth int)
	visit = func(node syntax.Node, depth int) {
		syntax.Walk(node, func(n syntax.Node) bool {
			x, ok := n.(*syntax.CallExpr)
			if !ok || found {
				return !found
			}
			args := make([]string, len(x.Args))
			for i, a := range x.Args {
				args[i] = wordText(a)
			}
			args, _ = unwrap(args)
			if len(args) == 0 {
				return true
			}
			// update after a paws word anywhere in the command: paws itself, or a launcher that runs it (npx, npm exec,
			// pnpm dlx, xargs, find -exec). A variable as the program counts when the line names paws, and a variable
			// as an argument counts as update when the line has that word.
			names := pawsWord.MatchString(command)
			mentions := regexp.MustCompile(`\bupdate\b`).MatchString(command)
			isUpdate := func(a string) bool { return a == "update" || strings.HasPrefix(a, "$") && mentions }
			launcher := slices.Contains([]string{"npx", "bunx", "pnpx", "npm", "pnpm", "yarn", "bun", "xargs", "find", "parallel"}, filepath.Base(args[0]))
			for i, a := range args {
				if i > 0 && !launcher {
					break // only a launcher runs a later word as a program: `echo unbound-paws update` prints it
				}
				if runsPaws(a) || i == 0 && strings.HasPrefix(a, "$") && names {
					// xargs takes paws's arguments from its input (echo update | xargs unbound-paws).
					if slices.ContainsFunc(args[i+1:], isUpdate) || filepath.Base(args[0]) == "xargs" && mentions {
						found = true
						return false
					}
				}
			}
			switch base := filepath.Base(args[0]); {
			case depth < 4 && len(args) > 1 && (base == "sh" || base == "bash" || base == "zsh" || base == "dash" || base == "ksh" || base == "script"):
				// sh -c, -lc and the like; script -c (Linux), and BSD script's `script [-q] file command...`.
				for i, a := range args[1 : len(args)-1] {
					if len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsRune(a, 'c') {
						if nested, err := syntax.NewParser().Parse(strings.NewReader(args[i+2]), ""); err == nil {
							visit(nested, depth+1)
						}
					}
				}
				if base == "script" {
					ops := operands(args[1:])
					if len(ops) > 1 {
						if nested, err := syntax.NewParser().Parse(strings.NewReader(strings.Join(ops[1:], " ")), ""); err == nil {
							visit(nested, depth+1)
						}
					}
				}
			case base == "eval" && depth < 4:
				if nested, err := syntax.NewParser().Parse(strings.NewReader(strings.Join(args[1:], " ")), ""); err == nil {
					visit(nested, depth+1)
				}
			}
			return !found
		})
	}
	visit(f, 0)
	return found
}

// runsTrust reports whether a Bash command may run `paws trust` or `paws untrust`, however it is wrapped (env, script,
// npx, a variable): any command with paws and trust as words, and any where trust follows a paws or unbound-paws
// command (a path to it included). Broad on purpose: a command that only mentions both is denied too.
func runsTrust(command string) bool {
	if pawsWord.MatchString(command) && trustWord.MatchString(command) {
		return true
	}
	for _, c := range rule.Commands(command) {
		w := strings.Fields(c)
		for i, x := range w {
			if !runsPaws(x) {
				continue
			}
			for _, y := range w[i+1:] {
				if y = strings.Trim(y, `'"`); y == "trust" || y == "untrust" {
					return true
				}
			}
		}
	}
	return false
}

// runsPaws reports whether a word runs paws: paws or unbound-paws, a path to either, or a versioned npx name.
func runsPaws(word string) bool {
	b := strings.ToLower(filepath.Base(strings.Trim(word, `'"`)))
	b, _, _ = strings.Cut(b, "@")
	b = strings.TrimSuffix(b, ".exe")
	return b == "paws" || b == cliName
}

// shellWrites is what a Bash command writes, read with the shell parser paws uses for rules: the target of each
// output redirect, the files of tee, truncate and sed or perl -i, dd's of=, and the destination (last argument) of cp,
// mv, ln, install and rsync, also through sudo, env and the like, and inside sh -c or eval. A word comes back
// unquoted, with any variable as $NAME. moves reports a cd or pushd, after which a relative path can't be placed.
// parsed is false when the command doesn't parse.
func shellWrites(command string) (words []string, moves, parsed bool) {
	f, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, false, false
	}
	var visit func(node syntax.Node, depth int)
	visit = func(node syntax.Node, depth int) {
		syntax.Walk(node, func(n syntax.Node) bool {
			switch x := n.(type) {
			case *syntax.Stmt:
				for _, r := range x.Redirs {
					switch r.Op {
					case syntax.RdrOut, syntax.AppOut, syntax.RdrAll, syntax.AppAll, syntax.RdrClob, syntax.RdrInOut:
						if r.Word != nil {
							words = append(words, wordText(r.Word))
						}
					}
				}
			case *syntax.CallExpr:
				args := make([]string, len(x.Args))
				for i, a := range x.Args {
					args[i] = wordText(a)
				}
				var chdir bool
				if args, chdir = unwrap(args); chdir {
					moves = true
				}
				if len(args) == 0 {
					return true
				}
				switch filepath.Base(args[0]) {
				case "cd", "pushd":
					moves = true
				case "tee", "truncate":
					words = append(words, operands(args[1:])...)
				case "sed", "perl", "gsed":
					if slices.ContainsFunc(args[1:], func(a string) bool {
						return a == "--in-place" || strings.HasPrefix(a, "--in-place=") || inPlace.MatchString(a)
					}) {
						words = append(words, operands(args[1:])...)
					}
				case "dd":
					for _, a := range args[1:] {
						if v, ok := strings.CutPrefix(a, "of="); ok {
							words = append(words, v)
						}
					}
				case "cp", "ln", "install", "rsync", "mv":
					words = append(words, copyTargets(args[1:])...)
					if filepath.Base(args[0]) == "mv" {
						// Moving the list away empties it, as untrust would: the sources count too.
						words = append(words, operands(args[1:])...)
					}
				case "rm", "unlink", "shred":
					words = append(words, operands(args[1:])...)
				case "sh", "bash", "zsh", "dash", "ksh":
					for i, a := range args[:len(args)-1] {
						if i > 0 && len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.ContainsRune(a, 'c') && depth < 4 { // -c, -lc, -ec
							if nested, err := syntax.NewParser().Parse(strings.NewReader(args[i+1]), ""); err == nil {
								visit(nested, depth+1)
							}
						}
					}
				case "eval":
					if nested, err := syntax.NewParser().Parse(strings.NewReader(strings.Join(args[1:], " ")), ""); err == nil && depth < 4 {
						visit(nested, depth+1)
					}
				}
			}
			return true
		})
	}
	visit(f, 0)
	return words, moves, true
}

// inPlace is a short flag group with -i in it (sed -i, perl -pi).
var inPlace = regexp.MustCompile(`^-[a-zA-Z]*i`)

// wrapperFlags are the commands that run another one, each with its flags that take a value (sudo -u root).
var wrapperFlags = map[string]string{
	"sudo": "ughpCDrtUT", "doas": "uC", "env": "uC", "nice": "n", "time": "o", "timeout": "sk",
	"command": "", "exec": "a", "nohup": "", "stdbuf": "ioe", "ionice": "cnp",
}

// unwrap drops the commands that run another one (sudo, env, nice and the like), with their flags, the flags'
// values and env's NAME=value. chdir reports a wrapper that changes folder first (env -C, sudo -D), as a cd does.
func unwrap(args []string) (_ []string, chdir bool) {
	for len(args) > 0 {
		takes, ok := wrapperFlags[filepath.Base(args[0])]
		if !ok {
			return args, chdir
		}
		wrapper := filepath.Base(args[0])
		args = args[1:]
		for len(args) > 0 && (strings.HasPrefix(args[0], "-") || wrapper == "env" && strings.Contains(args[0], "=")) {
			f := args[0]
			args = args[1:]
			// env -S 'cmd args': the string is the command to run, split into words.
			if wrapper == "env" && (f == "-S" || strings.HasPrefix(f, "--split-string")) {
				s, ok := strings.CutPrefix(f, "--split-string=")
				if !ok && len(args) > 0 {
					s, args = args[0], args[1:]
				}
				args = append(strings.Fields(s), args...)
				break
			}
			if wrapper == "env" && (f == "-C" || strings.HasPrefix(f, "--chdir")) || wrapper == "sudo" && (f == "-D" || strings.HasPrefix(f, "--chdir")) {
				chdir = true
			}
			if len(f) == 2 && f[0] == '-' && strings.IndexByte(takes, f[1]) >= 0 && len(args) > 0 {
				args = args[1:] // the flag's value
			}
		}
		if wrapper == "timeout" && len(args) > 0 {
			args = args[1:] // the duration
		}
	}
	return args, chdir
}

// copyTargets are the paths a cp, mv, ln, install or rsync writes: the destination, and when it is a folder (or
// named by -t), each source's name inside it. A destination that isn't a folder never resolves to the trust file
// with a name added, so both are offered.
func copyTargets(args []string) []string {
	var dir string
	var ops []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case (a == "-t" || a == "--target-directory") && i+1 < len(args):
			dir = args[i+1]
			i++
		case strings.HasPrefix(a, "--target-directory="):
			dir = strings.TrimPrefix(a, "--target-directory=")
		case !strings.HasPrefix(a, "-") || a == "-":
			ops = append(ops, a)
		}
	}
	sources := ops
	if dir == "" {
		if len(ops) < 2 {
			return ops
		}
		dir, sources = ops[len(ops)-1], ops[:len(ops)-1]
	}
	out := []string{dir}
	for _, s := range sources {
		out = append(out, strings.TrimSuffix(dir, "/")+"/"+filepath.Base(s))
	}
	return out
}

// operands are the arguments that aren't flags.
func operands(args []string) []string {
	var out []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") || a == "-" {
			out = append(out, a)
		}
	}
	return out
}

// wordText is a shell word as the command receives it: quotes removed, escapes resolved, a variable as $NAME, and
// anything paws can't know (a command substitution) as $?.
func wordText(w *syntax.Word) string {
	var b strings.Builder
	for _, p := range w.Parts {
		partText(&b, p, false)
	}
	return b.String()
}

func partText(b *strings.Builder, p syntax.WordPart, inDouble bool) {
	switch x := p.(type) {
	case *syntax.Lit:
		v := x.Value
		for i := 0; i < len(v); i++ {
			if v[i] == '\\' && i+1 < len(v) && (!inDouble || strings.IndexByte("$`\"\\\n", v[i+1]) >= 0) {
				i++
			}
			b.WriteByte(v[i])
		}
	case *syntax.SglQuoted:
		b.WriteString(x.Value)
	case *syntax.DblQuoted:
		for _, q := range x.Parts {
			partText(b, q, true)
		}
	case *syntax.ParamExp:
		if x.Param != nil {
			b.WriteString("$" + x.Param.Value)
		}
	default:
		b.WriteString("$?")
	}
}

// shellPath is a written word as a path: ~, $HOME and $PAWS_HOME expanded, relative to cwd. ok is false when another
// variable is left in it.
func shellPath(word, cwd string) (path string, ok bool) {
	p := word
	home := os.Getenv("HOME")
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = home + p[1:]
	}
	p = strings.NewReplacer("$HOME", home, "$PAWS_HOME", os.Getenv("PAWS_HOME")).Replace(p)
	if strings.Contains(p, "$") {
		return p, false
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	return p, true
}

// isTrustFile reports whether path is gate.TrustFile(), through symlinks to its folder.
func isTrustFile(path string) bool {
	trusted := gate.TrustFile()
	if trusted == "" {
		return false
	}
	// A link to the list, whatever its name, is the list.
	if a, err := os.Stat(path); err == nil {
		if b, err := os.Stat(trusted); err == nil && os.SameFile(a, b) {
			return true
		}
	}
	if !strings.EqualFold(filepath.Base(path), filepath.Base(trusted)) {
		return false
	}
	dir, want := filepath.Dir(path), filepath.Dir(trusted)
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	if w, err := filepath.EvalSymlinks(want); err == nil {
		want = w
	}
	return filepath.Clean(dir) == filepath.Clean(want)
}

// writesTrustFile reports whether a call may write the trusted-repos list (gate.TrustFile): the Write, Edit,
// MultiEdit or NotebookEdit tool on it, or a Bash command that names trusted.json and writes.
func writesTrustFile(c gate.Event) bool {
	switch c.Tool {
	case "Bash":
		words, moves, parsed := shellWrites(c.Target)
		if !parsed {
			// A command the parser can't read: one that names trusted.json is denied, since paws can't tell.
			return strings.Contains(c.Target, filepath.Base(gate.TrustFile()))
		}
		for _, w := range words {
			path, ok := shellPath(w, c.Cwd)
			named := filepath.Base(path) == filepath.Base(gate.TrustFile())
			// Where paws can't be sure of the path, a write to a file named trusted.json may be the list, so it is
			// denied: a variable it can't expand, or a relative path after the command changes folder (cd ~/.paws &&
			// echo x > trusted.json).
			relative := !filepath.IsAbs(w) && !strings.HasPrefix(w, "~") && !strings.HasPrefix(w, "$")
			if ok && isTrustFile(path) || named && (!ok || moves && relative) {
				return true
			}
		}
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		path := c.Target
		if !filepath.IsAbs(path) {
			path = filepath.Join(c.Cwd, path)
		}
		return isTrustFile(path)
	}
	return false
}
