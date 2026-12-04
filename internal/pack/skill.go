package pack

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/websentry-ai/paws/internal/catalog"
)

// markerFile sits in every skill directory paws installed. paws only ever replaces or
// removes a skill directory that carries it, so a skill the user wrote or cloned stays theirs.
const markerFile = ".paws-skill.json"

type marker struct {
	Skill  string `json:"skill"`
	Source string `json:"source"` // repo@ref, or catalog:<path>
	Hash   string `json:"hash,omitempty"`
	// Installed is the hash of what paws wrote (after placeholders). A directory whose content
	// no longer matches was edited by the user and is left alone.
	Installed string `json:"installed"`
	// Signed: a catalog signature vouched for these files (signature.go). paws then never replaces the copy with
	// files no signature vouches for, even before signatures are required.
	Signed bool `json:"signed,omitempty"`
}

// Fetch checks out repo (a host path, validated by the catalog) at ref (a commit SHA) into
// dest, an empty directory. git never prompts for credentials, and ctx ending kills it.
// Tests replace it.
var Fetch = func(ctx context.Context, repo, ref, dest string) error {
	if !catalog.RepoRe.MatchString(repo) || !catalog.RefRe.MatchString(ref) {
		return fmt.Errorf("refusing to fetch %q at %q: want github.com/owner/repo and a commit SHA", repo, ref)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		// "--" ends options: nothing in the catalog can become a git flag.
		{"fetch", "-q", "--depth", "1", "--", "https://" + repo, ref},
		{"-c", "advice.detachedHead=false", "checkout", "-q", "FETCH_HEAD"},
	} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dest
		// An empty GIT_ASKPASS overrides any askpass helper; with no terminal prompt either,
		// a repo that wants credentials fails at once instead of waiting for input.
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=")
		cmd.WaitDelay = time.Second // don't wait on a killed git's children holding the output pipe
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// skillFiles lists the files that make up a skill directory: regular files, skipping any
// path segment that starts with "." (.git, .github, editor and plugin metadata).
func skillFiles(fsys fs.FS) ([]string, error) {
	var files []string
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != "." && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	return files, err
}

// HashSkill is the content hash of a skill directory: sha256 over each file's
// slash-separated path and bytes, in sorted path order. Formatted sha256:<hex>.
func HashSkill(fsys fs.FS) (string, error) {
	files, err := skillFiles(fsys)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, f := range files {
		data, err := fs.ReadFile(fsys, f)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\x00%d\x00", f, len(data))
		h.Write(data)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// FetchUpstream checks out an upstream skill and returns its directory inside a temp dir
// (caller removes tmp) and its content hash.
func FetchUpstream(ctx context.Context, repo, ref, skillPath string) (dir, tmp, hash string, err error) {
	tmp, err = os.MkdirTemp("", "paws-skill-")
	if err != nil {
		return "", "", "", err
	}
	if err := Fetch(ctx, repo, ref, tmp); err != nil {
		os.RemoveAll(tmp)
		return "", "", "", err
	}
	dir = filepath.Join(tmp, filepath.FromSlash(path.Dir(skillPath)))
	// The skill directory must resolve inside the checkout: no symlinked parent leading out.
	realTmp, _ := filepath.EvalSymlinks(tmp)
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil || (realDir != realTmp && !strings.HasPrefix(realDir, realTmp+string(filepath.Separator))) {
		os.RemoveAll(tmp)
		return "", "", "", fmt.Errorf("skill path %s does not resolve inside the checkout", skillPath)
	}
	hash, err = HashSkill(os.DirFS(dir))
	if err != nil {
		os.RemoveAll(tmp)
		return "", "", "", err
	}
	return dir, tmp, hash, nil
}

// skillConfig is an org skill's config.yaml: placeholder defaults filled in at install.
type skillConfig struct {
	Placeholders map[string]string `yaml:"placeholders"`
}

// placeholders reads config.yaml from a skill directory; missing means none.
func placeholders(fsys fs.FS) (map[string]string, error) {
	data, err := fs.ReadFile(fsys, "config.yaml")
	if err != nil {
		return nil, nil
	}
	var c skillConfig
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("config.yaml: %w", err)
	}
	return c.Placeholders, nil
}

// installSkill copies the skill in src to <skillsDir>/<name>, filling {{PLACEHOLDER}}s in .md
// files. It leaves an existing directory alone, returning installed=false, unless paws installed
// it and nobody edited it since. The swap goes through a sibling temp dir so a failure leaves
// the old copy.
func installSkill(src fs.FS, skillsDir, name string, m marker) (installed bool, err error) {
	if !catalog.ValidSkillName(name) {
		return false, fmt.Errorf("invalid skill name %q", name)
	}
	dest := filepath.Join(skillsDir, name)
	if exists(dest) && !replaceable(dest) {
		return false, nil
	}
	if !m.Signed {
		h, err := HashSkill(src)
		m.Signed = err == nil && vouchedFor(h)
	}
	if !m.Signed && exists(dest) && readMarker(dest).Signed {
		return false, &SignatureError{Skill: name, Reason: "the installed copy was signed and these files aren't; keeping it"}
	}
	if err := writeSkill(src, skillsDir, name, m); err != nil {
		return false, err
	}
	return true, nil
}

// writeSkill stages the skill in full beside dest, then swaps it in, so a failed write leaves
// the copy that was there.
func writeSkill(src fs.FS, skillsDir, name string, m marker) error {
	dest := filepath.Join(skillsDir, name)
	vals, err := placeholders(src)
	if err != nil {
		return err
	}
	files, err := skillFiles(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(skillsDir, "."+name+"-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for _, f := range files {
		data, err := fs.ReadFile(src, f)
		if err != nil {
			return err
		}
		if strings.HasSuffix(f, ".md") {
			for k, v := range vals {
				data = []byte(strings.ReplaceAll(string(data), "{{"+k+"}}", v))
			}
		}
		rel := filepath.FromSlash(f)
		if !filepath.IsLocal(rel) || strings.ContainsRune(f, '\\') {
			return fmt.Errorf("refusing to write %q outside the skill folder", f) // on Windows a\..\x would leave it
		}
		out := filepath.Join(stage, rel)
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if st, err := fs.Stat(src, f); err == nil && st.Mode().Perm()&0o111 != 0 {
			mode = 0o755 // upstream scripts stay runnable
		}
		if err := os.WriteFile(out, data, mode); err != nil {
			return err
		}
	}
	if m.Installed, err = HashSkill(os.DirFS(stage)); err != nil {
		return err
	}
	mb, _ := json.MarshalIndent(m, "", "  ")
	if err := os.WriteFile(filepath.Join(stage, markerFile), mb, 0o644); err != nil {
		return err
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	if err := os.Rename(stage, dest); err != nil {
		return err
	}
	return nil
}

// pawsOwned reports whether a skill directory carries paws's install marker.
func pawsOwned(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, markerFile))
	return err == nil
}

// KeptCopies are the <dir>/<name> folders, of dirs, that hold a skill paws may not replace: the user's own, or a paws
// copy edited since.
func KeptCopies(dirs []string, name string) []string {
	var kept []string
	for _, d := range dirs {
		if p := filepath.Join(d, name); exists(p) && !replaceable(p) {
			kept = append(kept, p)
		}
	}
	return kept
}

// OwnCopies are the <dir>/<name> folders, of dirs, that the user put there: no paws install marker. A paws copy the
// user edited is not one of them.
func OwnCopies(dirs []string, name string) []string {
	var own []string
	seen := map[string]bool{}
	for _, d := range dirs {
		p := filepath.Join(d, name)
		if seen[filepath.Clean(p)] {
			continue
		}
		seen[filepath.Clean(p)] = true
		if exists(p) && !pawsOwned(p) {
			own = append(own, p)
		}
	}
	return own
}

// FromPaws reports whether paws installed the skill directory dir: it carries the install marker.
func FromPaws(dir string) bool { return pawsOwned(dir) }

// replaceable reports whether paws may overwrite or delete a skill directory: it installed it
// and the content still hashes to what it wrote. A user's edits make it theirs.
func replaceable(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, markerFile))
	if err != nil {
		return false
	}
	var m marker
	if json.Unmarshal(data, &m) != nil || m.Installed == "" {
		return false
	}
	now, err := HashSkill(os.DirFS(dir))
	return err == nil && now == m.Installed
}

// MirrorSkill copies the skill paws installed at <from>/<name> into <to>/<name>, a real copy with its own marker, so
// a harness that reads <to> loads it too. A skill paws didn't install in from, or a copy in to that paws doesn't own,
// is left alone; installed says whether it copied.
func MirrorSkill(from, to, name string) (installed bool, err error) {
	src := filepath.Join(from, name)
	data, err := os.ReadFile(filepath.Join(src, markerFile))
	if err != nil {
		return false, nil
	}
	var m marker
	if json.Unmarshal(data, &m) != nil {
		return false, nil
	}
	return installSkill(os.DirFS(src), to, name, marker{Skill: m.Skill, Source: m.Source, Hash: m.Hash, Signed: m.Signed})
}

// removeSkill removes a skill paws installed from the target's skills folder and its mirrors; removed is whether any
// copy went (the folder paws installs into can change as harnesses come and go).
func (t Target) removeSkill(name string) (removed bool, err error) {
	for _, m := range append(append([]string{}, t.Mirrors...), t.Elsewhere...) {
		if ok, _ := removeSkill(m, name); ok {
			removed = true
		}
	}
	ok, err := removeSkill(t.SkillsDir, name)
	return removed || ok, err
}

// untouched is replaceable plus a check the content hash can't make: it skips hidden paths, and paws writes none
// but the marker, so a hidden file or a link inside the skill is the user's.
func untouched(dir string) bool {
	if !replaceable(dir) {
		return false
	}
	ok := true
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return nil
		}
		if rel, _ := filepath.Rel(dir, p); rel != markerFile && d.Name() != ".DS_Store" && (strings.HasPrefix(d.Name(), ".") || !d.IsDir() && !d.Type().IsRegular()) {
			ok = false
			return filepath.SkipAll
		}
		return nil
	})
	return ok
}

// removeSkill deletes a skill directory only if paws installed it and it is unedited; it
// reports whether it removed it.
func removeSkill(skillsDir, name string) (bool, error) {
	if !catalog.ValidSkillName(name) {
		return false, fmt.Errorf("invalid skill name %q", name)
	}
	dir := filepath.Join(skillsDir, name)
	if !untouched(dir) {
		return false, nil
	}
	return true, os.RemoveAll(dir)
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// copyFile copies one file out of fsys, creating parent directories.
func copyFile(fsys fs.FS, src, dest string) error {
	in, err := fsys.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// Bundled-skill install outcomes.
const (
	BundledInstalled = "installed" // written (new, or replaced an older paws copy)
	BundledCurrent   = "current"   // already this exact version
	BundledKept      = "kept"      // the user's own or edited copy; left alone
)

// ReinstallBundledSkill installs a skill that ships inside the binary (fsys rooted at the skill directory) on an
// explicit reinstall: a paws copy is replaced even if the user edited it. A directory paws didn't install (no
// marker) is still kept.
func ReinstallBundledSkill(fsys fs.FS, skillsDir, name, source string) (string, error) {
	dest := filepath.Join(skillsDir, name)
	if exists(dest) && readMarker(dest).Installed == "" {
		return BundledKept, nil
	}
	if err := writeSkill(fsys, skillsDir, name, marker{Skill: name, Source: source}); err != nil {
		return "", err
	}
	return BundledInstalled, nil
}

// UpstreamMismatch: the skill files paws got don't hash to the expected value.
const UpstreamMismatch = "hash-mismatch"

// SkillFiles returns a skill directory by its content hash, with the catalog's signatures of it. The CLI points it at
// the paws backend, which keeps every catalog skill's files; nothing else is trusted, since the caller checks the hash
// and the signatures. Tests replace it.
var SkillFiles func(ctx context.Context, hash string) (fs.FS, []Signature, error)

// fetchSkill gets skill name's directory by hash; ok is false when what came back doesn't hash to want. Files that
// do are then checked against the catalog's signatures (VerifySkill): a *SignatureError when they don't pass.
func fetchSkill(ctx context.Context, name, want string) (fs.FS, bool, error) {
	if SkillFiles == nil {
		return nil, false, fmt.Errorf("no source for skill files")
	}
	fsys, sigs, err := SkillFiles(ctx, want)
	if err != nil {
		return nil, false, err
	}
	got, err := HashSkill(fsys)
	if err != nil || got != want {
		return nil, false, err
	}
	if err := VerifySkill(name, want, fsys, sigs); err != nil {
		return nil, false, err
	}
	return fsys, true, nil
}

// FetchedSkill is a skill FetchSkillByHash downloaded and checked; nothing is written until Install.
type FetchedSkill struct {
	fsys            fs.FS
	skillsDir, name string
	m               marker
}

// Install writes the fetched skill into its skills directory. A copy the user made their own or edited since the fetch
// checked is left as it is: BundledKept, as FetchSkillByHash says for one it finds before fetching.
func (f *FetchedSkill) Install() (string, error) {
	installed, err := installSkill(f.fsys, f.skillsDir, f.name, f.m)
	switch {
	case err != nil:
		return "", err
	case !installed:
		return BundledKept, nil
	}
	return BundledInstalled, nil
}

// FetchSkillByHash downloads skill name with the files that hash to want, to install with source (repo@ref, or
// catalog:<name>) in its marker; nothing is written until Install, so a caller can check that the install is still
// wanted first. Same rules as `paws add`: a user's own or edited copy is kept, and a paws copy already at this source
// and hash is not fetched again. With nothing to install (a kept or current copy, a mismatch) it returns nil and that
// outcome; files the catalog's signatures don't vouch for are an error (*SignatureError).
func FetchSkillByHash(ctx context.Context, skillsDir, name, source, want string) (*FetchedSkill, string, error) {
	if !catalog.ValidSkillName(name) {
		return nil, "", fmt.Errorf("invalid skill name %q", name)
	}
	if dest := filepath.Join(skillsDir, name); exists(dest) {
		if !replaceable(dest) {
			return nil, BundledKept, nil
		}
		// A copy installed before signatures were required is checked once now: it is fetched again with its
		// signature.
		if m := readMarker(dest); m.Source == source && m.Hash == want && (m.Signed || !signaturesRequired()) {
			return nil, BundledCurrent, nil
		}
	}
	fsys, ok, err := fetchSkill(ctx, name, want)
	if err != nil {
		return nil, "", err
	}
	if !ok {
		return nil, UpstreamMismatch, nil
	}
	return &FetchedSkill{fsys: fsys, skillsDir: skillsDir, name: name, m: marker{Skill: name, Source: source, Hash: want}}, "", nil
}

func readMarker(dir string) marker {
	var m marker
	data, _ := os.ReadFile(filepath.Join(dir, markerFile))
	json.Unmarshal(data, &m)
	return m
}

// PawsSkill is a skill directory that carries paws's install marker, so paws put it there.
type PawsSkill struct {
	Name   string
	Edited bool // its content no longer matches what paws wrote, so paws won't delete it
}

// PawsSkills lists the skills in skillsDir that paws installed, by the marker file. A directory without the
// marker is the user's and never appears here.
func PawsSkills(skillsDir string) []PawsSkill {
	entries, _ := os.ReadDir(skillsDir)
	var out []PawsSkill
	for _, e := range entries {
		dir := filepath.Join(skillsDir, e.Name())
		// A symbolic link to a skill is the user's wiring, not a directory paws installed.
		if !e.IsDir() || !catalog.ValidSkillName(e.Name()) || !pawsOwned(dir) {
			continue
		}
		out = append(out, PawsSkill{Name: e.Name(), Edited: !untouched(dir)})
	}
	return out
}

// RemoveBundledSkill removes a bundled skill paws installed and nobody edited; it reports
// whether it did.
func RemoveBundledSkill(skillsDir, name string) (bool, error) { return removeSkill(skillsDir, name) }
