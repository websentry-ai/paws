//go:build !windows

package cli

import "os/exec"

// browserFor is nil: macOS and Linux open a local .html file in the browser.
func browserFor(string) *exec.Cmd { return nil }
