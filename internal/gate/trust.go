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

// TrustRoot decides, for one .paws folder however a path reaches it, whose trust turns its rules on. Collect asks it
// of every .paws in scope, and RootRules of every .paws it finds, so the rules a trust lists and the rules it turns on
// are the same set by construction.
//
// The holder is the real path of the folder the .paws entry sits in (a symlinked folder on the way resolves to where
// it really is). The root is the nearest git repo at or above the holder (a submodule or nested clone is its own
// repo; $HOME or above is no repo, see isRepo), else the holder itself. A .paws entry may itself be a symlink to a
// rules folder elsewhere: it belongs to the holder's root, and RootRules lists it there. skip is set when the holder
// or the .paws target really sits in a .git or node_modules folder, or the holder is inside another .paws: those
// never load and are never listed.
func TrustRoot(pawsDir string) (root string, skip bool) {
	holder := RealPath(filepath.Dir(pawsDir))
	if excluded(holder) || excluded(RealPath(pawsDir)) || insidePaws(holder) {
		return holder, true
	}
	if r := ownerRepo(holder); r != "" {
		return r, false
	}
	return holder, false
}

// insidePaws reports whether the real folder p is inside a .paws folder: a .paws there (.paws/skills/x/.paws) is
// never loaded. The listing never walks into a .paws, and the outer .paws doesn't load it either.
func insidePaws(p string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(p), "/"), func(n string) bool { return strings.EqualFold(n, ".paws") })
}

// excluded reports whether the real path p runs through a folder RootRules never lists (see unlisted).
func excluded(p string) bool {
	return slices.ContainsFunc(strings.Split(filepath.ToSlash(p), "/"), unlisted)
}

// ownerRepo is the nearest git repo at or above the real folder dir (see isRepo), "" when there is none.
func ownerRepo(dir string) string {
	home := realHome()
	for cur := dir; ; cur = filepath.Dir(cur) {
		if isRepoBelow(cur, home) {
			return cur
		}
		if filepath.Dir(cur) == cur {
			return ""
		}
	}
}

// isRepo reports whether dir is a git repo root below the home folder (or outside it). A home folder that is itself a
// git repo (dotfiles), or a repo above it, is no repo here: each folder with a .paws under it is then its own trust
// root, and trust never walks the whole home folder.
func isRepo(dir string) bool { return isRepoBelow(RealPath(dir), realHome()) }

func isRepoBelow(dir, home string) bool {
	if !hasGit(dir) {
		return false
	}
	if home == "" {
		return true
	}
	return dir != home && !strings.HasPrefix(home, strings.TrimSuffix(dir, string(filepath.Separator))+string(filepath.Separator))
}

// realHome is the home folder's real path, "" when unknown.
func realHome() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return RealPath(home)
}

// TrustRootAt is the trust root of cwd's own .paws (see TrustRoot), whether or not it exists yet.
func TrustRootAt(cwd string) string {
	root, _ := TrustRoot(filepath.Join(cwd, ".paws"))
	return root
}

// unlisted reports whether RootRules skips a folder of this name: its .paws folders are never listed, nor loaded.
func unlisted(name string) bool {
	return strings.EqualFold(name, ".git") || strings.EqualFold(name, "node_modules")
}

// MaxTrustDirs is how many folders RootRules looks through in a repo before it gives up.
const MaxTrustDirs = 100000

// RootRules is every rule that trusting root turns on: in a git repo, the rules of each .paws folder in it (none in
// .git or under node_modules, which Collect never loads, nor in a nested repo, its own trust root); elsewhere, root's
// own .paws. Root is a trust root (see TrustRoot). The error says why the listing is incomplete: a folder or file it
// couldn't read (whose rules Collect might load later), or more than MaxTrustDirs folders. A trust never goes ahead
// on an incomplete listing.
func RootRules(root string) (o OffRepo, err error) {
	o.Root = root
	var res Result
	if excluded(RealPath(root)) {
		return o, nil // nothing there ever loads
	}
	if !isRepo(root) {
		p := filepath.Join(root, ".paws")
		st, err := os.Stat(p)
		switch {
		case err != nil:
			err = unreadable(p, err)
		case st.IsDir():
			if r, skip := TrustRoot(p); !skip && r == root {
				err = loadDir(p, &res)
			}
		}
		o.Rules, o.Errs = res.Rules, res.Errs
		return o, err
	}
	user, n := UserDir(), 0
	// Each folder's .paws is found as Collect finds it, by os.Stat of <folder>/.paws (on a case-insensitive volume
	// that is .PAWS too), never by matching names, so the two agree whatever the volume.
	loadPawsOf := func(dir string) error {
		p := filepath.Join(dir, ".paws")
		st, err := os.Stat(p)
		if err != nil {
			return unreadable(p, err)
		}
		if !st.IsDir() || p == user {
			return nil
		}
		if r, skip := TrustRoot(p); !skip && r == root { // the very test Collect makes
			return loadDir(p, &res)
		}
		return nil
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return unreadable(path, err)
		}
		if path == root {
			return loadPawsOf(root)
		}
		if !d.IsDir() {
			return nil
		}
		name := d.Name()
		if strings.EqualFold(name, ".paws") || unlisted(name) {
			return filepath.SkipDir // a .paws is loaded from its folder above; .git and node_modules never are
		}
		if hasGit(path) { // a nested repo: its own trust root (see TrustRoot)
			o.Nested = append(o.Nested, path)
			return filepath.SkipDir
		}
		if n++; n > MaxTrustDirs {
			return fmt.Errorf("%s has more than %d folders, too many to list every rule in its .paws folders", root, MaxTrustDirs)
		}
		return loadPawsOf(path)
	})
	o.Rules, o.Errs = res.Rules, res.Errs
	return o, err
}

// unreadable is the error for a path the trust walk couldn't read; nil for one that doesn't exist (a dangling link),
// which holds nothing Collect could load either.
func unreadable(path string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("can't read %s: %w", path, err)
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
	// Dirs are the repo's .paws folders in scope that Collect left off, unread (see OffRules).
	Dirs []string
	// Nested are the git repos inside it (submodules, nested clones) that RootRules left out: each is its own trust
	// root, as Collect decides for a call inside it.
	Nested []string
}

// Files is how many rule files RootRules read for the repo: the rules plus the files that don't load.
func (o OffRepo) Files() int { return len(o.Rules) + len(o.Errs) }
