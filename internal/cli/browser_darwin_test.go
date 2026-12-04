//go:build darwin

package cli

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// paws ui's file opens with the http handler LaunchServices names, read from the user's plist with plutil; with
// none recorded, macOS's default browser is Safari.
func TestBrowserForReadsLaunchServices(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if cmd := browserFor("/tmp/paws-ui-1.html"); !slices.Equal(cmd.Args, []string{"open", "-b", "com.apple.Safari", "/tmp/paws-ui-1.html"}) {
		t.Errorf("no LaunchServices plist: %v, want Safari", cmd.Args)
	}
	dir := filepath.Join(home, "Library", "Preferences", "com.apple.LaunchServices")
	os.MkdirAll(dir, 0o755)
	// An editor took .html, and no http handler was ever picked: still Safari, not the editor.
	os.WriteFile(filepath.Join(dir, "com.apple.launchservices.secure.plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>LSHandlers</key><array>
<dict><key>LSHandlerContentType</key><string>public.html</string><key>LSHandlerRoleAll</key><string>com.microsoft.vscode</string></dict>
</array></dict></plist>`), 0o644)
	if cmd := browserFor("/tmp/paws-ui-1.html"); !slices.Equal(cmd.Args, []string{"open", "-b", "com.apple.Safari", "/tmp/paws-ui-1.html"}) {
		t.Errorf("no http handler: %v, want Safari", cmd.Args)
	}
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

// When open -b fails (the browser LaunchServices names is gone), paws ui's file opens as before, with plain open.
func TestOpenBrowserFallsBackWhenTheBrowserFails(t *testing.T) {
	home, bin := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	log := filepath.Join(bin, "open.log")
	os.WriteFile(filepath.Join(bin, "open"), []byte("#!/bin/sh\necho \"$*\" >> '"+log+"'\n[ \"$1\" != -b ]\n"), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := filepath.Join(home, "Library", "Preferences", "com.apple.LaunchServices")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "com.apple.launchservices.secure.plist"), []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>LSHandlers</key><array>
<dict><key>LSHandlerURLScheme</key><string>http</string><key>LSHandlerRoleAll</key><string>org.example.gone</string></dict>
</array></dict></plist>`), 0o644)
	openBrowser("/tmp/paws-ui-1.html")
	for i := 0; i < 50; i++ { // the fallback open is started, not waited for
		if data, _ := os.ReadFile(log); string(data) == "-b org.example.gone /tmp/paws-ui-1.html\n/tmp/paws-ui-1.html\n" {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	data, _ := os.ReadFile(log)
	t.Errorf("open was run as %q", data)
}
