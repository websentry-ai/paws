package gate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"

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

// LoadTrusted reads TrustFile; a missing or unreadable file trusts nothing.
func LoadTrusted() Trusted {
	var t Trusted
	if path := TrustFile(); path != "" {
		if data, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(data, &t)
		}
	}
	return t
}

// Has reports whether the repo folder root (a real path, see TrustRoot) is trusted.
func (t Trusted) Has(root string) bool { return slices.Contains(t.Repos, root) }

// TrustRoot is the folder whose trust turns on the rules in the .paws folder pawsDir: the repo root when the .paws
// folders in scope sit in a git repo (gitRoot), else the folder holding pawsDir. It is a real path, so a symlink or
// another spelling of the folder is the same repo.
func TrustRoot(pawsDir, gitRoot string) string {
	root := gitRoot
	if root == "" {
		root = filepath.Dir(pawsDir)
	}
	return RealPath(root)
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
}

// Files is how many rule files the repo has: the rules plus the files that don't parse.
func (o OffRepo) Files() int { return len(o.Rules) + len(o.Errs) }
