package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps SessionStart from spawning the test binary as `sync --background`; tests that
// check the spawn replace spawnSessionSync themselves. It also gives the whole run a temp HOME
// and none of paws's or the agents' variables set, so a test that forgets its own sandbox can't
// reach the real ~/.claude, ~/.codex, ~/.paws or portal, and a run from an agent's shell behaves
// like one from a terminal.
func TestMain(m *testing.M) {
	spawnSessionSync = func(string) {}
	spawnTurnSync = func(string) {}
	dedupeHookCalls = false                    // tests send the gate the same call again; TestGateRunsOnceForTwoCopiesOfAHook turns it on
	interactive = func() bool { return false } // a test run from a terminal must not stop to ask
	defaultCatalogAPI = "http://127.0.0.1:9"   // a test never reaches the hosted portal's catalog

	tmp, err := os.MkdirTemp("", "paws-cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	home := filepath.Join(tmp, "home")
	if err := os.Mkdir(home, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	for _, k := range append([]string{"PAWS_HOME", "PAWS_PORTAL_API", "PAWS_SYNC_INTERVAL", "PAWS_CHECK_INTERVAL",
		"CLAUDE_CONFIG_DIR", "CODEX_HOME"}, agentMarkers...) {
		os.Unsetenv(k)
	}
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}
