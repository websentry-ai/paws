// Package gate is the paws decision engine: discover rules, resolve them to a decision, audit.
package gate

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/websentry-ai/paws/internal/rule"
)

// Result is the rules in scope, plus per-file parse errors, per-file warnings (rules that loaded but
// carry unknown keys) and the .paws dirs consulted (nearest-first). Off are the repos in scope whose own rules are
// off until the user trusts them: their rules, errors and warnings are in none of the other fields.
type Result struct {
	Rules []*rule.Rule
	Errs  []FileError
	Warns []FileError
	Dirs  []string
	Off   []OffRepo
	// TrustErr is why the trust file couldn't be read: every repo's own rules are then off.
	TrustErr error
	// Trusted are the trust roots of the repo .paws dirs in scope whose rules loaded, nearest-first.
	Trusted []string
}

type FileError struct {
	Path string
	Err  error
}

// UserDir is the per-user paws directory: $PAWS_HOME when set to an absolute path, else ~/.paws.
// A relative PAWS_HOME is ignored: it would resolve against each tool call's cwd. "" if nothing resolves.
func UserDir() string {
	if d := os.Getenv("PAWS_HOME"); d != "" && filepath.IsAbs(d) {
		return filepath.Clean(d)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".paws")
}

// Collect gathers rules from every .paws dir in scope for cwd, up to the repo root (or $HOME), plus UserDir. A repo's
// own .paws dirs load only when the user trusts the repo (see TrustRoot); the rest go to Off.
func Collect(cwd string) Result {
	var res Result
	user := UserDir()
	var trusted *Trusted
	for _, dir := range pawsDirs(cwd) {
		res.Dirs = append(res.Dirs, dir)
		if dir == user {
			loadDir(dir, &res)
			continue
		}
		root, skip := TrustRoot(dir)
		if skip {
			continue // in .git or a dependency's node_modules, by its real path: never the repo's rules
		}
		if trusted == nil {
			t, err := ReadTrusted()
			trusted, res.TrustErr = &t, err
		}
		if trusted.Has(root) {
			loadDir(dir, &res)
			if !slices.Contains(res.Trusted, root) {
				res.Trusted = append(res.Trusted, root)
			}
			continue
		}
		// An untrusted repo's .paws is only noted here: Collect runs on every tool call, and the folder could be
		// anything (huge, a link to $HOME, holding a link to /dev/zero). OffRules counts its files, bounded, for the
		// session-start notice; RootRules reads them when the user asks to trust.
		i := slices.IndexFunc(res.Off, func(o OffRepo) bool { return o.Root == root })
		if i < 0 {
			res.Off = append(res.Off, OffRepo{Root: root})
			i = len(res.Off) - 1
		}
		res.Off[i].Dirs = append(res.Off[i].Dirs, dir)
	}
	return res
}

// walkDir is filepath.WalkDir for OffRules; a test counts its walks.
var walkDir = filepath.WalkDir

// MaxOffCount is how many entries OffRules looks at, across every untrusted .paws, before it stops counting.
const MaxOffCount = 1000

// OffRules is how many rule files the untrusted repos in scope hold, by name alone (none is opened), and more when
// it stopped at MaxOffCount entries: then there are at least n. It walks each .paws, not the symlinked folders in it.
// Only the session-start notice and explain call it, never a tool call's gate.
func (res Result) OffRules() (n int, more bool) {
	seen := 0
	for _, o := range res.Off {
		n += len(o.Rules) + len(o.Errs) // read by RootRules
		for _, dir := range o.Dirs {
			root := dir
			if resolved, err := filepath.EvalSymlinks(dir); err == nil {
				root = resolved // the .paws itself may be a link (a team-shared folder); links inside it aren't followed
			}
			err := walkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err != nil || path == root {
					return nil
				}
				if seen++; seen > MaxOffCount {
					return fs.SkipAll
				}
				if !d.IsDir() {
					if rel, _ := filepath.Rel(root, path); rule.IsRuleFile(rel) {
						n++
					}
				}
				return nil
			})
			if err == nil && seen > MaxOffCount {
				return n, true
			}
		}
	}
	return n, false
}

// MaxRuleFile is the largest rule file paws reads; a bigger one is skipped and reported.
const MaxRuleFile = 256 << 10

// readRuleFile reads a rule file only if it is a regular file of at most MaxRuleFile bytes.
func readRuleFile(path string) ([]byte, error) {
	data, err := readRegular(path, MaxRuleFile)
	if errors.Is(err, errTooBig) {
		err = fmt.Errorf("over the %d KB limit for a rule file; skipped", MaxRuleFile>>10)
	}
	return data, err
}

var errTooBig = errors.New("too big")

// readRegular reads path only if it is a regular file of at most max bytes (errTooBig past it). It opens without
// blocking and checks what it opened, so a FIFO, a device (a symlink to /dev/zero) or a file swapped in meanwhile is
// refused, never read, and never more than max+1 bytes are read.
func readRegular(path string, max int64) ([]byte, error) {
	if st, err := os.Stat(path); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file (%s); skipped", st.Mode().Type())
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil {
		return nil, err
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file (%s); skipped", st.Mode().Type())
	} else if st.Size() > max {
		return nil, errTooBig
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err == nil && int64(len(data)) > max {
		err = errTooBig
	}
	return data, err
}

func pawsDirs(cwd string) []string {
	var dirs []string
	seen := map[string]bool{}
	home, _ := os.UserHomeDir()

	addDir := func(p string) {
		if seen[p] {
			return
		}
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			seen[p] = true
			dirs = append(dirs, p)
		}
	}
	user := UserDir()
	add := func(base string) {
		p := filepath.Join(base, ".paws")
		// ~/.paws is the user dir, not a project dir: when PAWS_HOME replaces it, it must not load.
		if home != "" && p == filepath.Join(home, ".paws") && p != user {
			return
		}
		addDir(p)
	}

	boundary := scopeBoundary(cwd)
	for cur := cwd; ; {
		add(cur)
		if cur == boundary {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if user != "" {
		addDir(user)
	}
	return dirs
}

// scopeBoundary is the farthest folder whose .paws applies at cwd: the repo root, else $HOME. Without a repo root or
// $HOME as an ancestor, only cwd itself — never shared parents like /tmp or /.
func scopeBoundary(cwd string) string {
	home, _ := os.UserHomeDir()
	for cur := cwd; ; {
		if hasGit(cur) || cur == home {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cwd
		}
		cur = parent
	}
}

func hasGit(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// loadDir loads every rule file in the .paws folder dir into res. Its error is the first folder in dir it couldn't
// read: Collect goes on without it, and RootRules won't list a .paws it can't read whole.
func loadDir(dir string, res *Result) error {
	// WalkDir doesn't follow a symlinked root — resolve it first so a team-shared
	// .paws directory (a common pattern) doesn't silently load zero rules.
	root := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		root = resolved
	}
	var unread error
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if unread == nil && !errors.Is(err, fs.ErrNotExist) {
				unread = fmt.Errorf("can't read %s: %w", path, err)
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if rel, _ := filepath.Rel(root, path); !rule.IsRuleFile(rel) {
			return nil
		}
		data, err := readRuleFile(path)
		if err != nil {
			res.Errs = append(res.Errs, FileError{path, err})
			return nil
		}
		r, err := rule.Parse(data, path)
		if err != nil {
			res.Errs = append(res.Errs, FileError{path, err})
			return nil
		}
		res.Rules = append(res.Rules, r)
		if r.ExpectErr != nil {
			res.Warns = append(res.Warns, FileError{path, fmt.Errorf("%v (that check is dropped; the rule still enforces)", r.ExpectErr)})
		}
		// Parse ignores unknown keys so a newer rule file still loads; a misspelled matcher key
		// (comand_regex) would otherwise widen the rule without a word. Load it, but say so.
		if err := rule.CheckKnownFields(data); err != nil {
			res.Warns = append(res.Warns, FileError{path, err})
		}
		return nil
	})
	return unread
}
