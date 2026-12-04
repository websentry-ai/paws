//go:build !windows && !darwin && !linux

package cli

import "os/exec"

// browserFor is nil: paws opens the file as the system does.
func browserFor(string) *exec.Cmd { return nil }
