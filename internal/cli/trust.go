package cli

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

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
		fmt.Printf("%s is already trusted: its rules in .paws/ run.\n", printable(tilde(gate.RealPath(projectRoot(path)))))
		return 0
	}
	// Every rule the trust turns on, in every .paws folder of the repo: not only the ones in scope here.
	var repos []gate.OffRepo
	for _, r := range roots {
		o, ok := gate.RootRules(r)
		if !ok {
			fmt.Fprintf(os.Stderr, "paws: %s has more than %d folders, too many to list every rule in its .paws folders; nothing trusted.\n", printable(tilde(r)), gate.MaxTrustDirs)
			return 1
		}
		repos = append(repos, o)
	}
	for _, o := range repos {
		if o.Files() == 0 {
			fmt.Printf("%s has no rules in .paws/ yet.\n\n", printable(tilde(o.Root)))
			continue
		}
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
	fmt.Println("A trusted repo's rules can block the agent's tool calls and add text to its context. Later changes to")
	fmt.Println("them run without asking again; `" + cliName + " untrust` turns them off.")
	fmt.Print("\nTrust this repo's rules? [y/N] ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		fmt.Println()
		fmt.Fprintln(os.Stderr, "paws: no answer; nothing trusted.")
		return 1
	}
	if a := strings.ToLower(strings.TrimSpace(line)); a != "y" && a != "yes" {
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

// Untrust is `paws untrust [path]`: turn the repo's own rules off again.
func Untrust(args []string) int {
	path, ok := trustPath(args)
	if !ok {
		fmt.Fprintln(os.Stderr, "usage: unbound-paws untrust [path]")
		return 2
	}
	// Every trusted root whose rules apply here: the repo's, and outside a repo each folder above with a trusted .paws.
	t, res := gate.LoadTrusted(), gate.Collect(path)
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
	roots := []string{gate.RealPath(projectRoot(path))}
	for _, o := range res.Off {
		if !slices.Contains(roots, o.Root) {
			roots = append(roots, o.Root)
		}
	}
	return roots
}

// setTrust adds or removes roots in the trust file, a 0600 file in the 0700 user dir.
func setTrust(roots []string, on bool) error {
	path := gate.TrustFile()
	if path == "" {
		return fmt.Errorf("no home directory for %s; set PAWS_HOME", "trusted.json")
	}
	t := gate.LoadTrusted()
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
	return writePrivate(path, t)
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
		lines = append(lines, "  digest:  "+printable(r.Action.Digest)+" (its text rides in the deny)")
	}
	return lines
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
	n := res.OffRules()
	if n == 0 {
		return ""
	}
	verb := "are"
	if n == 1 {
		verb = "is"
	}
	return fmt.Sprintf("paws: this repo has %s that %s off until you trust it. Run `%s trust` in your terminal.", count(n, "rule"), verb, cliName)
}

// trustReason is the deny for an agent's command that runs paws trust or untrust.
const trustReason = "paws: only the user turns a repo's own rules on or off. Ask them to run `" + cliName + " trust` (or untrust) in their terminal."

// runsTrust reports whether a Bash command runs `paws trust` or `paws untrust`: unbound-paws, paws or a path to
// either, run itself or by npx and the like.
func runsTrust(command string) bool {
	for _, c := range rule.Commands(command) {
		w := strings.Fields(c)
		for i := 0; i+1 < len(w); i++ {
			if b := filepath.Base(w[i]); (b == "paws" || b == cliName) && (w[i+1] == "trust" || w[i+1] == "untrust") &&
				(i == 0 || slices.Contains([]string{"npx", "bunx", "pnpx", "pnpm", "yarn", "npm"}, filepath.Base(w[0]))) {
				return true
			}
		}
	}
	return false
}
