package gate

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/websentry-ai/paws/internal/rule"
)

// TestMain points HOME at a temp folder and clears PAWS_HOME, CLAUDE_CONFIG_DIR and CODEX_HOME, so no test reads or
// writes the developer's own rules, audit log or skills. A test that needs one of them sets it with t.Setenv.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "paws-gate-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	for _, k := range []string{"PAWS_HOME", "CLAUDE_CONFIG_DIR", "CODEX_HOME"} {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// dryRun turns on DryRun until the test ends.
func dryRun(t *testing.T) {
	DryRun = true
	t.Cleanup(func() { DryRun = false })
}

// requireRule is a pre-tool rule file named name that requires skill on every call.
func requireRule(name, skill string) string {
	return "---\nname: " + name + "\nevent: pre-tool\naction:\n  type: require-skill\n  skill: " + skill + "\n---\n"
}

// skillRule is requireRule for skill s.
func skillRule(name string) string { return requireRule(name, "s") }

func mustRule(t *testing.T, md string) *rule.Rule {
	t.Helper()
	r, err := rule.Parse([]byte(md), "test.md")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return r
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

// mustWrite writes content to p, making p's folder first.
func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// setHome makes dir the home folder until the test ends: HOME, and USERPROFILE, which os.UserHomeDir reads on Windows.
func setHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}
