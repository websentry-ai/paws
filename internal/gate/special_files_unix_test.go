//go:build unix

package gate

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// hostileFiles puts into dir/.paws a rule file that is a symlink to /dev/zero, one that is a FIFO (no writer: an open
// for reading blocks), one past the size cap, and one good rule whose digest is a symlink to /dev/zero.
func hostileFiles(t *testing.T, dir string) {
	t.Helper()
	p := filepath.Join(dir, ".paws")
	mustMkdir(t, filepath.Join(p, "digests"))
	if err := os.Symlink("/dev/zero", filepath.Join(p, "zero.md")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(p, "fifo.md"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(p, "big.md"), "---\nname: big\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n"+strings.Repeat("x", MaxRuleFile))
	mustWrite(t, filepath.Join(p, "good.md"), "---\nname: good\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n  on_miss: digest\n  digest: digests/d.md\n---\n")
	if err := os.Symlink("/dev/zero", filepath.Join(p, "digests", "d.md")); err != nil {
		t.Fatal(err)
	}
}

// within runs fn and fails the test if it takes longer than 2 s: reading /dev/zero or opening a FIFO never returns.
func within(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { fn(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s didn't return within 2 s", what)
	}
}

// In an untrusted repo, the gate counts the rule files by name and opens none: /dev/zero and a FIFO can't stall it.
func TestUntrustedRepoNeverOpensItsFiles(t *testing.T) {
	repo := trustEnv(t)
	hostileFiles(t, repo)
	var res Result
	within(t, "Collect in an untrusted repo", func() { res = Collect(repo) })
	if got := res.OffRules(); got != 6 { // a, broken, zero, fifo, big, good
		t.Errorf("6 rule files counted by name, got %d", got)
	}
}

// In a trusted repo (and in the trust listing), a rule file that isn't a regular file, or is past the cap, is skipped
// with its reason; a digest that isn't a regular file isn't read; the rest still load.
func TestTrustedRepoSkipsSpecialFiles(t *testing.T) {
	repo := trustEnv(t)
	hostileFiles(t, repo)
	trust(t, repo)
	for name, load := range map[string]func() ([]FileError, []string){
		"Collect": func() ([]FileError, []string) { r := Collect(repo); return r.Errs, ruleNames(r) },
		"RootRules": func() ([]FileError, []string) {
			o, _ := RootRules(RealPath(repo))
			return o.Errs, ruleNames(Result{Rules: o.Rules})
		},
	} {
		var errs []FileError
		var names []string
		within(t, name, func() { errs, names = load() })
		why := map[string]string{}
		for _, fe := range errs {
			why[filepath.Base(fe.Path)] = fe.Err.Error()
		}
		if !strings.Contains(why["zero.md"], "not a regular file") || !strings.Contains(why["fifo.md"], "not a regular file") ||
			!strings.Contains(why["big.md"], "over the 256 KB limit") {
			t.Errorf("%s: each special file skipped with its reason: %v", name, why)
		}
		if !strings.Contains(strings.Join(names, ","), "good") {
			t.Errorf("%s: the good rule still loads: %v", name, names)
		}
	}
	var r Result
	within(t, "Collect", func() { r = Collect(repo) })
	for _, rl := range r.Rules {
		if rl.Name == "good" {
			var problem string
			within(t, "Digest", func() { _, problem = Digest(rl) })
			if !strings.Contains(problem, "not a regular file") {
				t.Errorf("a digest that is /dev/zero isn't read: %q", problem)
			}
		}
	}
}

// A folder the trust walk can enter but not list (mode 0111) hides what's in it: RootRules says the listing is
// incomplete and names the folder, though Collect, which never lists it, still loads a .paws inside once trusted.
func TestRootRulesReportsAFolderItCantRead(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any folder")
	}
	repo := trustEnv(t)
	locked := filepath.Join(repo, "locked")
	mustMkdir(t, filepath.Join(locked, ".paws"))
	mustWrite(t, filepath.Join(locked, ".paws", "hidden.md"), "---\nname: hidden\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n")
	if err := os.Chmod(locked, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	_, err := RootRules(RealPath(repo))
	if err == nil || !strings.Contains(err.Error(), "can't read "+RealPath(locked)) {
		t.Errorf("the listing is incomplete and names the folder: %v", err)
	}
	// A .paws itself unreadable inside: incomplete too.
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(locked, ".paws", "more")
	mustMkdir(t, sub)
	if err := os.Chmod(sub, 0o111); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sub, 0o755) })
	if _, err := RootRules(RealPath(repo)); err == nil || !strings.Contains(err.Error(), "can't read "+RealPath(sub)) {
		t.Errorf("an unreadable folder inside a .paws makes the listing incomplete: %v", err)
	}
}
