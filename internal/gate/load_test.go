package gate

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/websentry-ai/paws/internal/rule"
)

func TestPawsDirsStopsAtRepoRoot(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, ".paws")) // above the repo — must be ignored
	repo := filepath.Join(root, "repo")
	mustMkdir(t, filepath.Join(repo, ".git"))
	mustMkdir(t, filepath.Join(repo, ".paws"))
	sub := filepath.Join(repo, "sub")
	mustMkdir(t, filepath.Join(sub, ".paws"))

	dirs := pawsDirs(sub)
	want := []string{filepath.Join(sub, ".paws"), filepath.Join(repo, ".paws")}
	if len(dirs) != len(want) {
		t.Fatalf("got %v, want %v", dirs, want)
	}
	for i := range want {
		if dirs[i] != want[i] {
			t.Errorf("dirs[%d] = %q, want %q (order matters: nearest-first)", i, dirs[i], want[i])
		}
	}
}

// Outside a repo (and outside $HOME), the walk must not ascend past cwd — no trusting shared parents like /tmp.
func TestPawsDirsOutsideRepoStopsAtCwd(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	shared := t.TempDir()
	mustMkdir(t, filepath.Join(shared, ".paws"))
	work := filepath.Join(shared, "work")
	mustMkdir(t, filepath.Join(work, ".paws"))

	dirs := pawsDirs(work)
	if len(dirs) != 1 || dirs[0] != filepath.Join(work, ".paws") {
		t.Errorf("only cwd's own .paws should be trusted here, got %v", dirs)
	}
}

func TestPawsDirsIncludesHome(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	mustMkdir(t, filepath.Join(home, ".paws"))

	repo := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, filepath.Join(repo, ".git"))

	dirs := pawsDirs(repo)
	if last := dirs[len(dirs)-1]; last != filepath.Join(home, ".paws") {
		t.Errorf("expected ~/.paws last in %v", dirs)
	}
}

func TestLoadDirSkipsBadRules(t *testing.T) {
	dir := t.TempDir()
	pawsDir := filepath.Join(dir, ".paws")
	mustMkdir(t, pawsDir)
	mustWrite(t, filepath.Join(pawsDir, "good.md"), "---\nname: good\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\nok")
	mustWrite(t, filepath.Join(pawsDir, "bad.md"), "no frontmatter here")
	mustWrite(t, filepath.Join(pawsDir, "notes.txt"), "ignored, not .md")

	var res Result
	loadDir(pawsDir, &res)
	if len(res.Rules) != 1 || res.Rules[0].Name != "good" {
		t.Fatalf("expected 1 good rule, got %+v", res.Rules)
	}
	if len(res.Errs) != 1 {
		t.Errorf("expected 1 parse error for bad.md, got %d", len(res.Errs))
	}
}

func TestLoadDirFollowsSymlinkedRoot(t *testing.T) {
	real := t.TempDir()
	mustWrite(t, filepath.Join(real, "rule.md"), skillRule("shared"))

	link := filepath.Join(t.TempDir(), ".paws")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	var res Result
	loadDir(link, &res)
	if len(res.Rules) != 1 || res.Rules[0].Name != "shared" {
		t.Fatalf("expected the symlinked dir's rule to load, got %+v (errs: %+v)", res.Rules, res.Errs)
	}
}

func TestCollectMergesAllScopes(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	mustMkdir(t, filepath.Join(home, ".paws"))
	mustWrite(t, filepath.Join(home, ".paws", "home.md"), skillRule("home"))

	repo := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, filepath.Join(repo, ".git"))
	mustMkdir(t, filepath.Join(repo, ".paws"))
	mustWrite(t, filepath.Join(repo, ".paws", "repo.md"), skillRule("repo"))
	t.Setenv("PAWS_HOME", "")
	trust(t, repo)

	res := Collect(repo)
	if len(res.Rules) != 2 {
		t.Fatalf("expected rules from both repo and home scope, got %+v", res.Rules)
	}
}

func TestPawsDirsHonorsPawsHome(t *testing.T) {
	setHome(t, t.TempDir())
	custom := filepath.Join(t.TempDir(), "paws-home")
	mustMkdir(t, custom)
	t.Setenv("PAWS_HOME", custom)

	repo := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, filepath.Join(repo, ".git"))

	dirs := pawsDirs(repo)
	if len(dirs) != 1 || dirs[0] != custom {
		t.Errorf("expected only $PAWS_HOME %s, got %v", custom, dirs)
	}
}

func TestPawsHomeReplacesHomeOutsideRepo(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	mustMkdir(t, filepath.Join(home, ".paws"))
	custom := filepath.Join(t.TempDir(), "paws-home")
	mustMkdir(t, custom)
	t.Setenv("PAWS_HOME", custom)

	cwd := filepath.Join(home, "scratch") // no .git: the walk stops at $HOME
	mustMkdir(t, cwd)

	dirs := pawsDirs(cwd)
	if len(dirs) != 1 || dirs[0] != custom {
		t.Errorf("~/.paws must not load when PAWS_HOME replaces it, got %v", dirs)
	}
}

func TestRelativePawsHomeIgnored(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", "relative/paws")
	if got, want := UserDir(), filepath.Join(home, ".paws"); got != want {
		t.Errorf("relative PAWS_HOME should fall back to %s, got %s", want, got)
	}
}

func TestLoadSkipsSkillsDigestsAndReadmes(t *testing.T) {
	setHome(t, t.TempDir())
	dir := filepath.Join(t.TempDir(), ".paws")
	for path, body := range map[string]string{
		"aws/s3.md":                  skillRule("s3"),
		"aws/digests/aws-s3.md":      "Block public access.\n",
		"aws/skills/aws-s3/SKILL.md": "---\nname: aws-s3\n---\n",
		"README.md":                  "# my rules\n",
	} {
		mustWrite(t, filepath.Join(dir, path), body)
	}
	var res Result
	loadDir(dir, &res)
	if len(res.Errs) != 0 || len(res.Rules) != 1 {
		t.Errorf("want 1 rule and no errors, got %d rules, errs %v", len(res.Rules), res.Errs)
	}
}

func TestLoadDirWarnsOnUnknownKeys(t *testing.T) {
	pawsDir := filepath.Join(t.TempDir(), ".paws")
	mustMkdir(t, pawsDir)
	// comand_regex is a typo: the rule still loads (Parse is lenient) but must be reported.
	mustWrite(t, filepath.Join(pawsDir, "typo.md"), "---\nname: typo\nevent: pre-tool\nmatcher:\n  tool: Bash\n  comand_regex: deploy\naction:\n  type: require-skill\n  skill: s\n---\n")
	mustWrite(t, filepath.Join(pawsDir, "clean.md"), "---\nname: clean\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: deploy\naction:\n  type: require-skill\n  skill: s\n---\n")

	var res Result
	loadDir(pawsDir, &res)
	if len(res.Rules) != 2 || len(res.Errs) != 0 {
		t.Fatalf("both rules should load: rules=%d errs=%v", len(res.Rules), res.Errs)
	}
	if len(res.Warns) != 1 || filepath.Base(res.Warns[0].Path) != "typo.md" || !strings.Contains(res.Warns[0].Err.Error(), "comand_regex") {
		t.Fatalf("want one warning naming comand_regex in typo.md, got %v", res.Warns)
	}
}

// A previous login's portal rules, set aside in PAWS_HOME while login swaps them out, are never loaded.
func TestCollectSkipsASetAsidePortalFolder(t *testing.T) {
	setHome(t, t.TempDir())
	home := filepath.Join(t.TempDir(), "paws-home")
	t.Setenv("PAWS_HOME", home)
	mustMkdir(t, filepath.Join(home, "portal"))
	mustWrite(t, filepath.Join(home, "portal", "new.md"), skillRule("new"))
	aside := filepath.Join(home, PortalAsidePrefix+"abc")
	mustMkdir(t, aside)
	mustWrite(t, filepath.Join(aside, "old.md"), skillRule("old"))

	res := Collect(t.TempDir())
	if len(res.Rules) != 1 || res.Rules[0].Name != "new" || len(res.Errs) != 0 {
		t.Errorf("rules %+v, errors %v; want only the portal folder's rule", res.Rules, res.Errs)
	}
}

// A pack binding the portal config also sets (the same skill, the binding's name as the action id, the same trigger)
// gets the portal rule as its PortalCopy: both would deny the same call, and each would grade the one block. Other
// bindings, a binding with a wider trigger, and the user's own rules get none.
func TestCollectLinksAPackRuleToItsPortalCopy(t *testing.T) {
	repo := trustEnv(t)
	trust(t, repo)
	user := UserDir()
	mustMkdir(t, filepath.Join(user, "portal"))
	mustWrite(t, filepath.Join(user, "portal", PortalRuleName("git", "git-commit", 0)+".md"), requireRule("git--git-commit", "git"))
	mustMkdir(t, filepath.Join(user, "packs", "git"))
	mustWrite(t, filepath.Join(user, "packs", "git", "commit.md"), requireRule("git-commit", "git"))
	mustWrite(t, filepath.Join(user, "packs", "git", "push.md"), requireRule("git-push", "git"))          // no portal action
	mustWrite(t, filepath.Join(user, "packs", "git", "other.md"), requireRule("git-commit", "humanizer")) // another skill
	// A trusted repo's packs, and a single binding, the same.
	mustMkdir(t, filepath.Join(repo, ".paws", "packs", "_bindings", "source-control", "git"))
	mustWrite(t, filepath.Join(repo, ".paws", "packs", "_bindings", "source-control", "git", "commit.md"), requireRule("git-commit", "git"))
	// A trusted repo's binding with that name but a wider trigger keeps gating the calls the portal's doesn't.
	mustWrite(t, filepath.Join(repo, ".paws", "packs", "team", "commit.md"), strings.Replace(requireRule("git-commit", "git"), "event: pre-tool\n", "event: pre-tool\nmatcher:\n  command_regex: 'git (commit|push)'\n", 1))
	// A rule outside packs with that name is the user's own.
	mustWrite(t, filepath.Join(user, "own.md"), requireRule("git-commit", "git"))

	var linked []string
	for _, r := range Collect(filepath.Join(repo, "sub")).Rules {
		if r.PortalCopy != nil {
			rel, _ := filepath.Rel(RealPath(filepath.Dir(repo)), r.SourcePath)
			if strings.HasPrefix(rel, "..") {
				rel, _ = filepath.Rel(RealPath(user), r.SourcePath)
			}
			linked = append(linked, filepath.ToSlash(rel)+" -> "+r.PortalCopy.Name)
		}
	}
	slices.Sort(linked)
	want := []string{"packs/git/commit.md -> git--git-commit", "repo/.paws/packs/_bindings/source-control/git/commit.md -> git--git-commit"}
	if !slices.Equal(linked, want) {
		t.Errorf("linked:\n got %v\nwant %v", linked, want)
	}
}

// The gate leaves a linked pack binding to its portal copy: one deny, by the portal rule. When the portal rule can't
// enforce (its skill isn't installed, so it lets calls through), the binding gates as before.
func TestDecideUsesThePortalCopy(t *testing.T) {
	dryRun(t)
	setHome(t, t.TempDir())
	t.Setenv("PAWS_HOME", filepath.Join(t.TempDir(), "paws-home"))
	user := UserDir()
	mustWrite(t, filepath.Join(user, "portal", "git--git-commit.md"), requireRule("git--git-commit", "git"))
	mustWrite(t, filepath.Join(user, "packs", "git", "commit.md"), requireRule("git-commit", "git"))
	cwd := t.TempDir()
	ev := Event{Kind: rule.KindTool, Tool: "Bash", Target: "git commit -m x", Cwd: cwd}
	rules := Collect(cwd).Rules
	if d := Decide(ev, rules); d.Verdict != Deny || !strings.Contains(d.Reason, "(rule git-commit)") {
		t.Errorf("portal skill missing: %v %q; want the pack binding to deny", d.Verdict, d.Reason)
	}
	mustWrite(t, filepath.Join(SkillTool.SkillDirs(cwd)[0], "git", "SKILL.md"), "---\nname: git\n---\n")
	if d := Decide(ev, rules); d.Verdict != Deny || !strings.Contains(d.Reason, "(rule git--git-commit)") {
		t.Errorf("portal skill installed: %v %q; want one deny, by the portal rule", d.Verdict, d.Reason)
	}
	// The portal copy left out of the rules, or not applying to the call (a when that doesn't hold): the binding gates.
	var packOnly []*rule.Rule
	for _, r := range rules {
		if r.PortalCopy != nil {
			packOnly = append(packOnly, r)
		}
	}
	if d := Decide(ev, packOnly); d.Verdict != Deny || !strings.Contains(d.Reason, "(rule git-commit)") {
		t.Errorf("portal copy not in the rules: %v %q; want the binding to deny", d.Verdict, d.Reason)
	}
	packOnly[0].PortalCopy.When = []rule.Condition{{Kind: rule.WhenRepoMarker, Arg: "no-such-marker"}}
	if d := Decide(ev, rules); d.Verdict != Deny || !strings.Contains(d.Reason, "(rule git-commit)") {
		t.Errorf("portal copy's when doesn't hold: %v %q; want the binding to deny", d.Verdict, d.Reason)
	}
}

// PortalRuleName keeps a plain id, numbers a missing one by position, and gives an id it had to cut a hash of the
// original.
func TestPortalRuleName(t *testing.T) {
	for id, want := range map[any]string{"git-commit": "git--git-commit", float64(7): "git--7", nil: "git--3"} {
		if got := PortalRuleName("git", id, 2); got != want {
			t.Errorf("PortalRuleName(%v) = %q, want %q", id, got, want)
		}
	}
	if got := PortalRuleName("git", "a b", 0); !strings.HasPrefix(got, "git--a-b-") || len(got) != len("git--a-b-")+8 {
		t.Errorf(`PortalRuleName("a b") = %q, want git--a-b- and 8 hex digits`, got)
	}
}
