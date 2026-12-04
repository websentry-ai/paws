//go:build linux

package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// browserFor is `gio launch <the default web browser's .desktop file> file`, or nil. xdg-open hands a .html file to
// whatever app claims text/html; xdg-settings names the web browser.
func browserFor(file string) *exec.Cmd {
	out, err := exec.Command("xdg-settings", "get", "default-web-browser").Output()
	if err != nil {
		return nil
	}
	home, _ := os.UserHomeDir()
	if desktop := desktopFile(strings.TrimSpace(string(out)), xdgAppDirs(home, os.Getenv("XDG_DATA_HOME"), os.Getenv("XDG_DATA_DIRS"))); desktop != "" {
		return exec.Command("gio", "launch", desktop, file)
	}
	return nil
}

// xdgAppDirs are the applications folders a .desktop file is looked up in, the user's first.
func xdgAppDirs(home, dataHome, dataDirs string) []string {
	if dataHome == "" {
		dataHome = filepath.Join(home, ".local", "share")
	}
	if dataDirs == "" {
		dataDirs = "/usr/local/share:/usr/share"
	}
	dirs := []string{filepath.Join(dataHome, "applications")}
	for _, d := range filepath.SplitList(dataDirs) {
		dirs = append(dirs, filepath.Join(d, "applications"))
	}
	return dirs
}
