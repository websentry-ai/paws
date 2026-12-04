package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/websentry-ai/paws/internal/catalog"
	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/harness"
	"github.com/websentry-ai/paws/internal/pack"
	"github.com/websentry-ai/paws/internal/rule"
)

// packFlags are the flags shared by the pack commands.
type packFlags struct {
	project bool
	portal  bool // index: the portal's /catalog shape
	catalog string
	picks   map[string]string
	out     string
	args    []string
}

func parsePackFlags(args []string, allowed ...string) (packFlags, error) {
	f := packFlags{picks: map[string]string{}}
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			f.args = append(f.args, a)
			continue
		}
		if flag, val, ok := strings.Cut(a, "="); ok && strings.HasPrefix(a, "--") {
			// --pick=g=o and --catalog=dir: split once and reuse the two-arg path below.
			args = append(args[:i+1], append([]string{val}, args[i+1:]...)...)
			a = flag
		}
		if !ok[a] {
			return f, fmt.Errorf("unknown flag %q", a)
		}
		switch a {
		case "--project":
			f.project = true
			continue
		case "--portal":
			f.portal = true
			continue
		}
		if i+1 >= len(args) {
			return f, fmt.Errorf("%s needs a value", a)
		}
		i++
		switch a {
		case "--catalog":
			f.catalog = args[i]
		case "-o":
			f.out = args[i]
		case "--pick":
			g, o, found := strings.Cut(args[i], "=")
			if !found || g == "" || o == "" {
				return f, fmt.Errorf("--pick wants group=option, got %q", args[i])
			}
			f.picks[g] = o
		}
	}
	return f, nil
}

// errNoCatalogDir: a command that reads a whole catalog needs one on disk; the published catalog is on the server.
var errNoCatalogDir = fmt.Errorf("the catalog lives on the paws server now: browse it at %s/catalog, or pass --catalog <dir> for one on disk", defaultSiteURL)

// loadCatalog reads the catalog in a directory given with --catalog or, with none, the slice of the published
// catalog that names needs (from the paws backend, which then also serves the skill files).
func loadCatalog(dir string, names ...string) (*catalog.Catalog, error) {
	if dir == "" {
		if len(names) == 0 {
			return nil, errNoCatalogDir
		}
		api, err := catalogAPI()
		if err != nil {
			return nil, err
		}
		useSkillFiles(api)
		return remoteCatalog(api, names)
	}
	// Full validation: names become paths and refs reach git, so a catalog that fails any check installs nothing.
	c, probs := catalog.Validate(dir)
	if len(probs) > 0 {
		for _, p := range probs {
			fmt.Fprintln(os.Stderr, "paws: catalog:", p)
		}
		return nil, fmt.Errorf("catalog has %d problem(s)", len(probs))
	}
	return c, nil
}

func target(project bool) pack.Target {
	cwd, _ := os.Getwd()
	root := projectRoot(cwd)
	t := pack.UserTarget(gate.UserDir())
	if project {
		t = pack.ProjectTarget(root)
	}
	stores := skillStores(!project, root)
	t.SkillsDir, t.Mirrors = stores[0], stores[1:]
	t.Elsewhere = otherSkillDirs(!project, root, stores)
	if !project {
		// Portal sync installs into the same user folders: a skill the portal turns on outlives a pack's removal.
		t.InUse = func(skill string) bool { return slices.Contains(loadPortalState().Skills, skill) }
	}
	loaded := loadedSkillDirs(!project, root, nil)
	t.Taken = func(skill string) []string { return pack.OwnCopies(loaded, skill) }
	return t
}

// loadedSkillDirs are the skills folders the agents that run paws load skills from: their user folders, plus, for a
// project (global false), the project's at root, since an agent loads both. An agent counts when its hook is here
// (global, or root's) or it is named in also; with none, Claude Code. A skill of the user's own in one of these
// clashes with paws's copy: the agent would load one or the other.
func loadedSkillDirs(global bool, root string, also []string) []string {
	var hooked []harness.Adapter
	for _, a := range installOrder() {
		if hookedIn(a) || slices.Contains(also, a.Name()) {
			hooked = append(hooked, a)
		}
	}
	if len(hooked) == 0 {
		hooked = []harness.Adapter{defaultAdapter()}
	}
	// An adapter's SkillDirs also list the other agents' folders, whose skills its agent can read when a deny names
	// the file but doesn't load; and the project's folders, which a global install doesn't touch.
	notOwn := func(a harness.Adapter, d string) bool {
		if filepath.Clean(d) == filepath.Clean(a.SkillsDirFor(a.HookFile(true, root))) {
			return false // its user folder, even where root is the home folder and the project's is the same path
		}
		for _, b := range adapters {
			for _, g := range []bool{false, true} {
				if s := b.SkillsDirFor(b.HookFile(g, root)); s != "" && filepath.Clean(s) == filepath.Clean(d) &&
					(b.Name() != a.Name() || global && !g) {
					return true
				}
			}
		}
		return false
	}
	var dirs []string
	for _, a := range hooked {
		for _, d := range a.SkillDirs(root) {
			if !notOwn(a, d) && !slices.Contains(dirs, d) {
				dirs = append(dirs, d)
			}
		}
	}
	return dirs
}

// hookedNames are the names of the agents whose paws hook is here: global, or cwd's project.
func hookedNames() []string {
	var names []string
	for _, a := range installOrder() {
		if hookedIn(a) {
			names = append(names, a.Name())
		}
	}
	return names
}

// clashNote tells the user paws left a skill out because they have their own by that name: "you already have a
// skill named "x" (~/.claude/skills/x), so paws won't <what>. Rename or remove yours, then <again>."
func clashNote(skill string, dirs []string, what, again string) string {
	return fmt.Sprintf("you already have a skill named %q (%s), so paws won't %s. Rename or remove yours, then %s.",
		skill, strings.Join(tildeAll(dirs), ", "), what, again)
}

// skillStores are the skills folders, user (global) or the project's at root, of each harness that runs paws here:
// paws installs skills into the first and copies them into the rest. Claude Code's comes first when its hook is
// there; with no harness hooked, Claude Code's folder alone, so a skill added before init is in place.
func skillStores(global bool, root string) []string {
	var dirs []string
	for _, a := range installOrder() {
		if !hookedIn(a) {
			continue
		}
		if d := a.SkillsDirFor(a.HookFile(global, root)); d != "" {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		a := defaultAdapter()
		dirs = []string{a.SkillsDirFor(a.HookFile(global, root))}
	}
	return dirs
}

// otherSkillDirs are the same scope's skills folders of every harness, hooked or not, minus skip.
func otherSkillDirs(global bool, root string, skip []string) []string {
	var dirs []string
	for _, a := range adapters {
		if d := a.SkillsDirFor(a.HookFile(global, root)); d != "" && !slices.Contains(skip, d) {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// Add installs packs or single bindings: `paws add [--project] [--pick group=option] NAME...`.
func Add(args []string) int {
	f, err := parsePackFlags(args, "--project", "--catalog", "--pick")
	if err == nil && len(f.args) == 0 {
		err = fmt.Errorf("name a pack or binding to add")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\nusage: unbound-paws add [--project] [--pick group=option] <pack|category/binding>...\n", err)
		return 2
	}
	c, err := loadCatalog(f.catalog, f.args...)
	if err != nil {
		var unknown *unknownName
		if errors.As(err, &unknown) {
			fmt.Fprintf(os.Stderr, "paws: %v%s Run `%s search <word>` to look for it.\n", err, didYouMean(unknown.name), cliName)
			return 1
		}
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	if f.catalog != "" {
		// A catalog on disk still installs upstream skills from the backend, by hash: the same backend add asks.
		api, err := catalogAPI()
		if err != nil {
			fmt.Fprintf(os.Stderr, "paws: %v\n", err)
			return 1
		}
		useSkillFiles(api)
	}
	t := target(f.project)
	var wrote []string // the folders add wrote the rules into: the person chose these
	code := 0
	for _, name := range f.args {
		packName, bindings, picks, err := pack.Resolve(c, name, f.picks, askPick)
		if err != nil {
			fmt.Fprintf(os.Stderr, "paws: %v\n", err)
			code = 1
			break // the packs added before it stay, and still get the trust step below
		}
		res, err := pack.Add(c, packName, bindings, picks, t)
		if err != nil {
			fmt.Fprintf(os.Stderr, "paws: add %s: %v\n", name, err)
			code = 1
			break
		}
		for _, c := range res.Clashes {
			fmt.Fprintf(os.Stderr, "paws: %s\n", clashNote(c.Skill, c.Dirs, "install it or turn on its "+count(len(c.Bindings), "rule"),
				fmt.Sprintf("run `%s add %s%s` again", cliName, map[bool]string{true: "--project ", false: ""}[f.project], name)))
		}
		wrote = append(wrote, gate.RealPath(pack.InstallDir(t, res.Pack)))
		fmt.Printf("Added %s: %s\n", bold(res.Pack), count(len(res.Bindings), "rule"))
		fmt.Printf("  %-12s %s\n", "rules", tilde(pack.InstallDir(t, res.Pack)))
		for _, s := range res.Installed {
			fmt.Printf("  %-12s installed in %s\n", s, tilde(filepath.Join(t.SkillsDir, s)))
		}
		for _, dir := range res.Kept {
			fmt.Printf("  %-12s %s\n", filepath.Base(dir), keptNote(dir))
		}
		for _, m := range t.Mirrors {
			if slices.ContainsFunc(res.Installed, func(s string) bool { return !slices.Contains(res.Kept, filepath.Join(m, s)) }) {
				fmt.Printf("  %-12s copied to %s\n", "skills", tilde(m))
			}
		}
	}
	if f.project && len(wrote) > 0 {
		// The rules went into the repo's .paws: a repo's own rules run only once the user trusts it.
		cwd, _ := os.Getwd()
		root := gate.TrustRootAt(cwd)
		switch {
		case byPerson():
			// The rules add wrote need no question; any others the repo has are listed and asked about.
			trustOnSetup(root, func(p string) bool {
				return slices.ContainsFunc(wrote, func(d string) bool { return strings.HasPrefix(gate.RealPath(p), d+string(filepath.Separator)) })
			})
		case !gate.LoadTrusted().Has(root):
			fmt.Printf("\nThis repo's rules, these included, are off until you trust it: run `%s trust` in your terminal.\n", cliName)
		}
	}
	if !hookRegistered() {
		fmt.Printf("\nNo agent runs paws here yet. Turn it on with one of:\n")
		for _, l := range [][2]string{{cliName + " init --global", "every repo"}, {cliName + " init", "this repo only"}} {
			fmt.Printf("  %s%s %s\n", cyan(l[0]), strings.Repeat(" ", max(0, 28-len(l[0]))), dim(l[1])) // pad the text, not the colour codes
		}
	}
	return code
}

// keptNote says why paws left the skill folder dir as it is: the user's own, or a paws copy edited since.
func keptNote(dir string) string {
	if pack.FromPaws(dir) {
		return "already in " + tilde(dir) + ", edited since paws installed it; left as is"
	}
	return "already in " + tilde(dir) + ", not from paws; left as is"
}

// didYouMean is " Did you mean a, b?" for the catalog names nearest to name, or "" when none is close or the
// catalog can't be listed.
func didYouMean(name string) string {
	api, err := catalogAPI()
	if err != nil {
		return ""
	}
	names, err := catalogNames(api)
	if err != nil {
		return "" // the nearest name might be on a page that failed to load
	}
	near := closestNames(name, names)
	if len(near) == 0 {
		return ""
	}
	for i, n := range near {
		near[i] = printable(n) // the names come from the server
	}
	return " Did you mean " + strings.Join(near, ", ") + "?"
}

// askPick prompts for a pick_one option when stdin is a terminal; otherwise it takes the default.
func askPick(g catalog.PickOne) string {
	if st, err := os.Stdin.Stat(); err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return ""
	}
	var names []string
	for n := range g.Options {
		names = append(names, n)
	}
	sort.Strings(names)
	fmt.Printf("%s", g.Name)
	if g.Description != "" {
		fmt.Printf(" (%s)", g.Description)
	}
	fmt.Printf(": pick one of %s [%s]: ", strings.Join(names, ", "), g.Default)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		fmt.Println() // Ctrl-D, or /dev/null (a char device too): no Enter ended the prompt line
	}
	return strings.TrimSpace(line)
}

// hookRegistered reports whether any harness runs paws in this repo or for this user.
func hookRegistered() bool {
	for _, a := range adapters {
		if hookedIn(a) {
			return true
		}
	}
	return false
}

// hookedIn reports whether harness a runs paws in this repo or for this user.
func hookedIn(a harness.Adapter) bool {
	cwd, _ := os.Getwd()
	for _, p := range a.HookFiles(projectRoot(cwd)) {
		if hasPawsHook(p) {
			return true
		}
	}
	return false
}

// Remove uninstalls a pack: `paws remove [--project] NAME`.
func Remove(args []string) int {
	f, err := parsePackFlags(args, "--project")
	if err == nil && len(f.args) != 1 {
		err = fmt.Errorf("name one pack to remove")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\nusage: unbound-paws remove [--project] <pack>\n", err)
		return 2
	}
	skills, err := pack.Remove(f.args[0], target(f.project))
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	fmt.Printf("Removed %s\n", bold(f.args[0]))
	for _, s := range skills {
		fmt.Printf("  %-12s removed\n", s)
	}
	return 0
}

// List shows installed packs with local fire counts: `paws list [--project]`.
func List(args []string) int {
	f, err := parsePackFlags(args, "--project")
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 2
	}
	fires := fireCounts(filepath.Join(gate.UserDir(), "audit.log"))
	scopes := packScopes()
	if f.project {
		scopes = []bool{true}
	}
	any := false
	for _, project := range scopes {
		t := target(project)
		st, err := pack.LoadState(t.StateFile)
		if err != nil {
			fmt.Fprintf(os.Stderr, "paws: %v\n", err)
			return 1
		}
		names := make([]string, 0, len(st.Packs))
		for n := range st.Packs {
			names = append(names, n)
		}
		sort.Strings(names)
		scope := "user"
		if project {
			scope = "project"
		}
		for _, n := range names {
			any = true
			inst := st.Packs[n]
			fmt.Printf("%s  (%s, %s)\n", n, scope, inst.At)
			for _, rel := range inst.Bindings {
				name := ruleName(filepath.Join(pack.InstallDir(t, n), filepath.FromSlash(rel)))
				fmt.Printf("  %-28s fired %d\n", name, fires[name])
			}
		}
	}
	if !f.project {
		if skills := portalView().Skills; len(skills) > 0 {
			any = true
			fmt.Println("from the portal (change them there)")
			for _, s := range skills {
				n := 0
				for _, b := range s.Bindings {
					n += b.Fires
				}
				fmt.Printf("  %-28s fired %d\n", s.Name, n)
			}
		}
	}
	if !any {
		fmt.Printf("no packs installed (browse with `%s search`)\n", cliName)
	}
	return 0
}

// packScopes are the install targets to show, user then project, once each: in $HOME outside a
// repo the project dir is ~/.paws itself.
func packScopes() []bool {
	if target(true).StateFile == target(false).StateFile {
		return []bool{false}
	}
	return []bool{false, true}
}

func ruleName(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return filepath.Base(path) + " (missing)"
	}
	r, err := rule.Parse(data, path)
	if err != nil {
		return filepath.Base(path) + " (invalid)"
	}
	return r.Name
}

// fireCounts counts audit records per rule name.
func fireCounts(path string) map[string]int {
	counts := map[string]int{}
	f, err := os.Open(path)
	if err != nil {
		return counts
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		var rec struct {
			Rule  string `json:"rule"`
			Event string `json:"event"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) == nil && rec.Rule != "" && rec.Event != "outcome" {
			counts[rec.Rule]++
		}
	}
	return counts
}

// Search finds catalog skills by name, description or tag on the paws backend: `paws search TEXT`.
func Search(args []string) int {
	f, err := parsePackFlags(args)
	if err == nil && len(f.args) == 0 {
		err = fmt.Errorf("give a search term")
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\nusage: unbound-paws search <text>\n", err)
		return 2
	}
	api, err := catalogAPI()
	if err == nil {
		var rows []catalogRow
		var total int
		if rows, total, err = searchCatalog(api, strings.Join(f.args, " ")); err == nil {
			printSearch(rows, total, strings.Join(f.args, " "))
			return 0
		}
	}
	fmt.Fprintf(os.Stderr, "paws: %v\n", err)
	return 1
}

func printSearch(rows []catalogRow, total int, q string) {
	if total == 0 {
		fmt.Printf("nothing matches %q\n", q)
		return
	}
	noun := "skills match"
	if total == 1 {
		noun = "skill matches"
	}
	fmt.Printf("%d %s %q\n", total, noun, q)
	for _, r := range rows {
		fmt.Printf("\n  %s\n", bold(printable(r.Name)))
		for _, line := range wrap(printable(r.Description), 76, 2) {
			fmt.Printf("  %s\n", line)
		}
		if r.Add != "" {
			fmt.Printf("  %s %s\n", dim("install:"), cyan(printable(r.Add)))
		}
	}
	if total > len(rows) {
		fmt.Printf("\n%d more. Narrow the search, or browse %s/catalog\n", total-len(rows), defaultSiteURL)
	}
}

// Index writes a catalog on disk as JSON: `paws index --catalog <dir> [-o file]`. With --portal it writes the
// document the paws backend loads: one record per skill plus every rule file, pack, digest and bundled skill.
func Index(args []string) int {
	f, err := parsePackFlags(args, "--catalog", "-o", "--portal")
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 2
	}
	var index any
	if f.portal && f.catalog != "" {
		index, err = portalDocument(f.catalog)
	} else {
		var c *catalog.Catalog
		if c, err = loadCatalog(f.catalog); err == nil {
			index = buildIndex(c)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	b, _ := json.MarshalIndent(index, "", "  ")
	b = append(b, '\n')
	if f.out == "" {
		os.Stdout.Write(b)
		return 0
	}
	if err := os.WriteFile(f.out, b, 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	return 0
}

type indexBinding struct {
	Path        string           `json:"path"`
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Event       string           `json:"event"`
	Action      string           `json:"action"`
	Skill       string           `json:"skill,omitempty"`
	Tags        []string         `json:"tags"`
	Upstream    *rule.Upstream   `json:"upstream,omitempty"`
	Provenance  *rule.Provenance `json:"provenance,omitempty"`
	Add         string           `json:"add"`
}

type indexPack struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Tags        []string          `json:"tags"`
	Bindings    []string          `json:"bindings"`
	PickOne     []catalog.PickOne `json:"pick_one,omitempty"`
	Add         string            `json:"add"`
}

// buildIndex is the catalog as JSON, each entry with the command that installs it.
func buildIndex(c *catalog.Catalog) map[string]any {
	var packs []indexPack
	for _, n := range sortedKeys(c.Packs) {
		p := c.Packs[n]
		packs = append(packs, indexPack{p.Name, p.Description, p.Tags, p.Bindings, p.PickOne, cliName + " add " + p.Name})
	}
	var bindings []indexBinding
	for _, rel := range sortedKeys(c.Bindings) {
		b := c.Bindings[rel]
		ib := indexBinding{Path: rel, Name: b.Name, Description: firstLine(b.Body), Event: b.Event, Action: b.Action.Type,
			Skill: b.Action.Skill, Tags: b.Tags, Add: cliName + " add " + strings.TrimSuffix(rel, ".md")}
		if b.Upstream.Repo != "" {
			u, pv := b.Upstream, b.Provenance
			ib.Upstream, ib.Provenance = &u, &pv
		}
		bindings = append(bindings, ib)
	}
	return map[string]any{"packs": packs, "bindings": bindings}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n\n")
	return strings.Join(strings.Fields(line), " ")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

var contentHashLine = regexp.MustCompile(`^(\s+)content_hash:.*$`)
var refLine = regexp.MustCompile(`^(\s+)ref:.*$`)

// setContentHash writes hash into the upstream: block of a binding's frontmatter, replacing an
// existing content_hash or adding one after ref. Nothing outside that block is touched.
func setContentHash(data, hash string) (string, bool) {
	lines := strings.Split(data, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return data, false
	}
	start, end := -1, len(lines)
	for i := 1; i < len(lines); i++ {
		if strings.TrimRight(lines[i], " \t\r") == "---" {
			if end == len(lines) {
				end = i
			}
			break
		}
		if strings.TrimRight(lines[i], " \t\r") == "upstream:" {
			start = i
		}
	}
	if start < 0 {
		return data, false
	}
	blockEnd := start + 1 // first line after the indented block
	for blockEnd < end && (strings.HasPrefix(lines[blockEnd], " ") || strings.HasPrefix(lines[blockEnd], "\t")) {
		blockEnd++
	}
	refAt := -1
	for i := start + 1; i < blockEnd; i++ {
		if m := contentHashLine.FindStringSubmatch(lines[i]); m != nil {
			lines[i] = m[1] + "content_hash: " + hash
			return strings.Join(lines, "\n"), true
		}
		if refLine.MatchString(lines[i]) {
			refAt = i
		}
	}
	if refAt < 0 {
		return data, false
	}
	indent := refLine.FindStringSubmatch(lines[refAt])[1]
	lines = append(lines[:refAt+1], append([]string{indent + "content_hash: " + hash}, lines[refAt+1:]...)...)
	return strings.Join(lines, "\n"), true
}

// Pin fetches every upstream skill a catalog directory references and writes its content
// hash into the binding: `paws pin [root]`. For catalog maintainers.
func Pin(args []string) int {
	root := "."
	if len(args) == 1 {
		root = args[0]
	} else if len(args) > 1 {
		fmt.Fprintln(os.Stderr, "usage: unbound-paws pin [root]")
		return 2
	}
	if st, err := os.Stat(catalog.CatalogDir(root)); err != nil || !st.IsDir() {
		fmt.Fprintf(os.Stderr, "paws: no catalog/ directory under %s\n", root)
		return 2
	}
	c, probs := catalog.Load(root)
	for _, p := range probs {
		fmt.Fprintln(os.Stderr, "paws:", p)
	}
	hashes := map[string]string{} // repo@ref:path -> hash
	// A binding the catalog couldn't load is left unpinned: that's a failure, not "already pinned".
	failed, pinned := len(probs), 0
	for _, rel := range sortedKeys(c.Bindings) {
		b := c.Bindings[rel]
		u := b.Upstream
		if u.Repo == "" {
			continue
		}
		key := u.Repo + "@" + u.Ref + ":" + u.Path
		hash, ok := hashes[key]
		if !ok {
			_, tmp, h, err := pack.FetchUpstream(context.Background(), u.Repo, u.Ref, u.Path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "paws: %s: %v\n", rel, err)
				failed++
				continue
			}
			os.RemoveAll(tmp)
			hash, hashes[key] = h, h
		}
		path := filepath.Join(catalog.CatalogDir(root), filepath.FromSlash(rel))
		data, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "paws: %v\n", err)
			failed++
			continue
		}
		out, ok := setContentHash(string(data), hash)
		if !ok {
			fmt.Fprintf(os.Stderr, "paws: %s: no upstream.ref line to pin beside\n", rel)
			failed++
			continue
		}
		if out != string(data) {
			if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
				fmt.Fprintf(os.Stderr, "paws: %v\n", err)
				failed++
				continue
			}
			fmt.Printf("pinned %s %s\n", rel, hash)
			pinned++
		}
	}
	if failed > 0 {
		return 1
	}
	if pinned == 0 {
		fmt.Println("every upstream skill is already pinned")
	}
	return 0
}
