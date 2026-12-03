//go:build !windows

package cli

import "os/exec"

// runnable is exec.Command (Windows runs a .cmd through cmd.exe: see runnable_windows.go).
func runnable(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }
