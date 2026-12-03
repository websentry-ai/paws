//go:build windows

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// runnable is exec.Command, but a .cmd or .bat (npm.cmd, npm's unbound-paws.cmd shim) runs through cmd.exe, as
// Windows runs batch files: cmd /d /s /c ""<file>" <args>", with each argument quoted.
func runnable(name string, args ...string) *exec.Cmd {
	if ext := strings.ToLower(filepath.Ext(name)); ext != ".cmd" && ext != ".bat" {
		return exec.Command(name, args...)
	}
	comspec := os.Getenv("ComSpec")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	line := `"` + name + `"`
	for _, a := range args {
		line += ` "` + a + `"`
	}
	cmd := exec.Command(comspec)
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `/d /s /c "` + line + `"`}
	return cmd
}

// ownedByMe is true on Windows: the user's profile holds the copy, and ACLs decide who may replace it.
func ownedByMe(os.FileInfo) bool { return true }
