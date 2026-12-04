//go:build darwin

package cli

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// paws ui's file opens with the http handler LaunchServices names, read from the user's plist with plutil; without
// one, browserFor is nil and the file opens as before.
func TestBrowserForReadsLaunchServices(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if cmd := browserFor("/tmp/paws-ui-1.html"); cmd != nil {
		t.Errorf("no LaunchServices plist, yet %v", cmd.Args)
	}
	dir := filepath.Join(home, "Library", "Preferences", "com.apple.LaunchServices")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "com.apple.launchservices.secure.plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>LSHandlers</key><array>
<dict><key>LSHandlerContentType</key><string>public.html</string><key>LSHandlerRoleAll</key><string>com.microsoft.vscode</string></dict>
<dict><key>LSHandlerURLScheme</key><string>http</string><key>LSHandlerRoleAll</key><string>org.mozilla.firefox</string></dict>
</array></dict></plist>`), 0o644)
	cmd := browserFor("/tmp/paws-ui-1.html")
	if cmd == nil || !slices.Equal(cmd.Args, []string{"open", "-b", "org.mozilla.firefox", "/tmp/paws-ui-1.html"}) {
		t.Errorf("got %v", cmd)
	}
}
