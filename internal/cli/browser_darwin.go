//go:build darwin

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
)

// browserFor is `open -b <the browser set for http links> file`, or nil. On macOS a .html file opens in whatever app
// claims .html (an editor, once one has registered); LaunchServices keeps the user's web browser as the http handler.
func browserFor(file string) *exec.Cmd {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	plist := filepath.Join(home, "Library", "Preferences", "com.apple.LaunchServices", "com.apple.launchservices.secure.plist")
	out, err := exec.Command("plutil", "-convert", "json", "-o", "-", plist).Output()
	if err != nil {
		return nil
	}
	if id := httpHandler(out); id != "" {
		return exec.Command("open", "-b", id, file)
	}
	return nil
}
