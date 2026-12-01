package gate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/websentry-ai/paws/internal/rule"
)

// A repo's own rules (its .paws folders) run only once the user trusts the repo, as Claude Code and Codex ask before
// they run a repo's own hooks: a cloned repo's rules can block every tool call and add text to the agent's context.
// Trust is per repo folder and stays when the rules change. The user's rules (UserDir, portal rules included) need
// none.

// TrustFile lists the trusted repo folders: UserDir()/trusted.json. "" when there is no user dir.
func TrustFile() string {
	dir := UserDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "trusted.json")
}

// Trusted is TrustFile's content.
type Trusted struct {
	Repos []string `json:"repos"` // each repo folder's real path
}

// LoadTrusted is ReadTrusted without its error: a file it can't read trusts nothing.
func LoadTrusted() Trusted {
	t, _ := ReadTrusted()
	return t
}

// ReadTrusted reads TrustFile; a missing file trusts nothing. paws writes the file whole (a temp file renamed over
// it), so a reader never sees half of a write; a file that still doesn't read or decode, after one more try in case
// some other writer was mid-write, is an error. It then trusts nothing: a repo's rules stay off (the safe side), and
// the caller says why, so a broken file never turns trusted rules off silently.
func ReadTrusted() (Trusted, error) {
	path := TrustFile()
	if path == "" {
		return Trusted{}, nil
	}
	var err error
	for try := 0; try < 2; try++ {
		if try > 0 {
			time.Sleep(20 * time.Millisecond)
		}
		var data []byte
		if data, err = os.ReadFile(path); errors.Is(err, fs.ErrNotExist) {
			return Trusted{}, nil
		}
		var t Trusted
		if err == nil {
			if err = json.Unmarshal(data, &t); err == nil {
				return t, nil
			}
		}
	}
	return Trusted{}, fmt.Errorf("%s can't be read: %v", path, err)
}

// Has reports whether the repo folder root (a real path, see TrustRoot) is trusted.
func (t Trusted) Has(root string) bool { return slices.Contains(t.Repos, root) }

// TrustRoot is the folder whose trust turns on the rules in the .paws folder pawsDir: the repo root when the .paws
// folders in scope sit in a git repo (gitRoot, see repoRootAt) and the folder holding pawsDir is really inside it,
// else that folder itself (outside a repo, or a folder of the repo that is a symlink to elsewhere). It is a real path,
// so a symlink or another spelling of the folder is the same repo. skip is set for a .paws whose folder's real path
// runs through a .git or node_modules folder (a dependency's rules, even one with its own .git): RootRules never
// lists those, so they never load, whatever path reaches them.
func TrustRoot(pawsDir, gitRoot string) (root string, skip bool) {
	holder := RealPath(filepath.Dir(pawsDir))
	if excluded(holder) {
		return holder, true
	}
	if gitRoot != "" {
		root := RealPath(gitRoot)
		if holder == root || strings.HasPrefix(holder, root+string(filepath.Separator)) {
			return root, false
		}
	}
	return holder, false
}

// excluded reports whether the real path p runs through a folder RootRules never lists (see unlisted).
func excluded(p string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(p), "/"), unlisted)
}

// repoRootAt is the git repo whose trust covers the .paws folders in scope at cwd: the repo root, "" outside one. A
// home folder that is itself a git repo (dotfiles), or a repo above it, is no repo here: each folder with a .paws
// under it is then its own trust root, and trust never walks the whole home folder.
func repoRootAt(cwd string) string {
	if b := scopeBoundary(cwd); isRepo(b) {
		return b
	}
	return ""
}

// isRepo reports whether dir is a git repo root below the home folder (or outside it).
func isRepo(dir string) bool {
	if !hasGit(dir) {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return true
	}
	d, h := RealPath(dir), RealPath(home)
	return d != h && !strings.HasPrefix(h, strings.TrimSuffix(d, string(filepath.Separator))+string(filepath.Separator))
}

// TrustRootAt is the trust root of cwd's own repo, a real path: its repo root (see repoRootAt), else cwd itself.
func TrustRootAt(cwd string) string {
	if r := repoRootAt(cwd); r != "" {
		return RealPath(r)
	}
	return RealPath(cwd)
}

// unlisted reports whether RootRules skips a folder of this name: its .paws folders are never listed, nor loaded.
func unlisted(name string) bool {
	return strings.EqualFold(name, ".git") || strings.EqualFold(name, "node_modules")
}

// MaxTrustDirs is how many folders RootRules looks through in a repo before it gives up.
const MaxTrustDirs = 100000

// RootRules is every rule that trusting root turns on: in a git repo, the rules of each .paws folder in it (none in
// .git or under node_modules, which Collect never loads); elsewhere, root's own .paws. Root is a trust root (see
// TrustRoot). ok is false when the repo has more than MaxTrustDirs folders: then not every rule could be listed.
func RootRules(root string) (o OffRepo, ok bool) {
	o.Root = root
	var res Result
	if excluded(RealPath(root)) {
		return o, true // nothing there ever loads
	}
	if !isRepo(root) {
		if st, err := os.Stat(filepath.Join(root, ".paws")); err == nil && st.IsDir() {
			loadDir(filepath.Join(root, ".paws"), &res)
		}
		o.Rules, o.Errs = res.Rules, res.Errs
		return o, true
	}
	user, n := UserDir(), 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || path == root {
			return nil
		}
		name := d.Name()
		if name == ".paws" && path != user {
			// A .paws folder, or a symlink to one (a team-shared rules folder), loads as Collect loads it.
			if st, err := os.Stat(path); err == nil && st.IsDir() {
				loadDir(path, &res)
			}
			return skipDir(d)
		}
		if !d.IsDir() {
			return nil
		}
		if unlisted(name) {
			return filepath.SkipDir
		}
		if hasGit(path) { // a nested repo: Collect makes it its own trust root (see repoRootAt)
			o.Nested = append(o.Nested, path)
			return filepath.SkipDir
		}
		if n++; n > MaxTrustDirs {
			return errTooMany
		}
		return nil
	})
	o.Rules, o.Errs = res.Rules, res.Errs
	return o, err == nil
}

var errTooMany = errors.New("too many folders")

// skipDir skips a folder's contents; a symlink has none to skip.
func skipDir(d fs.DirEntry) error {
	if d.IsDir() {
		return filepath.SkipDir
	}
	return nil
}

// RealPath is p absolute with symlinks resolved; p cleaned when it doesn't resolve.
func RealPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return filepath.Clean(p)
}

// OffRepo is a repo whose own rules are off until the user trusts it.
type OffRepo struct {
	Root  string // the trust root (see TrustRoot)
	Rules []*rule.Rule
	Errs  []FileError // its rule files that don't parse
	// Nested are the git repos inside it (submodules, nested clones) that RootRules left out: each is its own trust
	// root, as Collect decides for a call inside it.
	Nested []string
}

// Files is how many rule files the repo has: the rules plus the files that don't parse.
func (o OffRepo) Files() int { return len(o.Rules) + len(o.Errs) }
