package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sandbox points every folder paws writes at a temp dir and runs in an empty one, so a command that ran instead of
// printing its help would touch nothing real.
func sandbox(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("PAWS_PORTAL_API", "")
	t.Chdir(t.TempDir())
	return home
}

// output runs paws with args and returns its exit code, stdout and stderr.
func output(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	oldOut, oldErr, oldIn := os.Stdout, os.Stderr, os.Stdin
	ro, wo, _ := os.Pipe()
	re, we, _ := os.Pipe()
	null, _ := os.Open(os.DevNull)
	os.Stdout, os.Stderr, os.Stdin = wo, we, null
	// Read while paws writes: a Windows pipe holds far less than the usage text, so a write would block.
	out, errOut := make(chan []byte), make(chan []byte)
	go func() { b, _ := io.ReadAll(ro); out <- b }()
	go func() { b, _ := io.ReadAll(re); errOut <- b }()
	code := run(args)
	wo.Close()
	we.Close()
	os.Stdout, os.Stderr, os.Stdin = oldOut, oldErr, oldIn
	null.Close()
	return code, string(<-out), string(<-errOut)
}

// `help`, --help and -h print the usage on stdout and exit 0; no command, or an unknown one, prints it on stderr.
func TestHelpGoesToStdout(t *testing.T) {
	sandbox(t)
	for _, a := range []string{"help", "--help", "-h"} {
		if code, out, errOut := output(t, a); code != 0 || !strings.Contains(out, "unbound-paws gate") || errOut != "" {
			t.Errorf("%s: exit %d, stdout %d bytes, stderr %q", a, code, len(out), errOut)
		}
	}
	for _, args := range [][]string{{}, {"nope"}} {
		if code, out, errOut := output(t, args...); code != 2 || out != "" || !strings.Contains(errOut, "unbound-paws gate") {
			t.Errorf("%q: exit %d, stdout %q", args, code, out)
		}
	}
}

// `<command> --help` (and -h) prints that command's usage on stdout and exits 0, for every command a person types,
// and does nothing else.
func TestEveryCommandTakesHelp(t *testing.T) {
	home := sandbox(t)
	for _, c := range []string{"gate", "init", "uninstall", "skill", "trust", "untrust", "explain", "add", "remove", "list", "search",
		"ui", "login", "logout", "sync", "scan", "validate", "index", "pin", "update"} {
		for _, flag := range []string{"--help", "-h"} {
			code, out, errOut := output(t, c, flag)
			if code != 0 || !strings.Contains(out, "unbound-paws "+c) || !strings.HasPrefix(out, "Usage:\n") || errOut != "" {
				t.Errorf("%s %s: exit %d, stdout %q, stderr %q", c, flag, code, out, errOut)
			}
		}
	}
	if code, out, _ := output(t, "init", "--global", "--help"); code != 0 || !strings.Contains(out, "unbound-paws init") {
		t.Errorf("init --global --help: exit %d, %q", code, out)
	}
	if entries, _ := os.ReadDir(home); len(entries) != 0 {
		t.Errorf("--help wrote to HOME: %v", entries)
	}
	if entries, _ := os.ReadDir("."); len(entries) != 0 {
		t.Errorf("--help wrote to the working folder: %v", entries)
	}
	for _, args := range [][]string{{"explain", "--tool", "Edit", "--help"}, {"explain", "--event", "pre-tool", "-h"}} {
		if code, out, _ := output(t, args...); code != 0 || !strings.HasPrefix(out, "Usage:\n") {
			t.Errorf("%q: exit %d, %q", args, code, out)
		}
	}
	// explain's command is its own: `explain git commit -h` dry-runs `git commit -h`.
	if code, out, _ := output(t, "explain", "git", "commit", "-h"); code != 0 || strings.HasPrefix(out, "Usage:") {
		t.Errorf("explain git commit -h: exit %d, %q", code, out)
	}
}
