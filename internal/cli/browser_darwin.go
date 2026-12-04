//go:build darwin

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
)

// browserFor is `open -b <the browser set for http links> file`. On macOS a .html file opens in whatever app claims
// .html (an editor, once one has registered); LaunchServices keeps the user's web browser as the http handler, and
// with none recorded the browser is Safari, macOS's default.
func browserFor(file string) *exec.Cmd {
	id := "com.apple.Safari"
	if home, err := os.UserHomeDir(); err == nil {
		plist := filepath.Join(home, "Library", "Preferences", "com.apple.LaunchServices", "com.apple.launchservices.secure.plist")
		if out, err := exec.Command("plutil", "-convert", "json", "-o", "-", plist).Output(); err == nil {
			if h := httpHandler(out); h != "" {
				id = h
			}
		}
	}
	return exec.Command("open", "-b", id, file)
}
