package cli

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

// writeFile writes data to path, making its folders first.
func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// enterRepo makes dir a git repo (a .git folder is all paws looks for) and the working directory, and returns dir.
func enterRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	return dir
}

// swap sets *p to v until the test ends.
func swap[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

// captureStdout runs fn and returns its exit code and what it printed to stdout.
func captureStdout(t *testing.T, fn func() int) (int, string) {
	return capture(t, &os.Stdout, fn)
}

// capture runs fn with *f redirected and returns its exit code and what went to *f.
func capture(t *testing.T, f **os.File, fn func() int) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := *f
	*f = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	code := fn()
	*f = old
	w.Close()
	return code, <-done
}

// withStdin makes stdin a pipe holding input.
func withStdin(t *testing.T, input string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	w.WriteString(input)
	w.Close()
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; r.Close() })
}

// setHome makes dir the home folder until the test ends: HOME, and USERPROFILE, which os.UserHomeDir reads on Windows.
func setHome(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
}
