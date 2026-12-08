// Package pack installs and removes catalog packs: bindings into a packs directory the gate
// loads, the skills they require into Claude Code's skills directory, and a state file.
package pack

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/websentry-ai/paws/internal/catalog"
)

// Target is where a pack installs.
type Target struct {
	PacksDir  string // bindings go to <PacksDir>/<pack>/<catalog-relative path>
	SkillsDir string // skills go to <SkillsDir>/<skill>
	StateFile string
	// Mirrors are other harnesses' skills folders: each skill paws installs is copied into each, and removed with it.
	Mirrors []string
	// Elsewhere are other harnesses' skills folders paws doesn't copy into now (their hook is gone, or in another
	// repo): a skill removed here is removed there too, so no stale copy outlives its pack.
	Elsewhere []string
	// InUse, when set, names skills something besides the packs still needs (the portal's): removing a pack keeps them.
	InUse func(skill string) bool
	// Taken, when set, lists the user's own folders (no paws marker) of skill in the skills folders the agents that
	// run paws load. paws installs no skill that clashes with one, and no rule that needs it.
	Taken func(skill string) []string
}

// UserTarget installs for one user: bindings under the paws user dir (loaded in every repo),
// skills into Claude Code's user skills ($CLAUDE_CONFIG_DIR/skills or ~/.claude/skills).
func UserTarget(userDir string) Target {
	claude := os.Getenv("CLAUDE_CONFIG_DIR")
	if claude == "" {
		home, _ := os.UserHomeDir()
		claude = filepath.Join(home, ".claude")
	}
	return Target{
		PacksDir:  filepath.Join(userDir, "packs"),
		SkillsDir: filepath.Join(claude, "skills"),
		StateFile: filepath.Join(userDir, "installed.yaml"),
	}
}

// ProjectTarget installs into a repo, to commit and share: .paws/packs and .claude/skills.
func ProjectTarget(root string) Target {
	return Target{
		PacksDir:  filepath.Join(root, ".paws", "packs"),
		SkillsDir: filepath.Join(root, ".claude", "skills"),
		StateFile: filepath.Join(root, ".paws", "installed.yaml"),
	}
}

func (t Target) inUse(skill string) bool { return t.InUse != nil && t.InUse(skill) }

func (t Target) taken(skill string) []string {
	if t.Taken == nil {
		return nil
	}
	return t.Taken(skill)
}

// Installed is one pack's record in the state file.
type Installed struct {
	Bindings []string          `yaml:"bindings"`
	Picks    map[string]string `yaml:"picks,omitempty"`
	Skills   []string          `yaml:"skills,omitempty"` // skills this pack requires; removing it removes paws's unedited copies
	At       string            `yaml:"at"`
}

// State is the state file: installed packs by name.
type State struct {
	Packs map[string]*Installed `yaml:"packs"`
}

// LoadState reads the state file; a missing file is an empty state.
func LoadState(file string) (*State, error) {
	s := &State{Packs: map[string]*Installed{}}
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(data, s); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if s.Packs == nil {
		s.Packs = map[string]*Installed{}
	}
	for name, p := range s.Packs {
		if p == nil { // `writing: null` in a damaged or hand-edited file: still an installed pack, with no record
			s.Packs[name] = &Installed{}
		}
	}
	return s, nil
}

func (s *State) save(file string) error {
	data, err := yaml.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// Resolve turns a pack name, or a single binding ("writing/humanizer-pr"), into the pack name
// to record and the bindings to install. picks chooses one option per pick_one group; groups
// left out take their default (or ask when choose is set).
func Resolve(c *catalog.Catalog, name string, picks map[string]string, choose func(catalog.PickOne) string) (string, []string, map[string]string, error) {
	if p, ok := c.Packs[name]; ok {
		bindings := append([]string{}, p.Bindings...)
		chosen := map[string]string{}
		for g := range picks {
			if !hasGroup(p, g) {
				return "", nil, nil, fmt.Errorf("pack %s has no pick_one group %q", name, g)
			}
		}
		for _, g := range p.PickOne {
			opt, ok := picks[g.Name]
			if !ok && choose != nil {
				opt = choose(g)
			}
			if opt == "" {
				opt = g.Default
			}
			rels, ok := g.Options[opt]
			if !ok {
				return "", nil, nil, fmt.Errorf("pack %s: %q is not an option of %s (have %s)", name, opt, g.Name, strings.Join(optionNames(g), ", "))
			}
			chosen[g.Name] = opt
			bindings = append(bindings, rels...)
		}
		return name, bindings, chosen, nil
	}
	rel := strings.TrimSuffix(name, ".md") + ".md"
	if _, ok := c.Bindings[rel]; ok {
		if len(picks) > 0 {
			return "", nil, nil, fmt.Errorf("--pick applies to packs, not the single binding %s", name)
		}
		return strings.TrimSuffix(rel, ".md"), []string{rel}, nil, nil
	}
	return "", nil, nil, fmt.Errorf("no pack or binding named %q (try `unbound-paws search <text>`)", name)
}

func hasGroup(p *catalog.Pack, name string) bool {
	for _, g := range p.PickOne {
		if g.Name == name {
			return true
		}
	}
	return false
}

// InstallDir is where an install's bindings live. Packs take <packs>/<pack>; a single binding
// (category/name) goes under <packs>/_bindings so it can never share a directory with a pack
// named like its category. Pack names can't start with "_".
func InstallDir(t Target, name string) string {
	if strings.Contains(name, "/") {
		return filepath.Join(t.PacksDir, "_bindings", filepath.FromSlash(name))
	}
	return filepath.Join(t.PacksDir, name)
}

func optionNames(g catalog.PickOne) []string {
	var names []string
	for n := range g.Options {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Result describes what Add did, for the CLI to print.
type Result struct {
	Pack      string
	Bindings  []string
	Installed []string // skills paws installed or updated
	// Kept are the paws copies, in SkillsDir or a mirror, that the user edited since paws installed them; left as they
	// are, and their rules still apply.
	Kept []string
	// Clashes are the skills the user already has a copy of their own of (Target.Taken): paws installed neither the
	// skill nor the bindings that need it.
	Clashes []Clash
}

// Clash is a skill paws left out because the user has their own by that name in Dirs; Bindings needed it.
type Clash struct {
	Skill    string
	Dirs     []string
	Bindings []string
}

// Add installs bindings as pack name into t. Re-adding a pack replaces it (an upgrade).
func Add(c *catalog.Catalog, name string, bindings []string, picks map[string]string, t Target) (*Result, error) {
	st, err := LoadState(t.StateFile)
	if err != nil {
		return nil, err
	}
	res := &Result{Pack: name, Bindings: bindings}
	var made created
	ok := false
	defer func() {
		if !ok { // a later step failed: take back the copies this call created, and only those
			made.undo(t.SkillsDir)
		}
	}()

	// Skills first: a binding must never be live before the skill it requires can load.
	done, need, err := installSkills(c, bindings, t, res, &made)
	if err != nil {
		return nil, err
	}
	if len(res.Clashes) > 0 {
		var live []string // the bindings whose skill paws could put in place
		for _, rel := range bindings {
			if b := c.Bindings[rel]; b.Action.Type != "require-skill" || done[b.Action.Skill] {
				live = append(live, rel)
			}
		}
		bindings = live
		res.Bindings = live
	}
	if err := writeBindings(c, bindings, InstallDir(t, name)); err != nil {
		return nil, err
	}

	// A skill another pack also installed is reinstalled (it is paws-owned), so every pack that
	// needs it lists it and Remove keeps it until the last one goes.
	var dropped []string // skills an earlier install of this pack needed and this one doesn't
	if prev := st.Packs[name]; prev != nil {
		for _, sk := range prev.Skills {
			if !done[sk] {
				dropped = append(dropped, sk)
			}
		}
	}
	st.Packs[name] = &Installed{Bindings: bindings, Picks: picks, Skills: need, At: time.Now().UTC().Format(time.RFC3339)}
	if err := st.save(t.StateFile); err != nil {
		return nil, err
	}
	ok = true
	for _, sk := range dropped {
		if !st.needs(sk) && !t.inUse(sk) {
			t.removeSkill(sk)
		}
	}
	return res, nil
}

// created is what one Add call put where nothing was before: a failed Add takes back these copies, and only these.
type created struct {
	skills   []string    // in the target's SkillsDir
	mirrored [][2]string // {mirror folder, skill}: copies in another harness's folder
}

func (m *created) undo(skillsDir string) {
	for _, s := range m.skills {
		removeSkill(skillsDir, s)
	}
	for _, mm := range m.mirrored {
		removeSkill(mm[0], mm[1])
	}
}

// installSkills puts in place the skill each require-skill binding needs, in t.SkillsDir and its mirrors, and records
// in res what it installed, kept and left out. A skill the user has a copy of their own of clashes: neither it nor
// the bindings that need it are installed. done is the skills in place; need is every skill the bindings require,
// kept ones too (Remove takes paws's copies of each). Copies made where nothing was before go in made.
func installSkills(c *catalog.Catalog, bindings []string, t Target, res *Result, made *created) (done map[string]bool, need []string, err error) {
	done = map[string]bool{}
	clash := map[string]int{} // skill -> index in res.Clashes
	for _, rel := range bindings {
		b := c.Bindings[rel]
		if b.Action.Type != "require-skill" {
			continue
		}
		if i, ok := clash[b.Action.Skill]; ok {
			res.Clashes[i].Bindings = append(res.Clashes[i].Bindings, rel)
			continue
		}
		if done[b.Action.Skill] {
			continue
		}
		if own := t.taken(b.Action.Skill); len(own) > 0 {
			clash[b.Action.Skill] = len(res.Clashes)
			res.Clashes = append(res.Clashes, Clash{Skill: b.Action.Skill, Dirs: own, Bindings: []string{rel}})
			continue
		}
		done[b.Action.Skill] = true
		existed := exists(filepath.Join(t.SkillsDir, b.Action.Skill))
		installed, err := installBindingSkill(c, b, t.SkillsDir)
		if err != nil {
			return nil, nil, fmt.Errorf("skill %s: %w", b.Action.Skill, err)
		}
		if installed {
			if !existed {
				made.skills = append(made.skills, b.Action.Skill)
			}
			if err := mirrorSkill(t, b.Action.Skill, res, made); err != nil {
				return nil, nil, err
			}
			res.Installed = append(res.Installed, b.Action.Skill)
		} else {
			res.Kept = append(res.Kept, KeptCopies(append([]string{t.SkillsDir}, t.Mirrors...), b.Action.Skill)...)
		}
		need = append(need, b.Action.Skill)
	}
	return done, need, nil
}

// mirrorSkill copies skill, just installed in t.SkillsDir, into each of t.Mirrors. A mirror copy the user edited is
// kept as it is, and listed in res.Kept.
func mirrorSkill(t Target, skill string, res *Result, made *created) error {
	for _, m := range t.Mirrors {
		was := exists(filepath.Join(m, skill))
		copied, err := MirrorSkill(t.SkillsDir, m, skill)
		if err != nil {
			return fmt.Errorf("skill %s: copy to %s: %w", skill, m, err)
		}
		if !was {
			made.mirrored = append(made.mirrored, [2]string{m, skill})
		} else if !copied {
			res.Kept = append(res.Kept, filepath.Join(m, skill))
		}
	}
	return nil
}

// writeBindings replaces the pack folder dest with bindings (and their digest files), copied from the catalog. They
// are staged next to dest and renamed into place, so a failed copy leaves the old pack as it was.
func writeBindings(c *catalog.Catalog, bindings []string, dest string) error {
	stage := filepath.Join(filepath.Dir(dest), "."+filepath.Base(dest)+".new")
	os.RemoveAll(stage)
	defer os.RemoveAll(stage)
	if err := os.MkdirAll(stage, 0o755); err != nil { // every binding may have clashed: an empty pack is still a pack
		return err
	}
	for _, rel := range bindings {
		b := c.Bindings[rel]
		files := []string{rel}
		dir := path.Dir(rel)
		if b.Action.Digest != "" {
			files = append(files, path.Join(dir, filepath.ToSlash(b.Action.Digest)))
		}
		for _, f := range files {
			if err := copyFile(c.FS, catalog.BindingPath(f), filepath.Join(stage, filepath.FromSlash(f))); err != nil {
				return err
			}
		}
	}
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	return os.Rename(stage, dest)
}

// needs reports whether any installed pack lists skill.
func (s *State) needs(skill string) bool {
	for _, p := range s.Packs {
		for _, sk := range p.Skills {
			if sk == skill {
				return true
			}
		}
	}
	return false
}

// installBindingSkill installs the skill a require-skill binding names: an upstream skill from the paws backend by
// its pinned content hash (checked here), or one from the catalog's own skills/ directory.
func installBindingSkill(c *catalog.Catalog, b *catalog.Binding, skillsDir string) (bool, error) {
	if !catalog.ValidSkillName(b.Action.Skill) {
		return false, fmt.Errorf("invalid skill name %q", b.Action.Skill)
	}
	if dest := filepath.Join(skillsDir, b.Action.Skill); exists(dest) && !replaceable(dest) {
		return false, nil // the user's own (or edited) copy wins; nothing to fetch
	}
	u := b.Upstream
	if u.Repo == "" {
		src, err := subFS(c, catalog.LocalSkillDir(b))
		if err != nil {
			return false, err
		}
		return installSkill(src, skillsDir, b.Action.Skill, marker{Skill: b.Action.Skill, Source: "catalog:" + catalog.LocalSkillDir(b)})
	}
	fsys, ok, err := fetchSkill(context.Background(), u.ContentHash)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("content hash mismatch for %s@%s: the files don't hash to the catalog's %s; refusing to install", u.Repo, u.Ref, u.ContentHash)
	}
	return installSkill(fsys, skillsDir, b.Action.Skill, marker{Skill: b.Action.Skill, Source: u.Repo + "@" + u.Ref, Hash: u.ContentHash})
}

// Remove uninstalls a pack: its bindings, and skills paws installed for it that no other
// installed pack still needs.
func Remove(name string, t Target) (removedSkills []string, err error) {
	st, err := LoadState(t.StateFile)
	if err != nil {
		return nil, err
	}
	inst, ok := st.Packs[name]
	if !ok {
		return nil, fmt.Errorf("pack %q is not installed", name)
	}
	if err := os.RemoveAll(InstallDir(t, name)); err != nil {
		return nil, err
	}
	delete(st.Packs, name)
	for _, s := range inst.Skills {
		if st.needs(s) || t.inUse(s) {
			continue
		}
		removed, err := t.removeSkill(s)
		if err != nil {
			return removedSkills, err
		}
		if removed {
			removedSkills = append(removedSkills, s)
		}
	}
	return removedSkills, st.save(t.StateFile)
}

// subFS roots the catalog FS at dir, failing if dir is not there.
func subFS(c *catalog.Catalog, dir string) (fs.FS, error) {
	if st, err := fs.Stat(c.FS, dir); err != nil || !st.IsDir() {
		return nil, fmt.Errorf("no skill directory %s", c.Display(dir))
	}
	return fs.Sub(c.FS, dir)
}
