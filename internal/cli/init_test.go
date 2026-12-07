package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestShellQuote(t *testing.T) {
	cases := map[string]string{
		"/plain/path":     `'/plain/path'`,
		"/has'quote":      `'/has'\''quote'`,
		"/has $dollar":    `'/has $dollar'`,
		"/has `backtick`": "'/has `backtick`'",
	}
	for in, want := range cases {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestProjectRootWalksToGitRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := projectRoot(sub); got != root {
		t.Errorf("projectRoot(%q) = %q, want %q", sub, got, root)
	}
}

func TestProjectRootFallsBackToCwdOutsideRepo(t *testing.T) {
	dir := t.TempDir()
	if got := projectRoot(dir); got != dir {
		t.Errorf("no repo above cwd should fall back to cwd, got %q", got)
	}
}

func TestInstallSelfCopiesAndUpgrades(t *testing.T) {
	user := filepath.Join(t.TempDir(), "paws-home")
	src := filepath.Join(t.TempDir(), "paws")
	if err := os.WriteFile(src, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}

	dest, err := installSelf(src, user)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(user, "bin", exe("paws")); dest != want {
		t.Fatalf("dest = %q, want %q", dest, want)
	}
	if st, err := os.Stat(dest); err != nil || runtime.GOOS != "windows" && st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("installed binary missing or not executable: %v %v", st, err)
	}

	// Upgrade: a new binary at the old (npx cache) path replaces the copy.
	if err := os.WriteFile(src, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := installSelf(src, user); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "v2" {
		t.Errorf("upgrade did not replace the copy, got %q", got)
	}

	// Running init from the installed copy itself is a no-op.
	if again, err := installSelf(dest, user); err != nil || again != dest {
		t.Errorf("self-install from dest = %q, %v", again, err)
	}
	if left, _ := filepath.Glob(filepath.Join(user, "bin", ".paws-*")); len(left) != 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

func TestInstallSelfWithoutUserDirUsesSelf(t *testing.T) {
	if got, err := installSelf("/opt/paws", ""); err != nil || got != "/opt/paws" {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestHookCommandUsesHomeVariable(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	want := `"$HOME/.paws/bin/paws" gate`
	if runtime.GOOS == "windows" { // the hook names the binary's own path there (hookCommand)
		want = shellQuote(filepath.Join(home, ".paws", "bin", "paws")) + " gate"
	}
	if got := hookCommand(filepath.Join(home, ".paws", "bin", "paws")); got != want {
		t.Errorf("binary under HOME: got %s, want %s", got, want)
	}
	if got, want := hookCommand("/opt/paws"), `'/opt/paws' gate`; got != want {
		t.Errorf("binary outside HOME: got %s, want %s", got, want)
	}
	if got, want := hookCommand(filepath.Join(home, "we$ird", "paws")), shellQuote(filepath.Join(home, "we$ird", "paws"))+" gate"; got != want {
		t.Errorf("path a double-quoted string would expand: got %s, want %s", got, want)
	}
}

func TestInitRegistersHookOnly(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	repo := enterRepo(t, filepath.Join(home, "repo"))
	if code := Init(nil); code != 0 {
		t.Fatalf("init exit %d", code)
	}
	if !hasPawsHook(filepath.Join(repo, ".claude", "settings.json")) {
		t.Fatal("init did not register the hook")
	}
	if _, err := os.Stat(filepath.Join(repo, ".claude", "skills")); err == nil {
		t.Error("init must not install the paws skill; that's `paws skill`")
	}
	// Uninstall leaves no empty settings.json or .claude folder behind.
	if code := Uninstall([]string{"--hook-only"}); code != 0 {
		t.Fatalf("uninstall exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(repo, ".claude")); err == nil {
		t.Error("uninstall left an empty .claude folder")
	}
	// A settings.json with other content stays.
	os.MkdirAll(filepath.Join(repo, ".claude"), 0o755)
	os.WriteFile(filepath.Join(repo, ".claude", "settings.json"), []byte(`{"env":{"A":"1"}}`), 0o644)
	Init(nil)
	Uninstall([]string{"--hook-only"})
	if data, _ := os.ReadFile(filepath.Join(repo, ".claude", "settings.json")); !strings.Contains(string(data), `"A"`) {
		t.Errorf("uninstall must keep other settings, got %q", data)
	}
}

func TestSkillInstallsAndReinstalls(t *testing.T) {
	dir := t.TempDir()
	settings := filepath.Join(dir, ".claude", "settings.json")
	skillMD := filepath.Join(dir, ".claude", "skills", "paws", "SKILL.md")
	if code := Skill([]string{"--settings", settings}); code != 0 {
		t.Fatalf("paws skill exit %d", code)
	}
	if data, err := os.ReadFile(skillMD); err != nil || !strings.Contains(string(data), "name: paws") {
		t.Fatalf("paws skill not installed: %v", err)
	}
	// Reinstall replaces an edited paws copy.
	os.WriteFile(skillMD, []byte("edited"), 0o644)
	if code := Skill([]string{"--settings", settings}); code != 0 {
		t.Fatalf("reinstall exit %d", code)
	}
	if data, _ := os.ReadFile(skillMD); !strings.Contains(string(data), "name: paws") {
		t.Error("reinstall kept the edited copy")
	}
	// Uninstall removes the unedited copy, even though paws was never registered here, and the
	// folders it leaves empty.
	if code := Uninstall([]string{"--hook-only", "--settings", settings}); code != 0 {
		t.Fatalf("uninstall exit %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, ".claude")); err == nil {
		t.Error("uninstall should remove the paws skill and the empty .claude folder")
	}

	// A user's own paws skill (no paws marker) is never replaced.
	own := filepath.Join(dir, "other", ".claude")
	os.MkdirAll(filepath.Join(own, "skills", "paws"), 0o755)
	os.WriteFile(filepath.Join(own, "skills", "paws", "SKILL.md"), []byte("mine"), 0o644)
	if code := Skill([]string{"--settings", filepath.Join(own, "settings.json")}); code == 0 {
		t.Error("paws skill should refuse to replace a skill paws didn't install")
	}
	if got, _ := os.ReadFile(filepath.Join(own, "skills", "paws", "SKILL.md")); string(got) != "mine" {
		t.Error("paws skill replaced a skill it did not install")
	}

	// A settings file outside .claude has no skills dir beside it.
	if code := Skill([]string{"--settings", filepath.Join(dir, "elsewhere", "custom.json")}); code == 0 {
		t.Error("--settings outside .claude should fail")
	}
	if _, err := os.Stat(filepath.Join(dir, "elsewhere", "skills")); err == nil {
		t.Error("--settings outside .claude must not create a skills dir")
	}
}

func TestGlobalSettingsFollowClaudeConfigDir(t *testing.T) {
	home, cfg := t.TempDir(), t.TempDir()
	setHome(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if _, got, code := installTarget([]string{"--global"}); code != -1 || got != filepath.Join(cfg, "settings.json") {
		t.Errorf("with CLAUDE_CONFIG_DIR: got %q (%d), want %q", got, code, filepath.Join(cfg, "settings.json"))
	}
	if got := defaultAdapter().SkillsDirFor(filepath.Join(cfg, "settings.json")); got != filepath.Join(cfg, "skills") {
		t.Errorf("paws skill beside CLAUDE_CONFIG_DIR settings: got %q", got)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if _, got, _ := installTarget([]string{"--global"}); got != filepath.Join(home, ".claude", "settings.json") {
		t.Errorf("without CLAUDE_CONFIG_DIR: got %q", got)
	}
}

// Project and global init write the same command, so a user with both runs the gate once.
func TestProjectAndGlobalHookCommandsMatch(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	repo := enterRepo(t, filepath.Join(home, "repo"))
	Init(nil)
	Init([]string{"--global"})
	cmd := func(path string) string {
		doc, _ := readSettings(path)
		hooks, _ := hooksBlock(doc)
		var pre []struct {
			Hooks []struct {
				Command string `json:"command"`
			} `json:"hooks"`
		}
		json.Unmarshal(hooks["PreToolUse"], &pre)
		return pre[0].Hooks[0].Command
	}
	if p, g := cmd(filepath.Join(repo, ".claude", "settings.json")), cmd(filepath.Join(home, ".claude", "settings.json")); p != g {
		t.Errorf("project %q and global %q differ; Claude Code would run the gate twice", p, g)
	}
}

// Run as the unbound-paws on PATH (installer, native npm), init names it and copies nothing.
func TestInitOnPathWritesTheCommandName(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".local", "bin")
	os.MkdirAll(bin, 0o755)
	if err := os.Symlink(self, filepath.Join(bin, exe("unbound-paws"))); err != nil {
		t.Skip(err)
	}
	t.Setenv("PATH", bin)
	repo := enterRepo(t, filepath.Join(home, "repo"))
	if code := Init(nil); code != 0 {
		t.Fatalf("init exit %d", code)
	}
	doc, _ := readSettings(filepath.Join(repo, ".claude", "settings.json"))
	hooks, _ := hooksBlock(doc)
	var pre []json.RawMessage
	json.Unmarshal(hooks["PreToolUse"], &pre)
	want := "unbound-paws gate"
	if hookGuard() {
		want = guardedCommand(want, "PreToolUse")
	}
	if !containsCommand(pre, want) {
		t.Errorf("want %s, got %s", want, hooks["PreToolUse"])
	}
	if _, err := os.Stat(filepath.Join(home, ".paws", "bin")); err == nil {
		t.Error("init copied the binary although unbound-paws is on PATH")
	}
	if !isPawsCommand("unbound-paws gate") || isPawsCommand("unbound-paws explain") {
		t.Error("isPawsCommand should own exactly `unbound-paws gate`")
	}
}

// npx puts node_modules/.bin on PATH for one run only; init must not name a command from there.
func TestOnPathIgnoresNpxBin(t *testing.T) {
	self, _ := os.Executable()
	bin := filepath.Join(t.TempDir(), "_npx", "abc", "node_modules", ".bin")
	os.MkdirAll(bin, 0o755)
	if err := os.Symlink(self, filepath.Join(bin, exe("unbound-paws"))); err != nil {
		t.Skip(err)
	}
	t.Setenv("PATH", bin)
	if onPath(self) {
		t.Error("onPath trusted an npx node_modules/.bin")
	}
}

// A project init from npx (not on PATH) reuses the global `unbound-paws gate`, so the two
// registrations stay one hook; a global init warns about a project line that differs.
func TestInitKeepsProjectAndGlobalOnOneLine(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	cfg := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	// unbound-paws is installed on PATH (some other build), but init runs off PATH (npx).
	pathBin := filepath.Join(home, "path-bin")
	os.MkdirAll(pathBin, 0o755)
	os.WriteFile(filepath.Join(pathBin, exe("unbound-paws")), []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", pathBin)
	doc := settingsDoc{}
	ensureHooks(doc, "unbound-paws gate", hookGuard())
	writeSettings(filepath.Join(cfg, "settings.json"), doc)
	repo := enterRepo(t, filepath.Join(home, "repo"))
	if code := Init(nil); code != 0 {
		t.Fatalf("init exit %d", code)
	}
	if got := pawsCommandIn(filepath.Join(repo, ".claude", "settings.json")); got != pawsCommandIn(filepath.Join(cfg, "settings.json")) {
		t.Errorf("project init should reuse the global line, got %q", got)
	}
	// A global init (off PATH here) next to a project line it can't match says so.
	t.Setenv("PATH", "")
	os.Remove(filepath.Join(cfg, "settings.json"))
	code, out := captureStdout(t, func() int { return Init([]string{"--global"}) })
	if code != 0 || !strings.Contains(out, "has a different paws hook. Run `unbound-paws init` in "+repo+" too") || strings.Contains(out, "PAWS_MANAGED") {
		t.Errorf("global init should warn about the differing project line: %d %q", code, out)
	}
	// With unbound-paws gone from PATH, reusing the global line would register a hook that can't
	// start: keep the working fallback instead.
	doc = settingsDoc{}
	ensureHooks(doc, "unbound-paws gate", hookGuard())
	writeSettings(filepath.Join(cfg, "settings.json"), doc)
	Init(nil)
	if got := pawsCommandIn(filepath.Join(repo, ".claude", "settings.json")); unguard(got) == "unbound-paws gate" {
		t.Errorf("project init reused unbound-paws gate with no unbound-paws on PATH")
	}
}

// With unbound-paws on PATH, init and init --global write the same guarded command for every event but PreToolUse,
// for every agent: Claude Code runs a command both files name once, and the gate takes a tool call once. Only the
// repo's PreToolUse guard blocks when the binary is gone. A global hook from an older paws, plain, differs: init
// says so.
func TestInitOnPathWritesOneCommandInBothScopes(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, ".local", "bin")
	os.MkdirAll(bin, 0o755)
	if err := os.Symlink(self, filepath.Join(bin, exe("unbound-paws"))); err != nil {
		t.Skip(err)
	}
	t.Setenv("PATH", bin)
	repo := enterRepo(t, filepath.Join(home, "repo"))
	for _, agent := range []string{"claude", "codex"} {
		a := findAgent(agent)
		project, user := a.HookFile(false, repo), a.HookFile(true, "")
		Init([]string{"--agent", agent})
		_, out := captureStdout(t, func() int { return Init([]string{"--agent", agent, "--global"}) })
		plain := a.HookCommand("unbound-paws gate")
		wantP, wantG := plain, plain
		if hookGuard() {
			wantP, wantG = guardRepo.command(plain, "PreToolUse"), guardUser.command(plain, "PreToolUse")
		}
		if p, g := pawsCommandIn(project), pawsCommandIn(user); p != wantP || g != wantG {
			t.Errorf("%s: project %q and global %q, want %q and %q", agent, p, g, wantP, wantG)
		}
		if p, g := stopCommandIn(t, project), stopCommandIn(t, user); p == "" || p != g {
			t.Errorf("%s: the Stop hooks differ: project %q, global %q", agent, p, g)
		}
		if strings.Contains(out, "different paws hook") {
			t.Errorf("%s: the same command in both scopes is no different hook:\n%s", agent, out)
		}
		if !hookGuard() {
			continue
		}
		// An older paws wrote the global hook plain: a different string, so Claude Code ran both.
		doc := settingsDoc{}
		ensureHooksFor(a, doc, a.HookCommand("unbound-paws gate"), unguarded)
		writeSettings(user, doc)
		os.Remove(project)
		_, out = captureStdout(t, func() int { return Init([]string{"--agent", agent}) })
		if !strings.Contains(out, "has a different paws hook. Run `unbound-paws init --global"+agentFlag(a)+"` too") {
			t.Errorf("%s: project init should point at init --global for a plain global hook:\n%s", agent, out)
		}
		// Run again with the project hook already current: it still says so.
		_, out = captureStdout(t, func() int { return Init([]string{"--agent", agent}) })
		if !strings.Contains(out, "already registered") || !strings.Contains(out, "has a different paws hook") {
			t.Errorf("%s: an up-to-date project hook should still point at the plain global one:\n%s", agent, out)
		}
	}
}

// stopCommandIn returns the paws command of the Stop hook in a hook file.
func stopCommandIn(t *testing.T, path string) string {
	t.Helper()
	doc, err := readSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	hooks, _ := hooksBlock(doc)
	var list []struct {
		Hooks []struct {
			Command string `json:"command"`
		} `json:"hooks"`
	}
	json.Unmarshal(hooks["Stop"], &list)
	for _, e := range list {
		for _, h := range e.Hooks {
			if isPawsCommand(h.Command) {
				return h.Command
			}
		}
	}
	return ""
}

// npx puts its own node_modules/.bin first on PATH; an installed unbound-paws further along still
// counts, so a project init through npx reuses the global `unbound-paws gate`.
func TestCliPathLooksPastNpxBin(t *testing.T) {
	dir := t.TempDir()
	npxBin := filepath.Join(dir, "_npx", "x", "node_modules", ".bin")
	local := filepath.Join(dir, ".local", "bin")
	for _, d := range []string{npxBin, local} {
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, exe("unbound-paws")), []byte("#!/bin/sh\n"), 0o755)
	}
	t.Setenv("PATH", npxBin+string(os.PathListSeparator)+local)
	if got := cliPath(); got != filepath.Join(local, exe("unbound-paws")) {
		t.Errorf("cliPath() = %q, want the installed one in %s", got, local)
	}
	// A relative entry after npx's .bin must not turn into a bare-name search that finds npx's copy.
	for _, path := range []string{npxBin, npxBin + string(os.PathListSeparator) + ".", npxBin + string(os.PathListSeparator) + ""} {
		t.Setenv("PATH", path)
		if got := cliPath(); got != "" {
			t.Errorf("cliPath() with PATH %q = %q, want empty", path, got)
		}
	}
}

// A project init next to a global hook from 0.3.0 names the init that fixes it, not the old line.
func TestInitPointsAtGlobalInitForAnOldGlobalHook(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	cfg := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("PATH", "")
	doc := settingsDoc{}
	ensureHooks(doc, `PAWS_MANAGED=1 '`+filepath.Join(home, ".paws", "bin", "paws")+`' gate`, false)
	writeSettings(filepath.Join(cfg, "settings.json"), doc)
	enterRepo(t, filepath.Join(home, "repo"))
	code, out := captureStdout(t, func() int { return Init(nil) })
	if code != 0 || !strings.Contains(out, "has a different paws hook. Run `unbound-paws init --global` too") || strings.Contains(out, "PAWS_MANAGED") {
		t.Errorf("project init should point at init --global without echoing the old line: %d %q", code, out)
	}
}

// Off PATH and not installed anywhere, init says how to install unbound-paws.
func TestInitOffPathSaysHowToInstall(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("PATH", "")
	enterRepo(t, filepath.Join(home, "repo"))
	code, out := captureStdout(t, func() int { return Init(nil) })
	if code != 0 || !strings.Contains(out, "install.sh | bash") {
		t.Errorf("init off PATH should say how to install: %d %q", code, out)
	}
}

// initHome is a temp HOME with every paws and agent folder in it, and the working folder dir.
func initHome(t *testing.T, dir func(home string) string) string {
	t.Helper()
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	d := dir(home)
	os.MkdirAll(d, 0o755)
	t.Chdir(d)
	return home
}

// init in the home folder, with no repo, writes the user settings, which every folder uses: it says so, not "this
// folder only". Outside a repo anywhere else it is this folder only.
func TestInitInHomeSaysEveryFolder(t *testing.T) {
	home := initHome(t, func(home string) string { return home })
	code, out := captureStdout(t, func() int { return Init(nil) })
	if code != 0 || strings.Contains(out, "this folder only") || !strings.Contains(out, "paws is set up for every folder") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	if !hasPawsHook(filepath.Join(home, ".claude", "settings.json")) {
		t.Error("the user settings should hold the hook")
	}
	initHome(t, func(home string) string { return filepath.Join(home, "notes") })
	if _, out := captureStdout(t, func() int { return Init(nil) }); !strings.Contains(out, "paws is set up for this folder only") {
		t.Errorf("outside a repo, not home: %q", out)
	}
}

// A Codex init that fails (a hooks.json it can't parse) exits 1 and doesn't tell the user to trust a hook it never wrote.
func TestInitFailedCodexGetsNoTrustNote(t *testing.T) {
	home := initHome(t, func(home string) string { return filepath.Join(home, "repo") })
	repo := filepath.Join(home, "repo")
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	os.MkdirAll(filepath.Join(repo, ".codex"), 0o755)
	os.WriteFile(filepath.Join(repo, ".codex", "hooks.json"), []byte("not json\n"), 0o644)
	var out string
	code, errOut := capture(t, &os.Stderr, func() int {
		c, o := captureStdout(t, func() int { return Init([]string{"--agent", "codex"}) })
		out = o
		return c
	})
	if code != 1 || strings.Contains(out, "run /hooks") || strings.Contains(out, "paws is set up for") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if data, _ := os.ReadFile(filepath.Join(repo, ".codex", "hooks.json")); string(data) != "not json\n" {
		t.Errorf("hooks.json changed: %q", data)
	}
}

// Codex keeps the trust it recorded for a hook's old command and skips the changed hook without a word: init says so
// loudly when it changes the command of a Codex hook that was there, and not when the command stays.
func TestInitWarnsWhenItChangesACodexHookCommand(t *testing.T) {
	home := initHome(t, func(home string) string { return filepath.Join(home, "repo") })
	repo := filepath.Join(home, "repo")
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	os.MkdirAll(filepath.Join(repo, ".codex"), 0o755)
	old := `'/old/place/paws' gate --agent codex`
	os.WriteFile(filepath.Join(repo, ".codex", "hooks.json"), []byte(`{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"`+old+`","timeout":15}]}]}}`), 0o644)
	initCodex := func() (int, string) {
		return capture(t, &os.Stderr, func() int {
			c, _ := captureStdout(t, func() int { return Init([]string{"--agent", "codex"}) })
			return c
		})
	}
	code, errOut := initCodex()
	if code != 0 || !strings.Contains(errOut, "WARNING: the paws hook command in") || !strings.Contains(errOut, "was: "+old) ||
		!strings.Contains(errOut, "run /hooks and trust the paws hook") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if code, errOut := initCodex(); code != 0 || strings.Contains(errOut, "WARNING") {
		t.Errorf("the command didn't change, yet: exit %d, stderr %q", code, errOut)
	}
}
