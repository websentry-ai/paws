// Package gate is the paws decision engine: discover rules, resolve them to a decision, audit.
package gate

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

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
	gitRoot := repoRootAt(cwd)
	var trusted *Trusted
	for _, dir := range pawsDirs(cwd) {
		res.Dirs = append(res.Dirs, dir)
		if dir == user {
			loadDir(dir, &res)
			continue
		}
		root, skip := TrustRoot(dir, gitRoot)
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
		var off Result
		loadDir(dir, &off)
		i := slices.IndexFunc(res.Off, func(o OffRepo) bool { return o.Root == root })
		if i < 0 {
			res.Off = append(res.Off, OffRepo{Root: root})
			i = len(res.Off) - 1
		}
		res.Off[i].Rules = append(res.Off[i].Rules, off.Rules...)
		res.Off[i].Errs = append(res.Off[i].Errs, off.Errs...)
	}
	return res
}

// OffRules is how many rule files are off in res.Off.
func (res Result) OffRules() int {
	n := 0
	for _, o := range res.Off {
		n += o.Files()
	}
	return n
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

func loadDir(dir string, res *Result) {
	// WalkDir doesn't follow a symlinked root — resolve it first so a team-shared
	// .paws directory (a common pattern) doesn't silently load zero rules.
	root := dir
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		root = resolved
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if rel, _ := filepath.Rel(root, path); !rule.IsRuleFile(rel) {
			return nil
		}
		data, err := os.ReadFile(path)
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
}
