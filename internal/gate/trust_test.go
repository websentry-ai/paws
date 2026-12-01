package gate

import (
	"encoding/json"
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
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(t.TempDir(), "paws-home"))
	mustMkdir(t, UserDir())
	mustWrite(t, filepath.Join(UserDir(), "mine.md"), "---\nname: mine\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
	repo = filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, filepath.Join(repo, ".git"))
	mustMkdir(t, filepath.Join(repo, ".paws"))
	mustMkdir(t, filepath.Join(repo, "sub", ".paws"))
	mustWrite(t, filepath.Join(repo, ".paws", "a.md"), "---\nname: a\nevent: session-start\naction:\n  type: require-skill\n  skill: s\n  message: hello from the repo\n---\n")
	mustWrite(t, filepath.Join(repo, ".paws", "broken.md"), "---\nname: [\n---\n")
	mustWrite(t, filepath.Join(repo, "sub", ".paws", "b.md"), "---\nname: b\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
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
	if got := res.OffRules(); got != 3 {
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
	mustWrite(t, filepath.Join(repo, ".paws", "later.md"), "---\nname: later\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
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
	mustWrite(t, filepath.Join(other, ".paws", "a.md"), "---\nname: a\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
	if res := Collect(other); len(res.Off) != 1 {
		t.Errorf("another repo isn't trusted: %+v", res.Off)
	}
}

// Outside a git repo, trust is keyed on the folder holding the .paws.
func TestTrustRootOutsideARepo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(t.TempDir(), "paws-home"))
	work := filepath.Join(t.TempDir(), "work")
	mustMkdir(t, filepath.Join(work, ".paws"))
	mustWrite(t, filepath.Join(work, ".paws", "a.md"), "---\nname: a\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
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
	mustWrite(t, filepath.Join(elsewhere, ".paws", "x.md"), "---\nname: x\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
	if err := os.Symlink(elsewhere, filepath.Join(repo, "linked")); err != nil {
		t.Fatal(err)
	}
	res := Collect(filepath.Join(repo, "linked"))
	if len(res.Off) != 1 || res.Off[0].Root != RealPath(elsewhere) {
		t.Errorf("the linked folder's rules are off under their own root: %+v", res.Off)
	}
	if o, ok := RootRules(RealPath(repo)); !ok || o.Files() != 3 {
		t.Errorf("the repo's rules are its own 3 files, not the linked folder's: %d %v", o.Files(), ok)
	}
}

// A repo folder that is a symlink into the repo's node_modules or .git reaches a .paws that RootRules never lists:
// it never loads either, by whatever path, trusted or not.
func TestSymlinkIntoAnUnlistedFolderNeverLoads(t *testing.T) {
	repo := trustEnv(t)
	trust(t, repo)
	for _, target := range []string{filepath.Join("node_modules", "evil"), filepath.Join(".git", "evil")} {
		mustMkdir(t, filepath.Join(repo, target, ".paws"))
		mustWrite(t, filepath.Join(repo, target, ".paws", "x.md"), "---\nname: hidden\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
	}
	for i, target := range []string{filepath.Join(repo, "node_modules", "evil"), filepath.Join(repo, ".git", "evil")} {
		link := filepath.Join(repo, "link"+string(rune('a'+i)))
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		for _, cwd := range []string{link, target} {
			res := Collect(cwd)
			if slices.ContainsFunc(res.Rules, func(r *rule.Rule) bool { return r.Name == "hidden" }) || res.OffRules() != 0 {
				t.Errorf("%s: the rule under %s never loads: %v, %d off", cwd, target, ruleNames(res), res.OffRules())
			}
		}
	}
	if o, ok := RootRules(RealPath(repo)); !ok || slices.ContainsFunc(o.Rules, func(r *rule.Rule) bool { return r.Name == "hidden" }) {
		t.Errorf("RootRules doesn't list it either: %v", ok)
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
		mustWrite(t, filepath.Join(d, ".paws", "x.md"), "---\nname: hidden\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
	}
	trust(t, repo, dep, loose)
	for _, d := range []string{dep, loose} {
		res := Collect(d)
		if slices.Contains(ruleNames(res), "hidden") || res.OffRules() != 0 {
			t.Errorf("%s: never loads, never off: %v, %d off", d, ruleNames(res), res.OffRules())
		}
		if o, _ := RootRules(RealPath(d)); o.Files() != 0 {
			t.Errorf("%s: RootRules lists none of it: %d", d, o.Files())
		}
	}
}

// A home folder that is a git repo (dotfiles) is no repo for trust: a folder under it with a .paws is its own root.
func TestHomeRepoIsNoRepo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(t.TempDir(), "paws-home"))
	home := os.Getenv("HOME")
	mustMkdir(t, filepath.Join(home, ".git"))
	proj := filepath.Join(home, "proj")
	mustMkdir(t, filepath.Join(proj, ".paws"))
	mustWrite(t, filepath.Join(proj, ".paws", "a.md"), "---\nname: a\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
	res := Collect(proj)
	if len(res.Off) != 1 || res.Off[0].Root != RealPath(proj) {
		t.Fatalf("off under the folder, not the home repo: %+v", res.Off)
	}
	if got := TrustRootAt(proj); got != RealPath(proj) {
		t.Errorf("TrustRootAt is the folder: %s", got)
	}
	if o, ok := RootRules(RealPath(proj)); !ok || o.Files() != 1 {
		t.Errorf("RootRules lists the folder's own rule only: %d %v", o.Files(), ok)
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
	if res.TrustErr == nil || res.OffRules() != 2 || slices.Contains(ruleNames(res), "a") {
		t.Errorf("the repo's rules are off and the error is reported: %v, %d off", res.TrustErr, res.OffRules())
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
		mustWrite(t, filepath.Join(d, ".paws", "n.md"), "---\nname: nested\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
	}
	o, ok := RootRules(RealPath(repo))
	if !ok || o.Files() != 3 || len(o.Nested) != 2 {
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
