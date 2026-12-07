package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/websentry-ai/paws/internal/codex"
	"github.com/websentry-ai/paws/internal/gate"
)

// The release paws updates from: GitHub's API for the latest version, and the release's assets, as install.sh uses
// them. PAWS_RELEASE_SERVER points both at a mirror laid out the same way (https, or http on this machine only).
const releaseRepo = "websentry-ai/paws"

// selfPath is the running binary; tests replace it.
var selfPath = os.Executable

// installMethod is how a paws binary was installed, and so how it updates.
type installMethod struct {
	kind string   // "brew", "npm", "release", "" (can't tell)
	cmd  []string // the command that updates it (brew and npm)
	why  string   // for "": what paws saw
}

// detectInstall tells how the binary at path (its real path, links resolved) was installed: a Homebrew cask keeps it
// under <prefix>/Caskroom/unbound-paws, npm under <prefix>/lib/node_modules/unbound-paws (<prefix>\node_modules on
// Windows), npx in its cache (which an update can't reach). Anything else is a release download (install.sh,
// install.ps1 or install.cmd, PAWS_INSTALL_DIR, a copied binary) that paws replaces itself, as running that installer
// again would: the same release archive, checked against checksums.txt, renamed into place.
func detectInstall(path string) installMethod {
	// npm on Windows puts a .cmd (and .ps1) shim on PATH beside node_modules, and the binary stays in the package.
	windows := runtime.GOOS == "windows"
	if ext := strings.ToLower(filepath.Ext(path)); ext == ".cmd" || ext == ".ps1" {
		if pkg := filepath.Join(filepath.Dir(path), "node_modules", "unbound-paws"); fileExists(filepath.Join(pkg, "package.json")) {
			path, windows = filepath.Join(pkg, "bin", "paws.js"), true
		}
	}
	p := strings.ReplaceAll(path, `\`, "/")
	// Any other shim (pnpm, scoop) keeps its package elsewhere: replacing the shim with paws.exe would break it.
	if ext := strings.ToLower(filepath.Ext(path)); ext == ".cmd" || ext == ".ps1" || ext == ".bat" {
		if !strings.Contains(p, "/node_modules/unbound-paws/") {
			return installMethod{why: "it is a " + ext + " shim from a tool paws doesn't know"}
		}
	}
	switch {
	case strings.Contains(p, "/Caskroom/unbound-paws/"):
		prefix := p[:strings.Index(p, "/Caskroom/")]
		return installMethod{kind: "brew", cmd: []string{tool(filepath.FromSlash(prefix+"/bin/brew"), "brew"), "upgrade", "--cask", "unbound-paws"}}
	case strings.Contains(p, "/_npx/"):
		return installMethod{why: "it runs from npx's cache, which keeps one copy per version"}
	case strings.Contains(p, "/node_modules/unbound-paws/"):
		mods := p[:strings.Index(p, "/node_modules/unbound-paws/")]
		windows = windows || len(p) > 1 && p[1] == ':' // C:\...
		switch {
		case !strings.HasSuffix(mods, "/lib") && windows:
			// npm on Windows (<prefix>\node_modules): this paws.exe runs from the package folder npm must replace, and
			// Windows won't let it while paws runs.
			return installMethod{why: "npm can't replace the package while its paws.exe runs: run `npm install -g unbound-paws@latest` yourself"}
		case !strings.HasSuffix(mods, "/lib"):
			return installMethod{why: "it is under a node_modules folder that isn't npm's global one (yarn, pnpm or bun): update it with that tool"}
		}
		prefix := strings.TrimSuffix(mods, "/lib")
		return installMethod{kind: "npm", cmd: []string{tool(filepath.FromSlash(prefix+"/bin/npm"), "npm"), "install", "-g", "--prefix", filepath.FromSlash(prefix), "unbound-paws@latest"}}
	}
	return installMethod{kind: "release"}
}

// tool is the program at path when it is there, else the one named on PATH.
func tool(path, name string) string {
	if fileExists(path) {
		return path
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return path
}

// byHand is how to update each way paws can be installed on this OS, for when paws can't tell or can't do it.
func byHand() string {
	if runtime.GOOS == "windows" {
		return `Update it the way it was installed:
  npm:         npm install -g unbound-paws@latest
  PowerShell:  irm https://paws.getunbound.ai/install.ps1 | iex
  cmd:         curl -fsSL https://paws.getunbound.ai/install.cmd -o install.cmd && install.cmd && del install.cmd`
	}
	return `Update it the way it was installed:
  Homebrew:    brew upgrade --cask unbound-paws
  npm:         npm install -g unbound-paws@latest
  install.sh:  curl -fsSL https://paws.getunbound.ai/install.sh | bash`
}

// Update is `paws update [--check]`: bring paws to the latest release, the way it was installed. Only a person runs
// it, in a terminal: an agent must not change the paws that gates it.
func Update(args []string) int {
	check := false
	for _, a := range args {
		switch a {
		case "--check":
			check = true
		case "--finish":
			return updateFinish()
		default:
			fmt.Fprintf(os.Stderr, "paws: unknown flag %q\nusage: unbound-paws update [--check]\n", a)
			return 2
		}
	}
	if !check {
		if k := agentEnv(); k != "" {
			fmt.Fprintf(os.Stderr, "paws: %s is set, so an agent runs this. Updating paws changes what gates the agent: run `%s update` yourself, in your terminal.\n", k, cliName)
			return 1
		}
		if !interactive() {
			fmt.Fprintf(os.Stderr, "paws: `%s update` replaces paws: run it in a terminal.\n", cliName)
			return 1
		}
	}
	latest, err := latestRelease()
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: couldn't check the latest release: %v\n", err)
		return 1
	}
	// The binary to update is the one the shell runs, which may not be this one: compare its version.
	target, ok := updateTarget()
	if !ok {
		return 1
	}
	current := targetVersion(target)
	if strings.Contains(current, "dev") {
		fmt.Fprintf(os.Stderr, "paws: this is a source build (%s); the latest release is %s. Update it with git pull and go build, or install a release.\n%s\n", printable(current), latest, byHand())
		if check {
			return 0
		}
		return 1
	}
	if !newerVersion(latest, current) {
		fmt.Printf("unbound-paws %s is the latest release.\n", current)
		if check {
			return 0
		}
		// A refresh that failed after an earlier update (and was fixed since) runs again.
		return runFinish(target, false)
	}
	if check {
		fmt.Printf("unbound-paws %s is installed; %s is out. Run `%s update`.\n", current, latest, cliName)
		return 0
	}

	m := detectInstall(target)
	fmt.Printf("Updating unbound-paws %s to %s (%s).\n", current, latest, tilde(target))
	switch m.kind {
	case "brew", "npm":
		fmt.Printf("Running: %s\n", strings.Join(m.cmd, " "))
		cmd := runnable(m.cmd[0], m.cmd[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "paws: %s failed: %v\n", m.cmd[0], err)
			return 1
		}
	case "release":
		if err := replaceFromRelease(target, latest); err != nil {
			fmt.Fprintf(os.Stderr, "paws: %v\nNothing changed.\n", err)
			return 1
		}
	default:
		fmt.Fprintf(os.Stderr, "paws: can't update %s itself: %s.\n%s\n", tilde(target), m.why, byHand())
		return 1
	}
	// The new binary refreshes what a new version may need: the hook's copy in ~/.paws/bin, and hook entries whose
	// shape changed. It never touches rules, trust or the login.
	newBin := target
	if p := cliPath(); p != "" {
		newBin = p
	}
	// Homebrew's tap and npm's registry get a release a little after GitHub: their tool can succeed and leave the old
	// version. Say so rather than claim the update.
	got := installedVersion(newBin)
	if got != latest {
		fmt.Fprintf(os.Stderr, "paws: %s finished, but unbound-paws is %s, not %s: %s doesn't have it yet. Try again in a while.\n", m.kind, printable(got), latest, map[string]string{"brew": "the Homebrew tap", "npm": "the npm registry", "release": "the release"}[m.kind])
		return 1
	}
	if code := runFinish(newBin, true); code != 0 {
		return code
	}
	fmt.Printf("Updated to %s.\n", latest)
	fmt.Printf("A repo set up with `%s init` (not --global), or a hook file set up with --settings, gets new hook entries when you run that `%s init` again.\n", cliName, cliName)
	return 0
}

// runFinish runs `update --finish` in the binary at bin: the hook's copy and hook entries. A release from before
// `update` doesn't know --finish (an unknown command, exit 2) and has nothing to refresh. updated says the binary was
// just replaced, for the message on a failure.
func runFinish(bin string, updated bool) int {
	var errBuf bytes.Buffer
	finish := runnable(bin, "update", "--finish")
	finish.Stdout, finish.Stderr = os.Stdout, &errBuf
	err := finish.Run()
	var exit *exec.ExitError
	if err != nil && errors.As(err, &exit) && exit.ExitCode() == 2 && strings.Contains(errBuf.String(), "unknown command") {
		return 0
	}
	os.Stderr.Write(errBuf.Bytes())
	if err != nil {
		what := "refreshing the hook failed"
		if updated {
			what = "updated, but " + what
		}
		fmt.Fprintf(os.Stderr, "paws: %s (%v); fix that and run `%s update` again.\n", what, err, cliName)
		return 1
	}
	return 0
}

// installedVersion is what the binary at path says its version is ("" when it doesn't answer).
func installedVersion(path string) string {
	out, err := runnable(path, "version").Output()
	if v, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "paws "); err == nil && ok {
		return strings.TrimPrefix(v, "v")
	}
	return ""
}

// targetVersion is the version of the binary at target: this one's when it is this binary or doesn't answer.
func targetVersion(target string) string {
	if self, err := selfPath(); err == nil && realPath(self) == target {
		return strings.TrimPrefix(Version, "v")
	}
	out, err := runnable(target, "version").Output()
	if v, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "paws "); err == nil && ok {
		return strings.TrimPrefix(v, "v")
	}
	return strings.TrimPrefix(Version, "v")
}

// updateTarget is the binary to update: the unbound-paws the user's shell runs (the first on PATH), else this one.
// It says so when that isn't the binary that is running, and when another copy on PATH stays behind.
func updateTarget() (string, bool) {
	self, err := selfPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: can't find this binary: %v\n", err)
		return "", false
	}
	self = realPath(self)
	copies := pathCopies()
	if len(copies) == 0 {
		return self, true
	}
	target := copies[0]
	if target != self {
		fmt.Printf("You ran %s; your shell runs %s, so that is the one updated.\n", tilde(self), tilde(target))
	}
	for _, c := range copies[1:] {
		fmt.Printf("Note: %s is also on PATH, after %s, and stays at its version. Remove it, or update it the way it was installed.\n", tilde(c), tilde(target))
	}
	return target, true
}

// pathCopies are the unbound-paws binaries on PATH, in PATH order, real paths, each once.
func pathCopies() []string {
	var out []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		// npx and npm run put node_modules/.bin on PATH for one run only, as cliPath knows: not the user's copy.
		if !filepath.IsAbs(dir) || filepath.Base(dir) == ".bin" && filepath.Base(filepath.Dir(dir)) == "node_modules" {
			continue
		}
		p, err := exec.LookPath(filepath.Join(dir, cliName))
		if err != nil {
			continue
		}
		if r := realPath(p); !containsString(out, r) {
			out = append(out, r)
		}
	}
	return out
}

func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	return p
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// releaseServer is PAWS_RELEASE_SERVER, checked like a portal address: "" for GitHub.
func releaseServer() (string, error) {
	v := strings.TrimRight(os.Getenv("PAWS_RELEASE_SERVER"), "/")
	if v == "" {
		return "", nil
	}
	if _, err := checkPortalAPI(v); err != nil {
		return "", fmt.Errorf("PAWS_RELEASE_SERVER: %v", err)
	}
	return v, nil
}

// latestRelease is the latest release's version, from GitHub's releases API (a short timeout: it is one small call).
func latestRelease() (string, error) {
	server, err := releaseServer()
	if err != nil {
		return "", err
	}
	url := "https://api.github.com/repos/" + releaseRepo + "/releases/latest"
	if server != "" {
		url = server + "/repos/" + releaseRepo + "/releases/latest"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body, err := fetch(ctx, url, 1<<20)
	if err != nil {
		return "", err
	}
	var rel struct {
		Tag string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &rel); err != nil || !releaseVersion(strings.TrimPrefix(rel.Tag, "v")) {
		return "", fmt.Errorf("unexpected answer from %s", url)
	}
	return strings.TrimPrefix(rel.Tag, "v"), nil
}

// releaseVersion reports whether v looks like x.y.z[-pre].
func releaseVersion(v string) bool {
	core, _, _ := strings.Cut(v, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return false
	}
	for _, p := range parts {
		if _, err := strconv.Atoi(p); err != nil {
			return false
		}
	}
	return true
}

// newerVersion reports whether a (x.y.z[-pre]) is newer than b, in semver order: 0.4.0 > 0.4.0-rc.10 > 0.4.0-rc.9.
// The same order install.sh's newer() uses.
func newerVersion(a, b string) bool {
	ca, ra, _ := strings.Cut(a, "-")
	cb, rb, _ := strings.Cut(b, "-")
	x, y := strings.Split(ca, "."), strings.Split(cb, ".")
	for i := 0; i < 3; i++ {
		var xi, yi int
		if i < len(x) {
			xi, _ = strconv.Atoi(x[i])
		}
		if i < len(y) {
			yi, _ = strconv.Atoi(y[i])
		}
		if xi != yi {
			return xi > yi
		}
	}
	if ra == rb {
		return false
	}
	if ra == "" || rb == "" {
		return ra == ""
	}
	p, q := strings.Split(ra, "."), strings.Split(rb, ".")
	for i := 0; i < len(p) && i < len(q); i++ {
		if p[i] == q[i] {
			continue
		}
		pn, perr := strconv.Atoi(p[i])
		qn, qerr := strconv.Atoi(q[i])
		switch {
		case perr == nil && qerr == nil:
			return pn > qn
		case perr == nil:
			return false // a number ranks below letters
		case qerr == nil:
			return true
		}
		return p[i] > q[i]
	}
	return len(p) > len(q)
}

// releaseClient follows a redirect only to https (or http on this machine, for a local mirror): a redirect to plain
// http would let anyone on the network swap the archive and its checksum together.
var releaseClient = &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != "https" {
		if _, err := checkPortalAPI(req.URL.Scheme + "://" + req.URL.Host); err != nil {
			return fmt.Errorf("refusing a redirect to %s: not https", req.URL.Redacted())
		}
	}
	return nil
}}

// fetch GETs url into memory, at most limit bytes.
func fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "unbound-paws/"+Version)
	resp, err := releaseClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s: more than %d bytes", url, limit)
	}
	return body, nil
}

// replaceFromRelease downloads version's archive for this OS and CPU, checks it against the release's checksums.txt
// as install.sh does, checks that the new binary runs and is that version, and renames it over target.
func replaceFromRelease(target, version string) error {
	server, err := releaseServer()
	if err != nil {
		return err
	}
	base := "https://github.com/" + releaseRepo + "/releases/download/v" + version
	if server != "" {
		base = server + "/" + releaseRepo + "/releases/download/v" + version
	}
	ext, exe := ".tar.gz", "paws"
	if runtime.GOOS == "windows" {
		ext, exe = ".zip", "paws.exe"
	}
	asset := fmt.Sprintf("paws_%s_%s_%s%s", version, runtime.GOOS, runtime.GOARCH, ext)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	fmt.Printf("Downloading %s...\n", base+"/"+asset)
	archive, err := fetch(ctx, base+"/"+asset, 200<<20)
	if err != nil {
		return fmt.Errorf("download failed: %v", err)
	}
	sums, err := fetch(ctx, base+"/checksums.txt", 1<<20)
	if err != nil {
		return fmt.Errorf("download failed: %v", err)
	}
	want := ""
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == asset {
			want = f[0]
		}
	}
	if want == "" {
		return fmt.Errorf("%s isn't listed in checksums.txt", asset)
	}
	sum := sha256.Sum256(archive)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("checksum mismatch for %s: want %s, got %s", asset, want, got)
	}
	bin, err := extract(archive, ext, exe)
	if err != nil {
		return fmt.Errorf("%s: %v", asset, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".unbound-paws-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(bin)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err != nil {
		return err
	}
	out, err := exec.Command(tmp.Name(), "version").Output()
	if err != nil || !strings.Contains(string(out), version) {
		return fmt.Errorf("the downloaded binary doesn't run as %s (%q, %v)", version, strings.TrimSpace(string(out)), err)
	}
	if runtime.GOOS == "windows" {
		// Windows can't replace a running .exe, but it can rename it: move it aside, then put the new one in place.
		os.Remove(target + ".old")
		if err := os.Rename(target, target+".old"); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	// On unix the rename is atomic: a hook mid-run keeps the old binary, the next call gets the new one.
	if err := os.Rename(tmp.Name(), target); err != nil {
		if runtime.GOOS == "windows" {
			os.Rename(target+".old", target)
		}
		return err
	}
	fmt.Printf("Installed %s at %s\n", strings.TrimSpace(string(out)), tilde(target))
	return nil
}

// extract is the file named exe (at the archive's top) in a release archive.
func extract(archive []byte, ext, exe string) ([]byte, error) {
	if ext == ".zip" {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if f.Name == exe {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(io.LimitReader(rc, 200<<20))
			}
		}
		return nil, fmt.Errorf("no %s in it", exe)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("no %s in it", exe)
		}
		if err != nil {
			return nil, err
		}
		if h.Name == exe && h.Typeflag == tar.TypeReg {
			return io.ReadAll(io.LimitReader(tr, 200<<20))
		}
	}
}

// updateFinish runs in the new binary right after an update (`update --finish`): it refreshes the hook's copy of
// paws in ~/.paws/bin when that copy is older, and rewrites paws's hook entries where this version writes them
// differently (an event added, async changed), keeping each file's command. Rules, trust and the login are left as
// they are.
func updateFinish() int {
	code := 0
	if self, err := selfPath(); err == nil && !refreshHookCopy(realPath(self)) {
		code = 1
	}
	cwd, _ := os.Getwd()
	rewroteCodex := false // a Codex hook command this version writes another way (0.5.1's on Windows)
	for _, a := range adapters {
		root := projectRoot(cwd)
		files := []string{a.HookFile(true, ""), a.HookFile(false, root)}
		if a.Name() == codex.Name {
			// Codex's hook is set up repo by repo, and 0.5.1's command can't run on Windows: refresh the hook of each
			// repo the user set paws up and trusted in (trusted.json), not only this one.
			trusted, err := gate.ReadTrusted()
			if err != nil {
				// Its repos' hooks keep their old command: say so, so the npm setup tries again.
				fmt.Fprintf(os.Stderr, "paws: can't read the trusted repos to refresh their Codex hooks: %v\n", err)
				code = 1
			}
			for _, r := range trusted.Repos {
				if f := a.HookFile(false, r); !slices.Contains(files, f) {
					files = append(files, f)
				}
			}
		}
		if local := filepath.Join(root, ".claude", "settings.local.json"); a == defaultAdapter() && inside(local, root) {
			// Claude Code also reads the repo's settings.local.json, where `init --settings` may have put the hook. A
			// link from it out of the repo (a checkout may hold any link) is left alone.
			files = append(files, local)
		}
		for _, path := range files {
			if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			// A hook file paws can't read may hold paws's hook: say so, rather than call the refresh done.
			doc, err := readSettings(path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "paws: can't read %s to refresh its paws hook: %v\n", path, err)
				code = 1
				continue
			}
			command := pawsCommandIn(path)
			if command == "" {
				continue
			}
			plain := unguard(command)
			if strings.HasPrefix(plain, "& ") && !slices.ContainsFunc(ownGates(), func(g string) bool { return a.HookCommand(g) == plain }) {
				continue // PowerShell's form for another paws.exe, as a repo may commit: not this install's hook to refresh
			}
			if gate, ok := strings.CutSuffix(plain, " --agent "+a.Name()); ok && slices.Contains(ownGates(), gate) {
				plain = a.HookCommand(gate) // a command this version writes another way (Codex's on Windows, 0.5.1)
			}
			changed, err := ensureHooksFor(a, doc, plain, guardOf(command))
			if err != nil {
				fmt.Fprintf(os.Stderr, "paws: %s: %v\n", path, err)
				code = 1
				continue
			}
			if !changed {
				continue
			}
			if err := writeSettings(path, doc); err != nil {
				fmt.Fprintf(os.Stderr, "paws: %v\n", err)
				code = 1
				continue
			}
			fmt.Printf("%s: updated the paws hook entries in %s\n", a.Title(), shortPath(path))
			if written := guardOf(command).command(plain, "PreToolUse"); written != command {
				warnRetrust(a, path, command, written)
				rewroteCodex = rewroteCodex || a.Name() == codex.Name
			} else if a != defaultAdapter() {
				// Codex runs a new or changed hook only once the user trusts it.
				fmt.Printf("%s runs a changed hook only once you trust it: start it, run /hooks and trust paws.\n", a.Title())
			}
		}
	}
	if rewroteCodex {
		// paws knows the repos it was set up and trusted in; one set up by 0.5.1 without that left no trace.
		fmt.Fprintf(os.Stderr, "paws: a repo's own Codex hook that paws has no record of keeps its old command. Run `%s init --agent codex` in that repo.\n", cliName)
	}
	return code
}

// ownGates are the gate commands that run this install's paws, as init writes them: the copy init made (<user
// dir>/bin/paws or paws.exe) or the running binary. Only those are rewritten into a form the shell runs. A repo's
// hooks.json may name a paws.exe of its own, which 0.5.1's command never ran on Windows.
func ownGates() []string {
	gates := []string{cliName + " gate"}
	var paths []string
	if dir := gate.UserDir(); dir != "" {
		paths = append(paths, filepath.Join(dir, "bin", "paws"), filepath.Join(dir, "bin", "paws.exe"))
	}
	if self, err := selfPath(); err == nil {
		paths = append(paths, self, realPath(self))
	}
	for _, p := range paths {
		gates = append(gates, shellQuote(p)+" gate")
	}
	return gates
}

// refreshHookCopy replaces the copy `init` made for the hook (<paws home>/bin) with self when that copy is older or
// no longer runs, as install.sh does: never a newer one, never through a link, and never a source build. It reports
// false when the copy needed replacing and couldn't be.
func refreshHookCopy(self string) bool {
	dir := gate.UserDir()
	if dir == "" || strings.Contains(Version, "dev") {
		return true
	}
	name := "paws"
	if runtime.GOOS == "windows" {
		name = "paws.exe"
	}
	copyPath := filepath.Join(dir, "bin", name)
	// As npm/install.js: never as root (under sudo, the copy and its folder are the user's, and running it as root
	// would run whatever the user put there).
	if os.Geteuid() == 0 {
		fmt.Fprintf(os.Stderr, "paws: left the hook's copy at %s alone under root. Run `%s update` again as its owner, without sudo.\n", tilde(copyPath), cliName)
		return true
	}
	fi, err := os.Lstat(copyPath)
	if err != nil || !fi.Mode().IsRegular() {
		return true
	}
	if same, _ := sameFile(self, copyPath); same {
		return true
	}
	// As install.sh: only a copy this user owns.
	if !ownedByMe(fi) {
		fmt.Fprintf(os.Stderr, "paws: left the hook's copy at %s alone: it isn't yours. Run `%s update` again as its owner.\n", tilde(copyPath), cliName)
		return true
	}
	out, err := exec.Command(copyPath, "version").Output()
	current := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "paws "))
	if err == nil && (strings.Contains(current, "dev") || !newerVersion(strings.TrimPrefix(Version, "v"), current)) {
		return true
	}
	if _, err := installSelf(self, dir); err != nil {
		fmt.Fprintf(os.Stderr, "paws: couldn't update the hook's copy at %s: %v\n", tilde(copyPath), err)
		return false
	}
	fmt.Printf("Updated the hook's copy at %s\n", tilde(copyPath))
	return true
}
