package cli

import (
	"os"
	"testing"
)

// TestMain keeps SessionStart from spawning the test binary as `sync --background`; tests that
// check the spawn replace spawnSessionSync themselves.
func TestMain(m *testing.M) {
	spawnSessionSync = func(string) {}
	spawnTurnSync = func(string) {}
	interactive = func() bool { return false } // a test run from a terminal must not stop to ask
	defaultCatalogAPI = "http://127.0.0.1:9"   // a test never reaches the hosted portal's catalog
	os.Exit(m.Run())
}
