// Package gate is the paws decision engine: discover rules, resolve them to a decision, audit.
package gate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	// from is "packs" for a rule loaded from a packs folder, "portal" for one from UserDir's portal folder.
	from map[*rule.Rule]string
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
	res.markShadowed()
	return res
}

// markShadowed sets PortalCopy on each pack binding (from UserDir's packs or a trusted repo's .paws/packs) that a portal
// action replaces: same skill, the binding's name as the action id, same event and matcher. Both would deny the same
// call, and each would grade and upload its own outcome of the one block, so the gate uses the portal's (what the
// account set, checks and all) and the binding only when the portal's can't enforce (see Decide). A binding the team
// widened fires on other calls too, and stays a rule of its own.
func (res Result) markShadowed() {
	portal := map[string]*rule.Rule{}
	for r, from := range res.from {
		if from == "portal" && r.Action.Type == rule.ActionRequireSkill {
			portal[r.Action.Skill+"\x00"+r.Name] = r
		}
	}
	for r, from := range res.from {
		if from != "packs" || r.Action.Type != rule.ActionRequireSkill {
			continue
		}
		if p := portal[r.Action.Skill+"\x00"+PortalRuleName(r.Action.Skill, r.Name, 0)]; p != nil && p.Event == r.Event && p.Matcher == r.Matcher {
			r.PortalCopy = p
		}
	}
}

// PortalRuleName is the file and rule name paws gives a portal action: "<skill>--<action id>", the id cut to file-name
// characters; the action's position stands in for a missing id. An id that had to change gets a short hash of the
// original, so two ids that cut to the same text still get different files.
func PortalRuleName(skill string, id any, i int) string {
	raw := ""
	switch v := id.(type) {
	case float64: // a JSON number
		raw = strconv.FormatFloat(v, 'f', -1, 64)
	case string:
		raw = v
	}
	s := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, raw)
	if len(s) > 64 {
		s = s[:64]
	}
	if s != raw {
		sum := sha256.Sum256([]byte(raw))
		s += "-" + hex.EncodeToString(sum[:4])
	}
	if s == "" {
		s = fmt.Sprint(i + 1)
	}
	return skill + "--" + s
}

// countDir counts rule files under a .paws folder for OffRules; a test counts its calls.
var countDir = countRuleFiles

// MaxOffCount is how many entries OffRules looks at, across every untrusted .paws, before it stops counting.
const MaxOffCount = 1000

// OffRules is how many rule files the untrusted repos in scope hold, by name alone (none is opened), and more when
// it stopped at MaxOffCount entries: then there are at least n. It doesn't follow symlinked folders inside a .paws.
// Only the session-start notice and explain call it, never a tool call's gate.
func (res Result) OffRules() (n int, more bool) {
	budget := MaxOffCount
	for _, o := range res.Off {
		n += len(o.Rules) + len(o.Errs) // read by RootRules
		for _, dir := range o.Dirs {
			root := dir
			if resolved, err := filepath.EvalSymlinks(dir); err == nil {
				root = resolved // the .paws itself may be a link (a team-shared folder); links inside it aren't followed
			}
			c, stopped := countDir(root, &budget)
			if n += c; stopped {
				return n, true
			}
		}
	}
	return n, false
}

// countRuleFiles counts the rule files under root by name, reading at most *budget entries, 256 at a time, so a
// folder with millions of entries costs no more than the budget. stopped is set when entries were left unread. It
// opens folders only (never a file), and doesn't follow a symlinked folder.
func countRuleFiles(root string, budget *int) (n int, stopped bool) {
	walkRoot, err := os.OpenRoot(root)
	if err != nil {
		return 0, false
	}
	defer walkRoot.Close()
	stack := []string{"."} // paths relative to root; os.Root refuses any that resolve outside it
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		f, err := walkRoot.Open(dir)
		if err != nil {
			continue
		}
		for {
			entries, err := f.ReadDir(256)
			for _, e := range entries {
				if *budget <= 0 {
					f.Close()
					return n, true
				}
				*budget--
				p := filepath.Join(dir, e.Name())
				if e.IsDir() { // a symlink is no folder here: not followed
					if !skippedDir(e.Name()) { // a .paws inside a .paws, or a set-aside portal folder, never loads: not counted
						stack = append(stack, p)
					}
				} else if rule.IsRuleFile(p) {
					n++
				}
			}
			if err != nil { // io.EOF: the folder is done
				break
			}
		}
		f.Close()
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

// PortalAsidePrefix names the folders in UserDir that hold a previous login's portal rules while login swaps them
// out. Rules under a folder with this name are never loaded or counted, in any .paws.
const PortalAsidePrefix = ".portal-old-"

// skippedDir reports whether a folder inside a .paws is never loaded: a nested .paws (see TrustRoot), or a set-aside
// portal folder.
func skippedDir(name string) bool {
	return strings.EqualFold(name, ".paws") || strings.HasPrefix(name, PortalAsidePrefix)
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
			if path != root && skippedDir(d.Name()) {
				return filepath.SkipDir // a .paws inside a .paws (see TrustRoot) or a set-aside portal folder
			}
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		if !rule.IsRuleFile(rel) {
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
		if top, _, _ := strings.Cut(filepath.ToSlash(rel), "/"); top == "packs" || top == "portal" && dir == UserDir() {
			if res.from == nil {
				res.from = map[*rule.Rule]string{}
			}
			res.from[r] = top
		}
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
