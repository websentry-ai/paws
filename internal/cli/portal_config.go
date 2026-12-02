package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/websentry-ai/paws/internal/catalog"
	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/pack"
	"github.com/websentry-ai/paws/internal/rule"
)

// The portal config reaches the gate as plain rule files under $PAWS_HOME/portal/, which
// paws already loads with the rest of ~/.paws. Only `paws sync`, `paws login`, the async
// UserPromptSubmit and Stop hooks and the background sync a new session starts fetch it.

// portalState is $PAWS_HOME/portal/state.json.
type portalState struct {
	AppliedHash string    `json:"applied_config_hash,omitempty"`
	Skills      []string  `json:"skills,omitempty"`  // skills the applied config turns on
	LastUpload  time.Time `json:"last_upload"`       // the last upload, which also checks the config
	LastCheck   time.Time `json:"last_check"`        // the last config check, with or without an upload
	Revoked     bool      `json:"revoked,omitempty"` // the portal answered 401; login was forgotten
	// AccountDeleted: the portal said the account was deleted (403 account_deleted); Revoked is set too.
	AccountDeleted bool `json:"account_deleted,omitempty"`
	// Clashes are the last applied config's notes on skills the user already has their own of: paws synced neither the
	// skill nor its rules. A session start shows them.
	Clashes []string `json:"clashes,omitempty"`
	// Clashed are the skills the last applied config left out for a clash: once the user's copy goes, the next check
	// re-applies though the config hash hasn't changed.
	Clashed []string `json:"clashed,omitempty"`
	// ClashDirs are, for each skill in Clashed, the user's own copies that kept it out, which the next sync reports
	// to the portal so its Skills page can say why the skill doesn't run on this laptop.
	ClashDirs map[string][]string `json:"clash_dirs,omitempty"`
	// Installed are the applied skills whose files paws installs (catalog skills): a copy of the user's appearing by
	// one's name, beside paws's or in its place, re-applies the config, which leaves the skill out.
	Installed []string `json:"installed,omitempty"`
	// Agents are the agents seen running paws (globally, or in the repo a sync ran in) when a config was applied. The
	// portal's skills are global, so a user's own copy where any of them loads skills is a clash, wherever the next
	// sync runs; an agent hooked in one repo only counts from then on.
	Agents []string `json:"agents,omitempty"`
	// ClashChecked is set once a config was applied by a paws that leaves out clashing skills. A state file without
	// it re-applies once, so rules an older paws kept on for a user's own copy go.
	ClashChecked bool `json:"clash_checked,omitempty"`
	// ExpectHashes are, by rule name, a hash of each portal rule's expect checks as the last applied config wrote
	// them. An outcome sends its checks' definitions only while its rule still has these (see gradeCalls): a check
	// the user edited in a portal rule file stays on the laptop.
	ExpectHashes map[string]string `json:"expect_hashes,omitempty"`
}

// portalConfig is GET /config: the account's skills that are on.
type portalConfig struct {
	ConfigHash string        `json:"config_hash"`
	Skills     []portalSkill `json:"skills"`
}

type portalSkill struct {
	Name        string         `json:"name"`
	Kind        string         `json:"kind"`
	Version     string         `json:"version"`
	ContentHash string         `json:"content_hash"`
	Upstream    *rule.Upstream `json:"upstream"`
	Actions     []portalAction `json:"actions"`
	Status      string         `json:"status"`
}

// portalAction is one action a skill runs before, as /config and /catalog carry it.
type portalAction struct {
	ID           any    `json:"id"`
	Label        string `json:"label"`
	Event        string `json:"event"`
	Tool         string `json:"tool"`
	CommandRegex string `json:"command_regex,omitempty"`
	FileGlob     string `json:"file_glob,omitempty"`
	MCPAction    string `json:"mcp_action,omitempty"`
	// Example is a call the trigger fires on, from the catalog's reviewed cases; the website shows it.
	Example string `json:"example,omitempty"`
	// Expect is what should follow a block (rule.Expect), carried into the rule file so the laptop grades it.
	Expect portalChecks `json:"expect,omitempty"`
}

// portalChecks decodes an action's checks one by one: a check this paws can't decode (a newer shape, say) is
// dropped, so it never stops the rest of the config from applying. A check only measures; the rule still enforces.
type portalChecks []rule.Expect

func (c *portalChecks) UnmarshalJSON(data []byte) error {
	var raw []json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		*c = nil
		return nil
	}
	*c = nil
	for _, r := range raw {
		var e rule.Expect
		if json.Unmarshal(r, &e) == nil {
			*c = append(*c, e)
		}
	}
	return nil
}

// applyResult is what applying one config did.
type applyResult struct {
	Hash    string
	Applied []string // skills whose rule files are in place
	Skipped []string // "<skill>: <reason>"
	Kept    []string // a catalog skill's folders paws installed and the user edited since; left as they are
	Clashes []string // notes on catalog skills the user already has their own of, also in Skipped
	Clashed []string // the skills those notes are about
	// ClashDirs are the user's own copies behind each clash.
	ClashDirs map[string][]string
	Catalog   []string // the applied skills whose files paws installs
	Pending   bool     // a skill was left out; keep checking instead of recording the hash
	// ExpectHashes are each written rule's expectHash, by rule name.
	ExpectHashes map[string]string
}

func portalDir() string {
	dir := gate.UserDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "portal")
}

// managed reports whether a rule file is one paws wrote from the portal config. The gate
// names rule files by their resolved path, so a symlinked PAWS_HOME is compared resolved too.
func managed(source string) bool {
	dir := portalDir()
	if dir == "" {
		return false
	}
	sep := string(filepath.Separator)
	if strings.HasPrefix(source, dir+sep) {
		return true
	}
	resolved, err := filepath.EvalSymlinks(dir)
	return err == nil && strings.HasPrefix(source, resolved+sep)
}

// loadPortalState reads state.json; missing or unreadable is a fresh state (a refetch fixes it).
func loadPortalState() portalState {
	var st portalState
	if dir := portalDir(); dir != "" {
		data, _ := os.ReadFile(filepath.Join(dir, "state.json"))
		json.Unmarshal(data, &st)
	}
	return st
}

func savePortalState(st portalState) error {
	dir := portalDir()
	if dir == "" {
		return errors.New("no home directory for the portal state; set PAWS_HOME")
	}
	data, _ := json.MarshalIndent(st, "", "  ")
	return writeAtomic(filepath.Join(dir, "state.json"), append(data, '\n'), 0o600)
}

// clearPortal removes every rule file and digest the portal config wrote, state.json and scan.json.
func clearPortal() error {
	dir := portalDir()
	if dir == "" {
		return nil
	}
	if err := writeManaged(dir, nil); err != nil {
		return err
	}
	for _, name := range []string{"state.json", scanStateFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// asideMarker names the file in a set-aside portal folder that says whose rules it holds.
const asideMarker = "login.json"

// asideOwner is whose rules a set-aside portal folder holds: an account on a portal (rules belong to the account, so
// a later login to it with a new token gets them back), or Unreadable for a login paws couldn't read. A login from a
// portal that sends no account email can't be told from another account's by its account, so it is named by a hash of
// its token instead: only that same login gets the rules back (a new login's first sync fetches its own).
type asideOwner struct {
	API        string `json:"api,omitempty"`
	Account    string `json:"account,omitempty"`
	Token      string `json:"token_sha256,omitempty"` // only when Account is empty
	Unreadable bool   `json:"unreadable,omitempty"`
}

// ownerOf is the login snap holds as an asideOwner; ok is false when there is no credentials file.
func ownerOf(snap credsState) (o asideOwner, ok bool) {
	if snap.missing {
		return asideOwner{}, false
	}
	c, err := snap.login(credentialsPath())
	if err != nil || c == nil {
		return asideOwner{Unreadable: true}, true
	}
	o = asideOwner{API: strings.TrimSuffix(c.API, "/"), Account: strings.ToLower(c.AccountEmail)}
	if o.Account == "" {
		sum := sha256.Sum256([]byte(c.Token))
		o.Token = hex.EncodeToString(sum[:])
	}
	return o, true
}

// setPortalAside moves the portal folder (rules and state) of the login owner to a reserved name in PAWS_HOME, in one
// rename: the same filesystem, so the rename can't fail across mounts. The gate never loads rules under that name. The
// marker naming owner goes in first, so a set-aside folder always has one (see recoverPortalAside). "" when there is
// no portal folder.
func setPortalAside(owner asideOwner) (string, error) {
	dir := portalDir()
	if dir == "" {
		return "", nil
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if err := writePrivate(filepath.Join(dir, asideMarker), owner); err != nil {
		return "", err
	}
	aside := filepath.Join(filepath.Dir(dir), gate.PortalAsidePrefix+strconv.FormatInt(time.Now().UnixNano(), 36))
	if err := os.Rename(dir, aside); err != nil {
		os.Remove(filepath.Join(dir, asideMarker))
		return "", err
	}
	return aside, nil
}

// putPortalBack moves a set-aside folder back to the portal folder and drops its marker.
func putPortalBack(aside string) error {
	if err := os.Rename(aside, portalDir()); err != nil {
		return err
	}
	os.Remove(filepath.Join(portalDir(), asideMarker))
	return nil
}

// recoverPortalAside finishes a switch that login didn't: one killed after it set the old login's portal folder aside.
// If the folder still belongs to the laptop's login (its account on its portal: the new login was never saved, or the
// same account logged in again since), it goes back, so its rules apply again; one left by a switch that went through
// is removed. It runs at the start of the gate and of sync, and costs a stat when there is a portal folder; it works
// under the credentials lock, so a login in progress finishes first.
func recoverPortalAside() {
	if portalAsides() == nil {
		return
	}
	snap := credsSnapshot()
	withCredentials(snap, func() error { recoverPortalAsideLocked(snap); return nil })
}

// portalAsides lists the set-aside portal folders, only when there is no portal folder (the one case they're
// recovered in): nil otherwise.
func portalAsides() []string {
	dir := portalDir()
	if dir == "" {
		return nil
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	asides, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), gate.PortalAsidePrefix+"*"))
	return asides
}

// recoverPortalAsideLocked is recoverPortalAside's work, under the credentials lock, for the login in snap: the
// credentials on disk.
func recoverPortalAsideLocked(snap credsState) {
	cur, loggedIn := ownerOf(snap)
	for _, a := range portalAsides() {
		var owner asideOwner
		data, err := os.ReadFile(filepath.Join(a, asideMarker))
		mine := err == nil && json.Unmarshal(data, &owner) == nil && loggedIn && owner == cur
		if !mine {
			os.RemoveAll(a)
			continue
		}
		if _, err := os.Lstat(portalDir()); errors.Is(err, os.ErrNotExist) {
			putPortalBack(a)
		}
	}
}

// forgetIfRevoked logs this machine out when err is a 401, or a 403 for a deleted account, for the login c the
// request used: the token is dead, so the portal's rules, state and credentials go, as with `paws logout`, and
// state.json remembers why. A pending handover's older device is logged out first (best effort, quietly: this runs in
// hooks too). A login another paws command saved meanwhile is left alone. It reports whether err was a revocation.
func forgetIfRevoked(c *credentials, err error) bool {
	if !errors.Is(err, errRevoked) {
		return false
	}
	path := credentialsPath()
	snap := credsSnapshot()
	cur, _ := snap.login(path)
	if c == nil || cur == nil || cur.Token != c.Token || cur.API != c.API {
		return true // that login is gone already
	}
	logoutPendingQuietly(cur)
	withCredentials(snap, func() error {
		clearPortal()
		os.Remove(path)
		savePortalState(portalState{Revoked: true, AccountDeleted: errors.Is(err, errAccountDeleted)})
		return nil
	})
	return true
}

// writeAtomic writes through a temp file in the same directory and a rename, so a reader (a
// gate running in parallel) sees the old file or the new one, never half of one.
func writeAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-*") // no .md suffix: never loaded as a rule
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, perm)
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// pullConfig fetches and applies the config when its hash differs from the applied one. known
// is a hash the caller already has (from a /sync response); "" asks GET /config/hash. It
// returns nil when nothing changed. The applied hash is recorded only when every skill could be
// fetched, so a network failure is retried at the next check.
func pullConfig(creds *credentials, st *portalState, known, cwd string) (*applyResult, error) {
	// Every check notes the agents running paws here, so an agent hooked in this repo only counts for clashes when a
	// later check runs elsewhere, whether or not this one re-applies.
	for _, n := range hookedNames() {
		if !slices.Contains(st.Agents, n) {
			st.Agents = append(st.Agents, n)
		}
	}
	hash := known
	if hash == "" {
		var h struct {
			ConfigHash string `json:"config_hash"`
		}
		if err := portalGet(creds, "/config/hash", &h); err != nil {
			return nil, err
		}
		hash = h.ConfigHash
	}
	if hash == "" || hash == st.AppliedHash && !portalDrifted(st, cwd) {
		return nil, nil
	}
	var cfg portalConfig
	if err := portalGet(creds, "/config", &cfg); err != nil {
		return nil, err
	}
	useSkillFiles(creds.API) // the backend that sent the config holds its skills' files
	res, err := applyConfig(cfg, cwd, st.Agents, creds)
	if err == nil {
		// Only a clean apply is recorded: after a failed one (say a rule file paws couldn't remove), the state stays as
		// it was, an older paws's included, so the next check sees the same drift and retries.
		st.Skills = res.Applied
		st.Clashes, st.Clashed, st.ClashDirs, st.Installed, st.ClashChecked = res.Clashes, res.Clashed, res.ClashDirs, res.Catalog, true
		st.ExpectHashes = res.ExpectHashes
	}
	if err == nil && !res.Pending {
		st.AppliedHash = cfg.ConfigHash
	}
	return &res, err
}

// portalDrifted reports whether this laptop lost part of the applied config since it was
// applied, say by a user deleting a skill or a rule file: a skill with no rule files left, or a
// full skill (no digest) whose SKILL.md is gone. The config is then re-applied though its hash
// hasn't changed.
func portalDrifted(st *portalState, cwd string) bool {
	dir := portalDir()
	if dir == "" {
		return false
	}
	skillsDir := pack.UserTarget(gate.UserDir()).SkillsDir
	projectSkills := pack.ProjectTarget(projectRoot(cwd)).SkillsDir
	loaded := loadedSkillDirs(true, projectRoot(cwd), st.Agents)
	if !st.ClashChecked && len(st.Skills) > 0 {
		return true // applied by an older paws, which kept a skill's rules on for a user's own copy of it
	}
	if old, _ := filepath.Glob(filepath.Join(dir, "digests", "*.md")); len(old) > 0 {
		return true // applied by an older paws, whose load=rule rules put a digest in each deny
	}
	for _, name := range st.Clashed {
		if !samePaths(pack.OwnCopies(loaded, name), st.ClashDirs[name]) {
			return true // the user's copies that kept it out changed: all gone, or one more or fewer to name
		}
	}
	for _, name := range st.Installed {
		if len(pack.OwnCopies(loaded, name)) > 0 {
			return true // a copy of the user's by that name, put there since or in the folder of an agent set up since
		}
	}
	for _, name := range st.Skills {
		if rules, _ := filepath.Glob(filepath.Join(dir, name+"--*.md")); len(rules) == 0 {
			return true
		}
		if !hasSkill(name, append([]string{skillsDir, projectSkills}, harnessSkillDirs(cwd)...)...) {
			return true
		}
	}
	return false
}

func portalGet(creds *credentials, path string, v any) error {
	status, body, err := getJSON(creds.API+"/paws/v1"+path, creds.Token)
	switch {
	case err != nil:
		return err
	case loggedOutError(status, body) != nil:
		return loggedOutError(status, body)
	case status != http.StatusOK:
		return portalError(status, body)
	}
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("portal: malformed %s response", path)
	}
	return nil
}

// applyConfig makes $PAWS_HOME/portal/ hold exactly the config's rule files (for creds' login, still the laptop's: nil
// skips that check): one per skill
// and action. Skills install first, and a skill's rules
// are written only once its SKILL.md is in place (user skills, or cwd's project), so a rule is
// never live before the skill it requires can load.
func applyConfig(cfg portalConfig, cwd string, agents []string, creds *credentials) (applyResult, error) {
	res := applyResult{Hash: cfg.ConfigHash}
	dir := portalDir()
	if dir == "" {
		return res, errors.New("no home directory for portal rules; set PAWS_HOME")
	}
	stores := skillStores(true, "")
	skillsDir := stores[0]
	projectSkills := pack.ProjectTarget(projectRoot(cwd)).SkillsDir
	loaded := loadedSkillDirs(true, projectRoot(cwd), agents)
	// One skill at a time: download it (nothing written, no lock held), then install it and copy it to the other
	// harnesses under a check that creds is still the laptop's login (see whileLoggedIn), then let it go, so a big
	// config never holds every skill in memory. A login that changes partway stops before the next install; the rule
	// files are written only under the last check.
	want := map[string][]byte{} // path under dir -> content
	var errs []error
	for _, s := range cfg.Skills {
		if s.Status == "off" {
			continue
		}
		if own := pack.OwnCopies(loaded, s.Name); pawsInstalls(s) && len(own) > 0 {
			// paws would install its copy beside the user's, and its rules would gate on whichever the agent loads.
			note := clashNote(s.Name, own, "sync it", "sync again")
			res.Skipped = append(res.Skipped, s.Name+": "+note)
			res.Clashes, res.Clashed = append(res.Clashes, note), append(res.Clashed, s.Name)
			if res.ClashDirs == nil {
				res.ClashDirs = map[string][]string{}
			}
			res.ClashDirs[s.Name] = own
			// Not pending: the config is applied as the user has it. portalDrifted re-applies once their copy is gone.
			continue
		}
		var got fetchResult
		if catalog.ValidSkillName(s.Name) {
			got.f, got.outcome, got.err = fetchPortalSkill(s, skillsDir)
		}
		var files map[string][]byte
		var skip string
		var err error
		if lerr := whileLoggedIn(creds, func() error {
			files, skip, err = skillFiles(s, stores, dir, &res.Kept, got)
			return nil
		}); lerr != nil {
			return res, lerr
		}
		got = fetchResult{} // the downloaded files go now
		if err != nil {
			errs = append(errs, fmt.Errorf("skill %s: %w", s.Name, err))
		}
		if len(files) > 0 && !hasSkill(s.Name, append([]string{skillsDir, projectSkills}, harnessSkillDirs(cwd)...)...) {
			files, skip = nil, "skill not installed"
			res.Pending = true
		}
		if skip != "" {
			res.Skipped = append(res.Skipped, s.Name+": "+skip)
		}
		if len(files) == 0 {
			// Recording the hash with this skill missing would report it synced and never try it again.
			res.Pending = true
			continue
		}
		for p, data := range files {
			want[p] = data
		}
		res.Applied = append(res.Applied, s.Name)
		if pawsInstalls(s) {
			res.Catalog = append(res.Catalog, s.Name)
		}
	}
	sort.Strings(res.Applied)
	res.ExpectHashes = expectHashes(dir, want)
	if err := whileLoggedIn(creds, func() error { return writeManaged(dir, want) }); err != nil {
		if errors.Is(err, errLoginChanged) {
			return res, err
		}
		errs = append(errs, err)
	}
	return res, errors.Join(errs...)
}

// fetchResult is what fetchPortalSkill got for one skill.
type fetchResult struct {
	f       *pack.FetchedSkill
	outcome string
	err     error
}

// expectHashes parses each rule file in want as the gate will, and hashes its checks (see expectHash), by rule name.
func expectHashes(dir string, want map[string][]byte) map[string]string {
	out := map[string]string{}
	for p, data := range want {
		if r, err := rule.Parse(data, filepath.Join(dir, filepath.FromSlash(p))); err == nil {
			out[r.Name] = expectHash(r)
		}
	}
	return out
}

// skillFiles installs a skill when it comes from the catalog and returns its rule files.
// skip says why some or all of it was left out; err is a failure worth retrying. kept gets the skill's folders paws
// left as they are.
func skillFiles(s portalSkill, stores []string, dir string, kept *[]string, got fetchResult) (map[string][]byte, string, error) {
	if !catalog.ValidSkillName(s.Name) {
		return nil, "invalid skill name", nil
	}
	files := map[string][]byte{}
	skip, installErr := prepareSkill(s, stores, kept, got)
	if skip != "" {
		return nil, skip, installErr
	}
	rules, skips := actionFiles(s, dir)
	if len(rules) == 0 {
		return nil, strings.Join(append(skips, "no usable actions"), "; "), installErr
	}
	for p, data := range rules {
		files[p] = data
	}
	return files, strings.Join(skips, "; "), installErr
}

// hasSkill reports whether a skill's SKILL.md is in one of the skills directories.
// harnessSkillDirs are the folders every harness loads skills from for cwd: a custom skill the user put in Codex's
// folders only is there too.
func harnessSkillDirs(cwd string) []string {
	var dirs []string
	for _, a := range adapters {
		dirs = append(dirs, a.SkillDirs(cwd)...)
	}
	return dirs
}

func hasSkill(name string, skillsDirs ...string) bool {
	for _, d := range skillsDirs {
		if st, err := os.Stat(filepath.Join(d, name, "SKILL.md")); err == nil && st.Mode().IsRegular() {
			return true
		}
	}
	return false
}

// prepareSkill installs a full skill into the first of stores, and copies it into the rest, before its rules go
// live. A non-empty skip means its rules must not be written; an error with no skip means an older copy serves
// meanwhile. A catalog skill's folder that is the user's own or edited is left as is and added to kept.
func prepareSkill(s portalSkill, stores []string, kept *[]string, got fetchResult) (string, error) {
	skillsDir := stores[0]
	outcome, err := got.outcome, got.err
	if got.f != nil && err == nil {
		outcome, err = got.f.Install()
	}
	_, serr := os.Stat(filepath.Join(skillsDir, s.Name))
	switch {
	case outcome == pack.UpstreamMismatch && serr == nil:
		// An update that didn't check out: the installed version keeps serving, and the error
		// keeps this config from being reported as applied.
		return "", errors.New("content hash mismatch at the pinned ref; not installed; keeping the installed version")
	case outcome == pack.UpstreamMismatch:
		return "content hash mismatch at the pinned ref; not installed", nil
	case outcome == badPin:
		return "its pin is not a github.com repo at a commit with a content hash; not installed", nil
	case err == nil:
		if outcome == pack.BundledKept {
			// As with paws add, a copy the user owns or edited is not copied on as paws's.
			*kept = append(*kept, pack.KeptCopies(stores, s.Name)...)
			return "", nil
		}
		// The other harnesses that run paws read their own folders: each gets a copy.
		for _, m := range stores[1:] {
			copied, err := pack.MirrorSkill(skillsDir, m, s.Name)
			if err != nil {
				return "", fmt.Errorf("copy to %s: %w", m, err)
			}
			if !copied && outcome != "" && fileExists(filepath.Join(m, s.Name)) {
				*kept = append(*kept, filepath.Join(m, s.Name))
			}
		}
		return "", nil
	case serr != nil:
		return "not installed: " + err.Error(), err
	}
	return "", err
}

// actionFiles renders each of a skill's actions as a rule file; skips name the ones that don't parse.
func actionFiles(s portalSkill, dir string) (map[string][]byte, []string) {
	files := map[string][]byte{}
	var skips []string
	for i, a := range s.Actions {
		name := ruleFileName(s.Name, a.ID, i)
		data, err := managedRuleFile(s.Name, name, a, dir)
		if err != nil {
			skips = append(skips, fmt.Sprintf("action %q: %v", a.Label, err))
			continue
		}
		files[name+".md"] = data
	}
	return files, skips
}

// badPin: the config names an upstream skill without a github.com repo, a commit ref and a content hash.
const badPin = "bad-pin"

// pawsInstalls reports whether paws installs s's files (a catalog skill, pinned by hash): a custom skill is the user's
// own to provide.
func pawsInstalls(s portalSkill) bool {
	return s.ContentHash != "" || s.Upstream != nil && s.Upstream.Repo != ""
}

// fetchPortalSkill fetches a catalog skill from the paws backend (nothing written; see pack.FetchSkillByHash): the
// files the config's content hash names, checked against it. An upstream skill must name a github.com repo at a
// commit, where the backend got the files; a custom skill (no hash) is the user's to provide, "" with no error.
func fetchPortalSkill(s portalSkill, skillsDir string) (*pack.FetchedSkill, string, error) {
	want, source := s.ContentHash, "catalog:"+s.Name
	if u := s.Upstream; u != nil && u.Repo != "" {
		if want == "" {
			want = u.ContentHash
		}
		if want == "" || !strings.HasPrefix(u.Repo, "github.com/") || !catalog.RepoRe.MatchString(u.Repo) || !catalog.RefRe.MatchString(u.Ref) {
			return nil, badPin, nil
		}
		source = u.Repo + "@" + u.Ref
	} else if want == "" {
		return nil, "", nil
	}
	return pack.FetchSkillByHash(portalCtx, skillsDir, s.Name, source, want)
}

// ruleFileName is "<skill>--<action id>", the id cut to file-name characters; the action's
// position stands in for a missing id. An id that had to change gets a short hash of the
// original, so two ids that cut to the same text still get different files.
func ruleFileName(skill string, id any, i int) string {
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

// managedRule is the frontmatter of a portal rule file.
type managedRule struct {
	Name    string `yaml:"name"`
	Event   string `yaml:"event"`
	Matcher struct {
		Tool         string `yaml:"tool,omitempty"`
		CommandRegex string `yaml:"command_regex,omitempty"`
		FileGlob     string `yaml:"file_glob,omitempty"`
		MCPAction    string `yaml:"mcp_action,omitempty"`
	} `yaml:"matcher,omitempty"`
	Action struct {
		Type   string `yaml:"type"`
		Skill  string `yaml:"skill"`
		OnMiss string `yaml:"on_miss,omitempty"`
		Digest string `yaml:"digest,omitempty"`
	} `yaml:"action"`
	Expect []rule.Expect `yaml:"expect,omitempty"`
}

// managedRuleFile renders one action as a require-skill rule, the label as its body, and checks
// it parses as the gate will parse it.
func managedRuleFile(skill, name string, a portalAction, dir string) ([]byte, error) {
	var m managedRule
	m.Name, m.Event = name, a.Event
	if m.Event == "" {
		m.Event = "pre-tool"
	}
	m.Matcher.Tool, m.Matcher.CommandRegex, m.Matcher.FileGlob, m.Matcher.MCPAction = a.Tool, a.CommandRegex, a.FileGlob, a.MCPAction
	m.Action.Type, m.Action.Skill = rule.ActionRequireSkill, skill
	m.Expect = []rule.Expect(a.Expect)
	render := func() ([]byte, *rule.Rule, error) {
		fm, err := yaml.Marshal(m)
		if err != nil {
			return nil, nil, err
		}
		label := strings.Join(strings.Fields(a.Label), " ")
		data := []byte("---\n# Written by paws from the portal config; the next sync replaces edits.\n" + string(fm) + "---\n" + label + "\n")
		r, err := rule.Parse(data, filepath.Join(dir, name+".md"))
		return data, r, err
	}
	data, r, err := render()
	if (err != nil || r.ExpectErr != nil) && len(m.Expect) > 0 {
		// Checks this paws can't read (a newer catalog's, say) only measure: keep the ones it can, and keep enforcing.
		if m.Expect = rule.UsableExpect(m.Expect); len(m.Expect) == 0 {
			m.Expect = nil
		}
		data, r, err = render()
	}
	if err != nil {
		return nil, err
	}
	if rule.Kind(r.Event) == rule.KindTool && r.Matches("Skill", "Skill") {
		return nil, errors.New("it would gate the Skill tool, the call that loads the skill (no tool or matcher set?); not applied")
	}
	return data, nil
}

// writeManaged writes want into dir and then removes the rule files the config no longer has. It also removes
// digests/*.md, which older builds wrote for load=rule skills.
func writeManaged(dir string, want map[string][]byte) error {
	for _, p := range sortedKeys(want) {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if old, err := os.ReadFile(full); err == nil && bytes.Equal(old, want[p]) {
			continue
		}
		if err := writeAtomic(full, want[p], 0o644); err != nil {
			return err
		}
	}
	for _, pattern := range []string{"*.md", "digests/*.md"} {
		stale, _ := filepath.Glob(filepath.Join(dir, pattern))
		for _, f := range stale {
			rel, _ := filepath.Rel(dir, f)
			if _, keep := want[filepath.ToSlash(rel)]; !keep {
				if err := os.Remove(f); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// samePaths reports whether a and b hold the same paths, in any order.
func samePaths(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, p := range a {
		seen[filepath.Clean(p)]++
	}
	for _, p := range b {
		if seen[filepath.Clean(p)]--; seen[filepath.Clean(p)] < 0 {
			return false
		}
	}
	return true
}
