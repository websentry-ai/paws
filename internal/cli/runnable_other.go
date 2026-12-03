//go:build !windows

package cli

import (
	"os"
	"os/exec"
	"syscall"
)

// runnable is exec.Command (Windows runs a .cmd through cmd.exe: see runnable_windows.go).
func runnable(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }

// ownedByMe reports whether this user owns the file, as the shell's test -O.
func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return !ok || int(st.Uid) == os.Geteuid()
}
