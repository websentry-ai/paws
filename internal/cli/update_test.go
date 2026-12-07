package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/websentry-ai/paws/internal/codex"
	"github.com/websentry-ai/paws/internal/gate"
)

func TestDetectInstall(t *testing.T) {
	for path, want := range map[string]string{
		"/opt/homebrew/Caskroom/unbound-paws/0.5.1/unbound-paws":                      "brew upgrade --cask unbound-paws",
		"/home/linuxbrew/.linuxbrew/Caskroom/unbound-paws/0.5.1/unbound-paws":         "brew upgrade --cask unbound-paws",
		"/usr/local/lib/node_modules/unbound-paws/bin/paws.js":                        "npm install -g --prefix /usr/local unbound-paws@latest",
		"/Users/me/.nvm/versions/node/v22.1.0/lib/node_modules/unbound-paws/bin/paws": "npm install -g --prefix /Users/me/.nvm/versions/node/v22.1.0 unbound-paws@latest",
		`C:\Users\me\AppData\Roaming\npm\node_modules\unbound-paws\bin\paws.exe`:      "", // npm can't replace a running paws.exe
		"/Users/me/.npm/_npx/1a2b/node_modules/unbound-paws/bin/paws":                 "",
		"/Users/me/.bun/install/global/node_modules/unbound-paws/bin/paws":            "", // bun, yarn, pnpm: not npm
		"/Users/me/.local/bin/unbound-paws":                                           "release",
		"/opt/tools/unbound-paws":                                                     "release",
		`C:\Users\me\.local\bin\unbound-paws.exe`:                                     "release", // install.ps1 and install.cmd
	} {
		m := detectInstall(path)
		got := m.kind
		if m.kind == "brew" || m.kind == "npm" {
			// npm.cmd on Windows
			got = strings.TrimSuffix(filepath.Base(m.cmd[0]), ".cmd") + " " + strings.ReplaceAll(strings.Join(m.cmd[1:], " "), `\`, "/")
		}
		if got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.6.0", "0.5.1", true}, {"0.5.1", "0.5.1", false}, {"0.5.1", "0.6.0", false}, {"1.0.0", "0.10.0", true},
		{"0.4.0", "0.4.0-rc.10", true}, {"0.4.0-rc.10", "0.4.0-rc.9", true}, {"0.4.0-rc.9", "0.4.0", false},
	} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

// fakeBin, when set, is the release's paws in place of script(version).
var fakeBin string

// script is a fake paws for the release tests: `version` prints its version, and `update --finish` touches $MARK.
func script(version string) string {
	return "#!/bin/sh\ncase \"$1\" in\n  version) echo \"paws " + version + "\" ;;\n  update) echo \"$2\" >> \"$MARK\" ;;\nesac\n"
}

// releaseServer serves a latest release at version with a paws archive for this OS and CPU; sums replaces
// checksums.txt when set. It counts the requests it gets.
func fakeReleases(t *testing.T, version string, sums func(asset string, sum string) string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte(script(version))
	if fakeBin != "" {
		body = []byte(fakeBin)
	}
	tw.WriteHeader(&tar.Header{Name: "paws", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
	tw.Write(body)
	tw.Close()
	gz.Close()
	archive := buf.Bytes()
	asset := fmt.Sprintf("paws_%s_%s_%s.tar.gz", version, runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(archive)
	checksums := hex.EncodeToString(sum[:]) + "  " + asset + "\n"
	if sums != nil {
		checksums = sums(asset, hex.EncodeToString(sum[:]))
	}
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		switch r.URL.Path {
		case "/repos/" + releaseRepo + "/releases/latest":
			json.NewEncoder(w).Encode(map[string]string{"tag_name": "v" + version})
		case "/" + releaseRepo + "/releases/download/v" + version + "/" + asset:
			w.Write(archive)
		case "/" + releaseRepo + "/releases/download/v" + version + "/checksums.txt":
			w.Write([]byte(checksums))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// updateEnv is a sandboxed laptop: every paws and agent folder in a temp HOME, a bin folder alone on PATH (with the
// system's tools) holding an installed paws at version installed, run as a person in a terminal.
func updateEnv(t *testing.T, installed string) (bin, mark string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake paws is a shell script")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	for _, k := range agentMarkers {
		t.Setenv(k, "")
	}
	dir := filepath.Join(home, "bin")
	os.MkdirAll(dir, 0o755)
	bin = filepath.Join(dir, cliName)
	os.WriteFile(bin, []byte(script(installed)), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	mark = filepath.Join(home, "finish.log")
	t.Setenv("MARK", mark)
	oldSelf, oldVersion, oldInteractive := selfPath, Version, interactive
	selfPath = func() (string, error) { return bin, nil }
	Version = installed
	interactive = func() bool { return true }
	t.Cleanup(func() { selfPath, Version, interactive = oldSelf, oldVersion, oldInteractive })
	t.Chdir(home)
	return bin, mark
}

// A release install is replaced in place by the latest release, checked against checksums.txt, and the new binary
// then refreshes the hook (update --finish).
func TestUpdateReplacesAReleaseInstall(t *testing.T) {
	bin, mark := updateEnv(t, "1.0.0")
	srv, _ := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	code, out := captureStdout(t, func() int { return Update(nil) })
	if code != 0 || !strings.Contains(out, "Updating unbound-paws 1.0.0 to 9.9.9") || !strings.Contains(out, "Updated to 9.9.9") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if data, _ := os.ReadFile(bin); string(data) != script("9.9.9") {
		t.Errorf("the binary wasn't replaced: %q", data)
	}
	if data, _ := os.ReadFile(mark); strings.TrimSpace(string(data)) != "--finish" {
		t.Errorf("the new binary's update --finish didn't run: %q", data)
	}
}

// A download whose checksum doesn't match checksums.txt is refused, and the installed binary stays.
func TestUpdateRefusesAChecksumMismatch(t *testing.T) {
	bin, _ := updateEnv(t, "1.0.0")
	srv, _ := fakeReleases(t, "9.9.9", func(asset, sum string) string { return strings.Repeat("0", 64) + "  " + asset + "\n" })
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	code, errOut := capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return Update(nil) }); return c })
	if code != 1 || !strings.Contains(errOut, "checksum mismatch") || !strings.Contains(errOut, "Nothing changed") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if data, _ := os.ReadFile(bin); string(data) != script("1.0.0") {
		t.Errorf("the binary changed: %q", data)
	}
}

// The latest release installed: update says so and downloads nothing. --check only compares.
func TestUpdateAlreadyLatestAndCheck(t *testing.T) {
	bin, _ := updateEnv(t, "9.9.9")
	srv, n := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	if code, out := captureStdout(t, func() int { return Update(nil) }); code != 0 || !strings.Contains(out, "unbound-paws 9.9.9 is the latest release") || n.Load() != 1 {
		t.Errorf("exit %d, stdout %q, requests %d", code, out, n.Load())
	}
	Version = "1.0.0"
	if code, out := captureStdout(t, func() int { return Update([]string{"--check"}) }); code != 0 || !strings.Contains(out, "1.0.0 is installed; 9.9.9 is out") {
		t.Errorf("--check: exit %d, stdout %q", code, out)
	}
	if data, _ := os.ReadFile(bin); string(data) != script("9.9.9") {
		t.Errorf("--check changed the binary")
	}
}

// An agent never updates paws, and neither does a run without a terminal; a source build refuses too. None of them
// asks the release server anything.
func TestUpdateRefusals(t *testing.T) {
	bin, _ := updateEnv(t, "1.0.0")
	srv, n := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	for _, k := range agentMarkers {
		t.Setenv(k, "1")
		code, errOut := capture(t, &os.Stderr, func() int { return Update(nil) })
		t.Setenv(k, "")
		if code != 1 || !strings.Contains(errOut, k+" is set, so an agent runs this") {
			t.Errorf("%s: exit %d, stderr %q", k, code, errOut)
		}
	}
	interactive = func() bool { return false }
	if code, errOut := capture(t, &os.Stderr, func() int { return Update(nil) }); code != 1 || !strings.Contains(errOut, "run it in a terminal") {
		t.Errorf("no terminal: exit %d, stderr %q", code, errOut)
	}
	if n.Load() != 0 {
		t.Errorf("a refused update asked the release server %d time(s)", n.Load())
	}
	interactive = func() bool { return true }
	Version = "0.2.0-dev"
	if code, errOut := capture(t, &os.Stderr, func() int { return Update(nil) }); code != 1 || !strings.Contains(errOut, "this is a source build") {
		t.Errorf("source build: exit %d, stderr %q", code, errOut)
	}
	if data, _ := os.ReadFile(bin); string(data) != script("1.0.0") {
		t.Errorf("a refused update changed the binary")
	}
}

// A Homebrew or npm install updates through its own tool (here a fake on PATH that records its arguments), and the
// binary the shell runs then refreshes the hook.
func TestUpdateRunsBrewOrNpm(t *testing.T) {
	for _, c := range []struct{ name, rel, tool, want string }{
		{"brew", "Caskroom/unbound-paws/1.0.0/unbound-paws", "bin/brew", "upgrade --cask unbound-paws"},
		{"npm", "lib/node_modules/unbound-paws/bin/paws", "bin/npm", "install -g --prefix PREFIX unbound-paws@latest"},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin, mark := updateEnv(t, "1.0.0")
			srv, _ := fakeReleases(t, "9.9.9", nil)
			t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
			prefix := filepath.Join(filepath.Dir(filepath.Dir(bin)), "prefix")
			os.MkdirAll(prefix, 0o755)
			prefix, _ = filepath.EvalSymlinks(prefix) // what paws sees: the real path (macOS: /private/var)
			installed := filepath.Join(prefix, c.rel)
			os.MkdirAll(filepath.Dir(installed), 0o755)
			os.WriteFile(installed, []byte(script("1.0.0")), 0o755)
			os.Remove(bin)
			os.Symlink(installed, bin) // as the cask and npm link the command
			args := filepath.Join(prefix, "args.txt")
			os.MkdirAll(filepath.Join(prefix, "bin"), 0o755)
			// The tool records its arguments and installs 9.9.9 in place, as brew and npm would.
			os.WriteFile(filepath.Join(prefix, c.tool), []byte("#!/bin/sh\necho \"$@\" > "+args+"\ncat > "+installed+" <<'EOF'\n"+script("9.9.9")+"EOF\n"), 0o755)
			code, out := captureStdout(t, func() int { return Update(nil) })
			if code != 0 || !strings.Contains(out, "Running: "+filepath.Join(prefix, c.tool)) {
				t.Fatalf("exit %d, stdout %q", code, out)
			}
			want := strings.ReplaceAll(c.want, "PREFIX", prefix)
			if got, _ := os.ReadFile(args); strings.TrimSpace(string(got)) != want {
				t.Errorf("%s ran with %q, want %q", c.tool, got, want)
			}
			if data, _ := os.ReadFile(mark); strings.TrimSpace(string(data)) != "--finish" {
				t.Errorf("update --finish didn't run: %q", data)
			}
		})
	}
}

// Another unbound-paws later on PATH is named: it stays at its version.
func TestUpdateWarnsOfAShadowedCopy(t *testing.T) {
	bin, _ := updateEnv(t, "1.0.0")
	srv, _ := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	other := filepath.Join(filepath.Dir(filepath.Dir(bin)), "other")
	os.MkdirAll(other, 0o755)
	os.WriteFile(filepath.Join(other, cliName), []byte(script("0.1.0")), 0o755)
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+other+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	code, out := captureStdout(t, func() int { return Update(nil) })
	if code != 0 || !strings.Contains(out, "other/"+cliName+" is also on PATH") || !strings.Contains(out, "stays at its version") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
}

// update --finish rewrites paws's hook entries where this version writes them differently, keeping the command.
func TestUpdateFinishRewritesHookEntries(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Chdir(home)
	settings := filepath.Join(home, ".claude", "settings.json")
	os.MkdirAll(filepath.Dir(settings), 0o755)
	cmd := `"$HOME/.paws/bin/paws" gate`
	old := `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":` + jsonQuote(cmd) + `,"timeout":5}]}]},"model":"haiku"}`
	os.WriteFile(settings, []byte(old), 0o644)
	if code, out := captureStdout(t, func() int { return Update([]string{"--finish"}) }); code != 0 || !strings.Contains(out, "updated the paws hook entries") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	data, _ := os.ReadFile(settings)
	if !strings.Contains(string(data), `"timeout": 15`) || !strings.Contains(string(data), `"Stop"`) || !strings.Contains(string(data), `"model": "haiku"`) ||
		pawsCommandIn(settings) != cmd {
		t.Errorf("settings after --finish: %s", data)
	}
	if code, out := captureStdout(t, func() int { return Update([]string{"--finish"}) }); code != 0 || out != "" {
		t.Errorf("a second --finish: exit %d, %q", code, out)
	}
}

func jsonQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

// The gate denies an agent's command that runs paws update, however it is spelled; a commit message that only names
// both passes.
func TestGateDeniesAnAgentRunningUpdate(t *testing.T) {
	for _, cmd := range []string{"unbound-paws update", "npx unbound-paws@latest update", "~/.local/bin/unbound-paws update --check",
		"env -u CLAUDECODE script -q /dev/null unbound-paws update", `bash -c "paws update"`, "/opt/homebrew/bin/unbound-paws update",
		"P=unbound-paws; env -u CLAUDECODE $P update", "p=paws; ${p} update",
		"echo update | xargs unbound-paws", "xargs -I{} unbound-paws update", "npm exec unbound-paws update", "pnpm dlx unbound-paws update",
		`find . -maxdepth 0 -exec unbound-paws update \;`, "c=update; unbound-paws $c"} {
		if !runsUpdate(cmd) {
			t.Errorf("%q runs update", cmd)
		}
		if d := decide("PreToolUse", []gate.Event{{Tool: "Bash", Target: cmd}}, nil); d.Verdict != gate.Deny || !strings.Contains(d.Reason, "only the user updates paws") {
			t.Errorf("%q: %+v", cmd, d)
		}
	}
	for _, cmd := range []string{"git commit -m 'update paws docs'", "brew update", "npm update", "unbound-paws sync",
		"git commit -m 'Document paws update'", "echo 'paws update'", "grep -n update ~/paws/README.md",
		"cat x | sh", "bash", "script", // a bare shell must not crash the check (the gate would fail open)
		"echo unbound-paws update", "git log --grep unbound-paws update"} {
		if runsUpdate(cmd) {
			t.Errorf("%q doesn't run paws update", cmd)
		}
	}
}

// A release from before `update` doesn't know `update --finish` (an unknown command, exit 2): the update still
// succeeds, quietly.
func TestUpdateToAReleaseWithoutFinish(t *testing.T) {
	bin, _ := updateEnv(t, "1.0.0")
	old := "#!/bin/sh\ncase \"$1\" in\n  version) echo \"paws 9.9.9\" ;;\n  *) echo \"paws: unknown command \\\"$1\\\"\" >&2; exit 2 ;;\nesac\n"
	fakeBin = old
	t.Cleanup(func() { fakeBin = "" })
	srv, _ := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	var out string
	code, errOut := capture(t, &os.Stderr, func() int {
		c, o := captureStdout(t, func() int { return Update(nil) })
		out = o
		return c
	})
	if code != 0 || !strings.Contains(out, "Updated to 9.9.9") || strings.Contains(errOut, "unknown command") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if data, _ := os.ReadFile(bin); string(data) != old {
		t.Errorf("the binary wasn't replaced: %q", data)
	}
}

// The version compared is the target's (the copy the shell runs), not this binary's: running a current copy doesn't
// leave an older PATH copy behind as "latest".
func TestUpdateComparesTheTargetsVersion(t *testing.T) {
	bin, _ := updateEnv(t, "1.0.0")
	srv, _ := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	self := filepath.Join(t.TempDir(), "paws")
	os.WriteFile(self, []byte(script("9.9.9")), 0o755)
	selfPath = func() (string, error) { return self, nil }
	Version = "9.9.9"
	code, out := captureStdout(t, func() int { return Update(nil) })
	if code != 0 || !strings.Contains(out, "Updating unbound-paws 1.0.0 to 9.9.9") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	if data, _ := os.ReadFile(bin); string(data) != script("9.9.9") {
		t.Errorf("the shell's copy wasn't updated: %q", data)
	}
}

// npm on Windows puts unbound-paws.cmd on PATH beside node_modules: an npm install, but one paws can't update while
// its paws.exe runs from the package folder, so it says to run npm.
func TestDetectInstallWindowsNpmShim(t *testing.T) {
	prefix := t.TempDir()
	os.MkdirAll(filepath.Join(prefix, "node_modules", "unbound-paws"), 0o755)
	os.WriteFile(filepath.Join(prefix, "node_modules", "unbound-paws", "package.json"), []byte("{}"), 0o644)
	m := detectInstall(filepath.Join(prefix, "unbound-paws.cmd"))
	if m.kind != "" || !strings.Contains(m.why, "npm install -g unbound-paws@latest") {
		t.Errorf("%+v", m)
	}
	if m := detectInstall(filepath.Join(t.TempDir(), "unbound-paws.cmd")); m.kind != "" {
		t.Errorf("a .cmd with no package beside it (pnpm, scoop) must not be replaced: %+v", m)
	}
}

// npx puts node_modules/.bin on PATH for its run: that copy isn't the user's, and isn't the one updated.
func TestUpdateSkipsNpxBin(t *testing.T) {
	bin, _ := updateEnv(t, "1.0.0")
	npx := filepath.Join(t.TempDir(), "node_modules", ".bin")
	os.MkdirAll(npx, 0o755)
	os.WriteFile(filepath.Join(npx, cliName), []byte(script("1.0.0")), 0o755)
	t.Setenv("PATH", npx+string(os.PathListSeparator)+os.Getenv("PATH"))
	if got := pathCopies(); len(got) != 1 || got[0] != realPath(bin) {
		t.Errorf("copies %v, want only %s", got, bin)
	}
}

// update --finish fails, so the update says to run init again, when the hook's copy needs replacing and can't be.
func TestUpdateFinishReportsAFailedHookCopy(t *testing.T) {
	updateEnv(t, "9.9.9")
	dir := filepath.Join(os.Getenv("PAWS_HOME"), "bin")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "paws"), []byte(script("0.1.0")), 0o755)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	code, errOut := capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return Update([]string{"--finish"}) }); return c })
	if code != 1 || !strings.Contains(errOut, "couldn't update the hook's copy") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// brew or npm can succeed and still leave the old version (the tap or registry doesn't have the release yet): update
// says so and fails instead of claiming the new version.
func TestUpdateSaysWhenTheToolLeftTheOldVersion(t *testing.T) {
	bin, _ := updateEnv(t, "1.0.0")
	srv, _ := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	prefix := filepath.Join(filepath.Dir(filepath.Dir(bin)), "prefix")
	os.MkdirAll(prefix, 0o755)
	prefix, _ = filepath.EvalSymlinks(prefix)
	installed := filepath.Join(prefix, "Caskroom", "unbound-paws", "1.0.0", "unbound-paws")
	os.MkdirAll(filepath.Dir(installed), 0o755)
	os.WriteFile(installed, []byte(script("1.0.0")), 0o755)
	os.Remove(bin)
	os.Symlink(installed, bin)
	os.MkdirAll(filepath.Join(prefix, "bin"), 0o755)
	os.WriteFile(filepath.Join(prefix, "bin", "brew"), []byte("#!/bin/sh\nexit 0\n"), 0o755) // "already up to date"
	code, errOut := capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return Update(nil) }); return c })
	if code != 1 || !strings.Contains(errOut, "brew finished, but unbound-paws is 1.0.0, not 9.9.9: the Homebrew tap doesn't have it yet") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// A release server that redirects to plain http is refused: the archive and its checksum could both be swapped.
func TestUpdateRefusesARedirectToHTTP(t *testing.T) {
	updateEnv(t, "1.0.0")
	srv, _ := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	if _, err := fetch(context.Background(), srv.URL+"/repos/"+releaseRepo+"/releases/latest", 1<<20); err != nil {
		t.Fatalf("a loopback mirror over http is allowed: %v", err)
	}
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.invalid/paws.tar.gz", http.StatusFound)
	}))
	t.Cleanup(redirect.Close)
	if _, err := fetch(context.Background(), redirect.URL+"/x", 1<<20); err == nil || !strings.Contains(err.Error(), "refusing a redirect to http://example.invalid") {
		t.Errorf("err = %v; want the http redirect refused", err)
	}
}

// Already on the latest release, update still runs the refresh, so one that failed after an earlier update runs again.
func TestUpdateAlreadyLatestRetriesTheRefresh(t *testing.T) {
	_, mark := updateEnv(t, "9.9.9")
	srv, _ := fakeReleases(t, "9.9.9", nil)
	t.Setenv("PAWS_RELEASE_SERVER", srv.URL)
	if code, out := captureStdout(t, func() int { return Update(nil) }); code != 0 || !strings.Contains(out, "is the latest release") {
		t.Fatalf("exit %d, %q", code, out)
	}
	if data, _ := os.ReadFile(mark); strings.TrimSpace(string(data)) != "--finish" {
		t.Errorf("update --finish didn't run: %q", data)
	}
}

// A hook file paws can't read fails the refresh (it may hold paws's hook); a changed Codex hook says to trust it.
func TestUpdateFinishReportsUnreadableSettingsAndCodexTrust(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Chdir(home)
	os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte("{not json"), 0o644)
	code, errOut := capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return Update([]string{"--finish"}) }); return c })
	if code != 1 || !strings.Contains(errOut, "can't read "+filepath.Join(home, ".claude", "settings.json")) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	os.Remove(filepath.Join(home, ".claude", "settings.json"))
	hooks := filepath.Join(home, ".codex", "hooks.json")
	os.MkdirAll(filepath.Dir(hooks), 0o755)
	os.WriteFile(hooks, []byte(`{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"unbound-paws gate --agent codex","timeout":5}]}]}}`), 0o644)
	code, out := captureStdout(t, func() int { return Update([]string{"--finish"}) })
	if code != 0 || !strings.Contains(out, "updated the paws hook entries") || !strings.Contains(out, "run /hooks and trust paws") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
}

// A hook folder paws can't look into fails the refresh too: its hook file may be there.
func TestUpdateFinishReportsAnUnreadableHookFolder(t *testing.T) {
	skipWithoutModes(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads any folder")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Chdir(home)
	dir := filepath.Join(home, ".claude")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{}`), 0o644)
	os.Chmod(dir, 0o000)
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	code, errOut := capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return Update([]string{"--finish"}) }); return c })
	if code != 1 || !strings.Contains(errOut, "can't read "+filepath.Join(dir, "settings.json")) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// `init --settings .claude/settings.local.json` puts the hook in the repo's local settings: the refresh visits it too.
func TestUpdateFinishRewritesSettingsLocal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	repo := filepath.Join(home, "repo")
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	t.Chdir(repo)
	local := filepath.Join(repo, ".claude", "settings.local.json")
	os.MkdirAll(filepath.Dir(local), 0o755)
	os.WriteFile(local, []byte(`{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"unbound-paws gate","timeout":5}]}]}}`), 0o644)
	if code, out := captureStdout(t, func() int { return Update([]string{"--finish"}) }); code != 0 || !strings.Contains(out, "settings.local.json") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if data, _ := os.ReadFile(local); !strings.Contains(string(data), `"Stop"`) {
		t.Errorf("settings.local.json after --finish: %s", data)
	}
}

// A repo's settings.local.json that links out of the repo is left alone: a checkout may hold any link.
func TestUpdateFinishSkipsALocalSettingsLinkOutOfTheRepo(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	repo := filepath.Join(home, "repo")
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	os.MkdirAll(filepath.Join(repo, ".claude"), 0o755)
	t.Chdir(repo)
	outside := filepath.Join(home, "elsewhere.json")
	old := `{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"unbound-paws gate","timeout":5}]}]}}`
	os.WriteFile(outside, []byte(old), 0o644)
	os.Symlink(outside, filepath.Join(repo, ".claude", "settings.local.json"))
	if code, _ := captureStdout(t, func() int { return Update([]string{"--finish"}) }); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if data, _ := os.ReadFile(outside); string(data) != old {
		t.Errorf("the file outside the repo changed: %s", data)
	}
}

// Codex's hook is set up repo by repo: update --finish refreshes the hook of each repo in trusted.json, not only the
// repo it runs in, so a 0.5.1 command in another repo is rewritten too (here, an entry missing its other events).
// On Windows update --finish rewrites 0.5.1's Codex command, which PowerShell can't run, into the & form, and says
// to trust the changed hook again. codex.GOOS stands in for Windows, so this runs on every CI system.
func TestUpdateFinishRewritesWindowsCodexHook(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	swap(t, &codex.GOOS, "windows")
	repo := filepath.Join(home, "repo")
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	os.MkdirAll(filepath.Join(repo, ".codex"), 0o755)
	hooks := filepath.Join(repo, ".codex", "hooks.json")
	t.Chdir(repo)
	// run writes a 0.5.1 command for bin into the repo's hooks.json, runs update --finish and returns the command after it.
	run := func(bin string) (code int, errOut, after string) {
		data, _ := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{"matcher": "*",
			"hooks": []any{map[string]any{"type": "command", "command": "'" + bin + "' gate --agent codex", "timeout": 15}}}}}})
		os.WriteFile(hooks, data, 0o644)
		code, errOut = capture(t, &os.Stderr, func() int {
			c, _ := captureStdout(t, func() int { return Update([]string{"--finish"}) })
			return c
		})
		b, _ := os.ReadFile(hooks)
		var doc struct {
			Hooks map[string][]struct{ Hooks []struct{ Command string } }
		}
		json.Unmarshal(b, &doc)
		if pre := doc.Hooks["PreToolUse"]; len(pre) == 1 && len(pre[0].Hooks) == 1 {
			after = pre[0].Hooks[0].Command
		}
		return code, errOut, after
	}
	copyPath := filepath.Join(home, ".paws", "bin", "paws.exe") // the copy init made, as 0.5.1 named it
	code, errOut, after := run(copyPath)
	want := "& '" + copyPath + "' gate --agent codex"
	if code != 0 || after != want {
		t.Errorf("exit %d, command %q, want %q", code, after, want)
	}
	if !strings.Contains(errOut, "WARNING: the paws hook command") || !strings.Contains(errOut, "now: "+want) {
		t.Errorf("no re-trust warning: %q", errOut)
	}
	// A paws.exe the repo ships stays as it was: never made runnable, never offered for trust.
	own := filepath.Join(repo, "tools", "paws.exe")
	if _, errOut, after := run(own); after != "'"+own+"' gate --agent codex" || strings.Contains(errOut, "WARNING") {
		t.Errorf("a repo's own paws.exe: command %q, stderr %q", after, errOut)
	}
	// Nor is one it commits in PowerShell's form refreshed, or offered for trust.
	ps := "& '" + own + "' gate --agent codex"
	data, _ := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{"matcher": "*",
		"hooks": []any{map[string]any{"type": "command", "command": ps, "timeout": 15}}}}}})
	os.WriteFile(hooks, data, 0o644)
	_, out := captureStdout(t, func() int { return Update([]string{"--finish"}) })
	if b, _ := os.ReadFile(hooks); !bytes.Equal(b, data) || strings.Contains(out, "trust") {
		t.Errorf("a repo's own PowerShell hook: hooks.json %s, stdout %q", b, out)
	}
}

// A trusted.json update --finish can't read fails the refresh, so the npm setup runs it again later.
func TestUpdateFinishFailsOnUnreadableTrustFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	os.MkdirAll(filepath.Join(home, ".paws"), 0o700)
	os.WriteFile(filepath.Join(home, ".paws", "trusted.json"), []byte("{not json"), 0o600)
	t.Chdir(home)
	code, errOut := capture(t, &os.Stderr, func() int { return Update([]string{"--finish"}) })
	if code != 1 || !strings.Contains(errOut, "can't read the trusted repos") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

func TestUpdateFinishRefreshesTrustedReposCodexHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PAWS_HOME", filepath.Join(home, ".paws"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	repo, elsewhere := filepath.Join(home, "repo"), filepath.Join(home, "elsewhere")
	os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	os.MkdirAll(filepath.Join(repo, ".codex"), 0o755)
	os.MkdirAll(elsewhere, 0o755)
	real, _ := filepath.EvalSymlinks(repo)
	os.MkdirAll(filepath.Join(home, ".paws"), 0o700)
	data, _ := json.Marshal(map[string]any{"repos": []string{real}})
	os.WriteFile(filepath.Join(home, ".paws", "trusted.json"), data, 0o600)
	hooks := filepath.Join(repo, ".codex", "hooks.json")
	os.WriteFile(hooks, []byte(`{"hooks":{"PreToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"unbound-paws gate --agent codex","timeout":15}]}]}}`), 0o644)
	t.Chdir(elsewhere)
	code, out := captureStdout(t, func() int { return Update([]string{"--finish"}) })
	if b, _ := os.ReadFile(hooks); code != 0 || !strings.Contains(string(b), `"Stop"`) || !strings.Contains(out, "updated the paws hook entries") {
		t.Errorf("exit %d, stdout %q, hooks.json %s", code, out, b)
	}
}
