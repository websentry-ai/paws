package gate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/websentry-ai/paws/internal/rule"
)

// trust writes the trust file as `paws trust` does, trusting each of roots by its real path.
func trust(t *testing.T, roots ...string) {
	t.Helper()
	var tr Trusted
	for _, r := range roots {
		tr.Repos = append(tr.Repos, RealPath(r))
	}
	data, _ := json.Marshal(tr)
	mustMkdir(t, UserDir())
	mustWrite(t, TrustFile(), string(data))
}

// trustEnv is a scratch home and PAWS_HOME with one user rule, and a git repo with two rule files (one broken) in
// its .paws and one in a sub-folder's .paws.
func trustEnv(t *testing.T) (repo string) {
	t.Helper()
	setHome(t, t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(t.TempDir(), "paws-home"))
	mustMkdir(t, UserDir())
	mustWrite(t, filepath.Join(UserDir(), "mine.md"), skillRule("mine"))
	repo = filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, filepath.Join(repo, ".git"))
	mustMkdir(t, filepath.Join(repo, ".paws"))
	mustMkdir(t, filepath.Join(repo, "sub", ".paws"))
	mustWrite(t, filepath.Join(repo, ".paws", "a.md"), "---\nname: a\nevent: session-start\naction:\n  type: require-skill\n  skill: s\n  message: hello from the repo\n---\n")
	mustWrite(t, filepath.Join(repo, ".paws", "broken.md"), "---\nname: [\n---\n")
	mustWrite(t, filepath.Join(repo, "sub", ".paws", "b.md"), skillRule("b"))
	return repo
}

func ruleNames(res Result) []string {
	var names []string
	for _, r := range res.Rules {
		names = append(names, r.Name)
	}
	return names
}

// An untrusted repo's rules, broken files included, are off; the user's own rules still run.
func TestUntrustedRepoRulesAreOff(t *testing.T) {
	repo := trustEnv(t)
	res := Collect(filepath.Join(repo, "sub"))
	if names := ruleNames(res); len(names) != 1 || names[0] != "mine" {
		t.Errorf("only the user's rule runs in an untrusted repo, got %v", names)
	}
	if len(res.Errs) != 0 || len(res.Warns) != 0 {
		t.Errorf("an untrusted repo's broken file is no error of the rules that run: %v %v", res.Errs, res.Warns)
	}
	if len(res.Off) != 1 || res.Off[0].Root != RealPath(repo) {
		t.Fatalf("one repo off, keyed on the repo root's real path: %+v", res.Off)
	}
	if got := offCount(res); got != 3 {
		t.Errorf("3 rule files off (2 rules, 1 broken), got %d", got)
	}
}

// Trust is per repo: the root's real path turns on every .paws folder in it, and later rules too.
func TestTrustedRepoRulesRun(t *testing.T) {
	repo := trustEnv(t)
	trust(t, repo)
	res := Collect(filepath.Join(repo, "sub"))
	if names := ruleNames(res); len(names) != 3 || len(res.Off) != 0 {
		t.Errorf("a trusted repo's rules run beside the user's: %v, off %+v", names, res.Off)
	}
	if len(res.Errs) != 1 {
		t.Errorf("a trusted repo's broken file is reported: %v", res.Errs)
	}
	mustWrite(t, filepath.Join(repo, ".paws", "later.md"), skillRule("later"))
	if names := ruleNames(Collect(repo)); len(names) != 3 { // a, later, mine (sub's .paws is out of scope here)
		t.Errorf("a rule added after trust runs without asking again: %v", names)
	}
}

// A symlink to the repo is the same repo; another repo with the same rules is not trusted.
func TestTrustFollowsTheRealPath(t *testing.T) {
	repo := trustEnv(t)
	trust(t, repo)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	if res := Collect(link); len(res.Off) != 0 {
		t.Errorf("the repo through a symlink is trusted: %+v", res.Off)
	}
	other := filepath.Join(t.TempDir(), "other")
	mustMkdir(t, filepath.Join(other, ".git"))
	mustMkdir(t, filepath.Join(other, ".paws"))
	mustWrite(t, filepath.Join(other, ".paws", "a.md"), skillRule("a"))
	if res := Collect(other); len(res.Off) != 1 {
		t.Errorf("another repo isn't trusted: %+v", res.Off)
	}
}

// Outside a git repo, trust is keyed on the folder holding the .paws.
func TestTrustRootOutsideARepo(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(t.TempDir(), "paws-home"))
	work := filepath.Join(t.TempDir(), "work")
	mustMkdir(t, filepath.Join(work, ".paws"))
	mustWrite(t, filepath.Join(work, ".paws", "a.md"), skillRule("a"))
	res := Collect(work)
	if len(res.Off) != 1 || res.Off[0].Root != RealPath(work) {
		t.Fatalf("off, keyed on the folder: %+v", res.Off)
	}
	trust(t, work)
	if res := Collect(work); len(res.Rules) != 1 {
		t.Errorf("trusted folder's rule runs: %+v", res)
	}
}

// A folder of the repo that is a symlink to elsewhere is not the repo: its .paws has its own trust root.
func TestTrustRootOfASymlinkedFolder(t *testing.T) {
	repo := trustEnv(t)
	trust(t, repo)
	elsewhere := filepath.Join(t.TempDir(), "elsewhere")
	mustMkdir(t, filepath.Join(elsewhere, ".paws"))
	mustWrite(t, filepath.Join(elsewhere, ".paws", "x.md"), skillRule("x"))
	if err := os.Symlink(elsewhere, filepath.Join(repo, "linked")); err != nil {
		t.Fatal(err)
	}
	res := Collect(filepath.Join(repo, "linked"))
	if len(res.Off) != 1 || res.Off[0].Root != RealPath(elsewhere) {
		t.Errorf("the linked folder's rules are off under their own root: %+v", res.Off)
	}
	if o, err := RootRules(RealPath(repo)); err != nil || o.Files() != 3 {
		t.Errorf("the repo's rules are its own 3 files, not the linked folder's: %d %v", o.Files(), err)
	}
}

// A repo folder that is a symlink into the repo's node_modules or .git reaches a .paws that RootRules never lists:
// it never loads either, by whatever path, trusted or not.
func TestSymlinkIntoAnUnlistedFolderNeverLoads(t *testing.T) {
	repo := trustEnv(t)
	trust(t, repo)
	for _, target := range []string{filepath.Join("node_modules", "evil"), filepath.Join(".git", "evil")} {
		mustMkdir(t, filepath.Join(repo, target, ".paws"))
		mustWrite(t, filepath.Join(repo, target, ".paws", "x.md"), skillRule("hidden"))
	}
	for i, target := range []string{filepath.Join(repo, "node_modules", "evil"), filepath.Join(repo, ".git", "evil")} {
		link := filepath.Join(repo, "link"+string(rune('a'+i)))
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		for _, cwd := range []string{link, target} {
			res := Collect(cwd)
			if slices.ContainsFunc(res.Rules, func(r *rule.Rule) bool { return r.Name == "hidden" }) || offCount(res) != 0 {
				t.Errorf("%s: the rule under %s never loads: %v, %d off", cwd, target, ruleNames(res), offCount(res))
			}
		}
	}
	if o, err := RootRules(RealPath(repo)); err != nil || slices.ContainsFunc(o.Rules, func(r *rule.Rule) bool { return r.Name == "hidden" }) {
		t.Errorf("RootRules doesn't list it either: %v", err)
	}
}

// A .paws whose real path runs through node_modules never loads: not when the dependency has its own .git, nor outside
// any repo, trusted or not.
func TestNodeModulesNeverLoadsInAnyBranch(t *testing.T) {
	repo := trustEnv(t)
	dep := filepath.Join(repo, "node_modules", "dep")
	mustMkdir(t, filepath.Join(dep, ".git"))
	loose := filepath.Join(os.Getenv("HOME"), "tools", "node_modules", "x")
	for _, d := range []string{dep, loose} {
		mustMkdir(t, filepath.Join(d, ".paws"))
		mustWrite(t, filepath.Join(d, ".paws", "x.md"), skillRule("hidden"))
	}
	trust(t, repo, dep, loose)
	for _, d := range []string{dep, loose} {
		res := Collect(d)
		if slices.Contains(ruleNames(res), "hidden") || offCount(res) != 0 {
			t.Errorf("%s: never loads, never off: %v, %d off", d, ruleNames(res), offCount(res))
		}
		if o, _ := RootRules(RealPath(d)); o.Files() != 0 {
			t.Errorf("%s: RootRules lists none of it: %d", d, o.Files())
		}
	}
}

// A home folder that is a git repo (dotfiles) is no repo for trust: a folder under it with a .paws is its own root.
func TestHomeRepoIsNoRepo(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(t.TempDir(), "paws-home"))
	home := os.Getenv("HOME")
	mustMkdir(t, filepath.Join(home, ".git"))
	proj := filepath.Join(home, "proj")
	mustMkdir(t, filepath.Join(proj, ".paws"))
	mustWrite(t, filepath.Join(proj, ".paws", "a.md"), skillRule("a"))
	res := Collect(proj)
	if len(res.Off) != 1 || res.Off[0].Root != RealPath(proj) {
		t.Fatalf("off under the folder, not the home repo: %+v", res.Off)
	}
	if got := TrustRootAt(proj); got != RealPath(proj) {
		t.Errorf("TrustRootAt is the folder: %s", got)
	}
	if o, err := RootRules(RealPath(proj)); err != nil || o.Files() != 1 {
		t.Errorf("RootRules lists the folder's own rule only: %d %v", o.Files(), err)
	}
}

// A trust file that doesn't decode is an error, never an empty set read as fine: every repo's rules are off, and
// Collect says why.
func TestBrokenTrustFileIsAnError(t *testing.T) {
	repo := trustEnv(t)
	mustWrite(t, TrustFile(), `{"repos": ["`+RealPath(repo))
	if _, err := ReadTrusted(); err == nil {
		t.Fatal("a cut-off trust file is an error")
	}
	res := Collect(repo)
	if res.TrustErr == nil || offCount(res) != 2 || slices.Contains(ruleNames(res), "a") {
		t.Errorf("the repo's rules are off and the error is reported: %v, %d off", res.TrustErr, offCount(res))
	}
}

// RootRules stops at a nested repo (a submodule's .git file, a nested clone's .git folder), as Collect makes each its
// own trust root: trusting the outer repo neither lists nor turns on their rules.
func TestRootRulesStopsAtNestedRepos(t *testing.T) {
	repo := trustEnv(t)
	sub, clone := filepath.Join(repo, "vendor", "sub"), filepath.Join(repo, "clone")
	mustMkdir(t, filepath.Join(sub, ".paws"))
	mustWrite(t, filepath.Join(sub, ".git"), "gitdir: ../../.git/modules/sub\n")
	mustMkdir(t, filepath.Join(clone, ".git"))
	mustMkdir(t, filepath.Join(clone, ".paws"))
	for _, d := range []string{sub, clone} {
		mustWrite(t, filepath.Join(d, ".paws", "n.md"), skillRule("nested"))
	}
	o, err := RootRules(RealPath(repo))
	if err != nil || o.Files() != 3 || len(o.Nested) != 2 {
		t.Errorf("the outer repo's own 3 files, the 2 nested repos left out: %d files, nested %v", o.Files(), o.Nested)
	}
	trust(t, repo)
	for _, d := range []string{sub, clone} {
		res := Collect(d)
		if len(res.Off) != 1 || res.Off[0].Root != RealPath(d) || slices.Contains(ruleNames(res), "nested") {
			t.Errorf("%s: its own trust root, off though the outer repo is trusted: %+v", d, res.Off)
		}
	}
}

// Every symlink shape (and a .paws inside a .paws), run through RootRules (does trusting the outer repo list the rule?) and Collect (does the rule
// load once the outer repo is trusted?): the two always agree, so a trust never turns on a rule it didn't show.
func TestListingAndLoadingAgreeForEverySymlinkShape(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(t.TempDir(), "paws-home"))
	repo := filepath.Join(t.TempDir(), "repo")
	outside := filepath.Join(t.TempDir(), "outside") // no repo around it
	other := filepath.Join(t.TempDir(), "other")     // another repo
	nested := filepath.Join(repo, "nested")
	for _, d := range []string{filepath.Join(repo, ".git"), filepath.Join(nested, ".git"), filepath.Join(other, ".git"), outside} {
		mustMkdir(t, d)
	}
	ruleIn := func(dir, name string) {
		mustMkdir(t, dir)
		mustWrite(t, filepath.Join(dir, name+".md"), skillRule(name))
	}
	link := func(target, at string) {
		mustMkdir(t, filepath.Dir(at))
		if err := os.Symlink(target, at); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name  string
		setup func() (cwd string) // makes the shape, holding a rule named name; returns where the agent works
		runs  bool                // whether trusting the outer repo turns the rule on (and lists it)
	}{
		{"plain", func() string { ruleIn(filepath.Join(repo, "a", ".paws"), "plain"); return filepath.Join(repo, "a") }, true},
		{"holder-link-in-repo", func() string {
			ruleIn(filepath.Join(repo, "real1", ".paws"), "holder-link-in-repo")
			link(filepath.Join(repo, "real1"), filepath.Join(repo, "l1"))
			return filepath.Join(repo, "l1")
		}, true},
		{"paws-link-in-repo", func() string {
			ruleIn(filepath.Join(repo, "shared-rules"), "paws-link-in-repo")
			link(filepath.Join(repo, "shared-rules"), filepath.Join(repo, "b", ".paws"))
			return filepath.Join(repo, "b")
		}, true},
		{"holder-link-into-node_modules", func() string {
			ruleIn(filepath.Join(repo, "node_modules", "dep", ".paws"), "holder-link-into-node_modules")
			link(filepath.Join(repo, "node_modules", "dep"), filepath.Join(repo, "l2"))
			return filepath.Join(repo, "l2")
		}, false},
		{"paws-link-into-node_modules", func() string {
			ruleIn(filepath.Join(repo, "node_modules", "dep2", ".paws"), "paws-link-into-node_modules")
			link(filepath.Join(repo, "node_modules", "dep2", ".paws"), filepath.Join(repo, "c", ".paws"))
			return filepath.Join(repo, "c")
		}, false},
		{"holder-link-into-git", func() string {
			ruleIn(filepath.Join(repo, ".git", "x", ".paws"), "holder-link-into-git")
			link(filepath.Join(repo, ".git", "x"), filepath.Join(repo, "l3"))
			return filepath.Join(repo, "l3")
		}, false},
		{"paws-link-into-git", func() string {
			ruleIn(filepath.Join(repo, ".git", "y", ".paws"), "paws-link-into-git")
			link(filepath.Join(repo, ".git", "y", ".paws"), filepath.Join(repo, "d", ".paws"))
			return filepath.Join(repo, "d")
		}, false},
		{"holder-link-into-nested-repo", func() string {
			ruleIn(filepath.Join(nested, "sub", ".paws"), "holder-link-into-nested-repo")
			link(filepath.Join(nested, "sub"), filepath.Join(repo, "l4"))
			return filepath.Join(repo, "l4")
		}, false},
		{"paws-link-into-nested-repo", func() string { // the .paws entry is the outer repo's: listed there, so it runs
			ruleIn(filepath.Join(nested, "rules"), "paws-link-into-nested-repo")
			link(filepath.Join(nested, "rules"), filepath.Join(repo, "e", ".paws"))
			return filepath.Join(repo, "e")
		}, true},
		{"inside-nested-repo", func() string {
			ruleIn(filepath.Join(nested, "sub2", ".paws"), "inside-nested-repo")
			return filepath.Join(nested, "sub2")
		}, false},
		{"holder-link-out-of-repo", func() string {
			ruleIn(filepath.Join(outside, "x", ".paws"), "holder-link-out-of-repo")
			link(filepath.Join(outside, "x"), filepath.Join(repo, "l5"))
			return filepath.Join(repo, "l5")
		}, false},
		{"paws-link-out-of-repo", func() string { // a team-shared rules folder: the outer repo's .paws entry, listed there
			ruleIn(filepath.Join(outside, "team-rules"), "paws-link-out-of-repo")
			link(filepath.Join(outside, "team-rules"), filepath.Join(repo, "f", ".paws"))
			return filepath.Join(repo, "f")
		}, true},
		{"holder-link-into-other-repo", func() string {
			ruleIn(filepath.Join(other, "x", ".paws"), "holder-link-into-other-repo")
			link(filepath.Join(other, "x"), filepath.Join(repo, "l6"))
			return filepath.Join(repo, "l6")
		}, false},
		{"paws-inside-paws", func() string { // .paws/skills/x/.paws: the outer .paws doesn't load it, the walk doesn't enter
			ruleIn(filepath.Join(repo, "h", ".paws", "skills", "x", ".paws"), "paws-inside-paws")
			return filepath.Join(repo, "h", ".paws", "skills", "x")
		}, false},
		{"paws-in-paws-seen-from-outer", func() string { // .paws/sub/.paws: no skills/ on the way, the outer .paws skips it
			ruleIn(filepath.Join(repo, "j", ".paws", "sub", ".paws"), "paws-in-paws-seen-from-outer")
			return filepath.Join(repo, "j")
		}, false},
		{"paws-in-paws-seen-from-inner", func() string {
			ruleIn(filepath.Join(repo, "k", ".paws", "sub", ".paws"), "paws-in-paws-seen-from-inner")
			return filepath.Join(repo, "k", ".paws", "sub")
		}, false},
		{"holder-link-into-a-paws-plain", func() string {
			ruleIn(filepath.Join(repo, "m", ".paws", "sub", ".paws"), "holder-link-into-a-paws-plain")
			link(filepath.Join(repo, "m", ".paws", "sub"), filepath.Join(repo, "l8"))
			return filepath.Join(repo, "l8")
		}, false},
		{"upper-case-paws", func() string { // .PAWS: a .paws on a case-insensitive volume, nothing on a case-sensitive one
			ruleIn(filepath.Join(repo, "n", ".PAWS"), "upper-case-paws")
			return filepath.Join(repo, "n")
		}, caseInsensitive(t)},
		{"upper-case-paws-in-paws", func() string {
			ruleIn(filepath.Join(repo, "q", ".paws", "sub", ".PAWS"), "upper-case-paws-in-paws")
			return filepath.Join(repo, "q", ".paws", "sub")
		}, false},
		{"holder-link-into-a-paws", func() string { // under skills/, which the outer .paws doesn't load either
			ruleIn(filepath.Join(repo, "i", ".paws", "skills", "sub", ".paws"), "holder-link-into-a-paws")
			link(filepath.Join(repo, "i", ".paws", "skills", "sub"), filepath.Join(repo, "l7"))
			return filepath.Join(repo, "l7")
		}, false},
		{"paws-link-into-other-repo", func() string {
			ruleIn(filepath.Join(other, "rules"), "paws-link-into-other-repo")
			link(filepath.Join(other, "rules"), filepath.Join(repo, "g", ".paws"))
			return filepath.Join(repo, "g")
		}, true},
	}
	cwds := map[string]string{}
	for _, c := range cases {
		cwds[c.name] = c.setup()
	}
	trust(t, repo)
	o, err := RootRules(RealPath(repo))
	if err != nil {
		t.Fatal("RootRules gave up")
	}
	listed := map[string]bool{}
	for _, r := range o.Rules {
		listed[r.Name] = true
	}
	for _, c := range cases {
		loaded := slices.Contains(ruleNames(Collect(cwds[c.name])), c.name)
		if loaded != listed[c.name] {
			t.Errorf("%s: listed %v but loaded %v", c.name, listed[c.name], loaded)
		}
		if loaded != c.runs {
			t.Errorf("%s: runs %v, want %v", c.name, loaded, c.runs)
		}
	}
}

// offCount is res.OffRules's count.
func offCount(res Result) int {
	n, _ := res.OffRules()
	return n
}

// Collect only notes an untrusted .paws: it walks none, whatever is in it. OffRules counts, for the session-start
// notice, at most MaxOffCount entries, and doesn't follow a symlinked folder inside the .paws.
func TestOffRulesIsLazyAndBounded(t *testing.T) {
	repo := trustEnv(t)
	big := filepath.Join(t.TempDir(), "big")
	for i := 0; i < 3*MaxOffCount; i++ {
		if i%100 == 0 {
			mustMkdir(t, filepath.Join(big, fmt.Sprint(i/100)))
		}
		mustWrite(t, filepath.Join(big, fmt.Sprint(i/100), fmt.Sprintf("r%d.md", i)), "x")
	}
	if err := os.Symlink(big, filepath.Join(repo, ".paws", "linked")); err != nil {
		t.Fatal(err)
	}
	walks := 0
	old := countDir
	countDir = func(root string, budget *int) (int, bool) { walks++; return old(root, budget) }
	t.Cleanup(func() { countDir = old })
	res := Collect(filepath.Join(repo, "sub"))
	if walks != 0 {
		t.Errorf("Collect walks no untrusted .paws, got %d walks", walks)
	}
	if n, more := res.OffRules(); n != 3 || more {
		t.Errorf("the linked folder inside .paws isn't followed: 3 files (a, broken, b), got %d more=%v", n, more)
	}
	// The .paws itself a link to a huge folder (say $HOME): counting stops at MaxOffCount entries.
	huge := filepath.Join(t.TempDir(), "huge")
	mustMkdir(t, filepath.Join(huge, ".git"))
	if err := os.Symlink(big, filepath.Join(huge, ".paws")); err != nil {
		t.Fatal(err)
	}
	if n, more := Collect(huge).OffRules(); !more || n == 0 || n > MaxOffCount {
		t.Errorf("a huge .paws is counted up to the cap and says so: %d more=%v", n, more)
	}
}

// countRuleFiles reads a folder in batches and stops at the budget: a folder of thousands of entries costs only the
// budget, and says the count stopped.
func TestCountRuleFilesStopsAtTheBudget(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 5000; i++ {
		mustWrite(t, filepath.Join(dir, fmt.Sprintf("r%04d.md", i)), "x")
	}
	budget := 10
	n, stopped := countRuleFiles(dir, &budget)
	if !stopped || budget != 0 || n != 10 {
		t.Errorf("10 entries read, then stopped: n=%d stopped=%v budget=%d", n, stopped, budget)
	}
	budget = 10000
	if n, stopped := countRuleFiles(dir, &budget); stopped || n != 5000 {
		t.Errorf("all counted under a big budget: n=%d stopped=%v", n, stopped)
	}
}

// The off-rule count skips a .paws inside a .paws, as the loader does.
func TestCountSkipsAPawsInsideAPaws(t *testing.T) {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.md"), "x")
	mustMkdir(t, filepath.Join(dir, "sub", ".paws"))
	mustWrite(t, filepath.Join(dir, "sub", ".paws", "x.md"), "x")
	mustWrite(t, filepath.Join(dir, "sub", "b.md"), "x")
	budget := 100
	if n, _ := countRuleFiles(dir, &budget); n != 2 {
		t.Errorf("a.md and sub/b.md, not sub/.paws/x.md: %d", n)
	}
}

// caseInsensitive reports whether the temp volume finds a file by another case of its name (macOS by default).
func caseInsensitive(t *testing.T) bool {
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "Probe"), "x")
	_, err := os.Stat(filepath.Join(dir, "probe"))
	return err == nil
}

// The off-rule count stays inside its root: a symlinked folder pointing outside it is never walked.
func TestCountStaysInsideTheRoot(t *testing.T) {
	outside := t.TempDir()
	mustWrite(t, filepath.Join(outside, "secret.md"), "x")
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "a.md"), "x")
	mustWrite(t, filepath.Join(dir, "sub", "b.md"), "x")
	if err := os.Symlink(outside, filepath.Join(dir, "escape")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	budget := 100
	if n, stopped := countRuleFiles(dir, &budget); n != 2 || stopped {
		t.Errorf("a.md and sub/b.md only, not the linked folder's secret.md: n=%d stopped=%v", n, stopped)
	}
	budget = 100
	if n, _ := countRuleFiles(filepath.Join(dir, "missing"), &budget); n != 0 {
		t.Errorf("a missing root counts nothing: %d", n)
	}
}
