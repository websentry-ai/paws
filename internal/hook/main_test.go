package hook

import (
	"os"
	"testing"
)

// TestMain points HOME at a temp folder and clears CLAUDE_CONFIG_DIR and PAWS_HOME, so a call that names a skill is
// never resolved against the developer's own installed skills.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "paws-hook-test")
	if err != nil {
		panic(err)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	os.Unsetenv("PAWS_HOME")
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// setHome makes dir the home folder until the test ends: HOME, and USERPROFILE, which os.UserHomeDir reads on Windows.
func setHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}
