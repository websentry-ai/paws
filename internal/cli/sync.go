package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/websentry-ai/paws/internal/gate"
	"github.com/websentry-ai/paws/internal/rule"
)

// ruleUpload is what `paws sync` uploads about one rule firing. command is the redacted
// Bash command only: a file path or MCP input never goes in it. No session id or rule path.
type ruleUpload struct {
	Kind          string `json:"kind"` // "rule"
	TS            string `json:"ts"`
	Seq           int    `json:"seq"` // with ts, the record's sync position (see syncCursor)
	Event         string `json:"event"`
	Skill         string `json:"skill"`
	ActionLabel   string `json:"action_label,omitempty"` // portal-managed rules only
	Matcher       string `json:"matcher,omitempty"`      // catalog and portal-managed rules only
	Command       string `json:"command,omitempty"`
	Tool          string `json:"tool,omitempty"`
	Verdict       string `json:"verdict"`
	AlreadyLoaded bool   `json:"already_loaded"`
	SatisfiedBy   string `json:"satisfied_by,omitempty"`
	Harness       string `json:"harness,omitempty"` // which harness made the call; the portal takes none as claude-code
	Model         string `json:"model,omitempty"`
}

// actionUpload is what `paws sync` uploads about one finished tool call (see gate.ToolAction).
type actionUpload struct {
	Kind    string        `json:"kind"` // "action"
	TS      string        `json:"ts"`
	Seq     int           `json:"seq"`
	Tool    string        `json:"tool"`
	Action  string        `json:"action"`
	Command string        `json:"command,omitempty"`
	File    string        `json:"file,omitempty"`
	MCP     *gate.MCPCall `json:"mcp,omitempty"`
	Harness string        `json:"harness,omitempty"`
	Model   string        `json:"model,omitempty"`
}

// outcomeUpload is what `paws sync` uploads about one graded block (see outcomes.go): the skill, the rule's action,
// the outcome, each expect check's result and what Claude ran after the block (a command, redacted).
type outcomeUpload struct {
	Kind      string          `json:"kind"` // "outcome"
	TS        string          `json:"ts"`
	Seq       int             `json:"seq"`
	BlockedAt string          `json:"blocked_at"`
	Skill     string          `json:"skill"`
	Action    string          `json:"action_id,omitempty"` // the catalog or portal action, from a managed rule's name
	Tool      string          `json:"tool,omitempty"`
	Outcome   string          `json:"outcome"`
	Checks    map[string]bool `json:"checks,omitempty"`
	// Each check's definition as the rule that graded it had it, by id: only when those are exactly what the portal
	// sent, and none on a record from an older paws.
	CheckDefs map[string]checkDef `json:"check_defs,omitempty"`
	// What Claude ran after the block (the retry, or the other route): a redacted Bash command, else the tool and
	// its file or MCP tool. Empty for a stopped block.
	RetryCommand string `json:"retry_command,omitempty"`
	Harness      string `json:"harness,omitempty"`
	Model        string `json:"model,omitempty"`
}

type syncBody struct {
	Records           []any      `json:"records"` // ruleUpload, actionUpload and outcomeUpload
	AppliedConfigHash *string    `json:"applied_config_hash"`
	Inventory         *inventory `json:"inventory"`
	// Clashes are the portal skills this laptop left out because the user has their own skill by that name. Sent
	// once paws has checked for clashes, as [] when there are none, so the portal clears one the user resolved.
	Clashes *[]clashReport `json:"clashes,omitempty"`
}

// clashReport is one portal skill left out for a clash: the skill, and the user's own copies (~ for the home folder).
type clashReport struct {
	Skill string   `json:"skill"`
	Paths []string `json:"paths"`
}

type syncResponse struct {
	Accepted   int    `json:"accepted"`
	Rejected   int    `json:"rejected"`
	ConfigHash string `json:"config_hash"`
}

// syncCursor marks the last uploaded record: its position, the ts and how many uploadable (rule, action or outcome)
// records carry that ts up to and including it (ts has one-second resolution; see syncPositions). Survives log rotation.
// Each record goes up with its own ts and count (seq): a batch sent again, because its answer never came, carries the
// same pairs, and the portal stores those records once.
type syncCursor struct {
	TS string `json:"last_ts"`
	N  int    `json:"count_at_ts"`
	// V is 2 for a position syncPositions gave. A cursor an older paws saved has none: its record's own ts, and its
	// count among the records logged in that second (see currentCursor).
	V int `json:"v,omitempty"`
}

// currentCursor is cur as a position of today, given every record the logs hold (pendingSync from the start). A
// cursor an older paws saved marks its last uploaded record by its own ts and count. It becomes the position that
// record has now, so the records it covered are not sent again. One whose record is gone from the logs stays.
func currentCursor(all []pendingRecord, cur syncCursor) syncCursor {
	if cur.V != 0 || cur.TS == "" {
		return cur
	}
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].own == cur {
			return all[i].after
		}
	}
	return cur
}

// covers reports whether the record at position p is at or before the cursor: sent already.
func (c syncCursor) covers(p syncCursor) bool { return p.TS < c.TS || p.TS == c.TS && p.N <= c.N }

// syncPositions gives each uploadable record, read in log order, its position as sync's cursor counts it. Sync and
// scan both place records with it, so scan takes as uploaded exactly the records sync sends. A record's position
// depends only on the log file that holds it, so it stays the same when the log rotates and the file before is gone.
type syncPositions struct {
	atTS    map[string]int
	last    string // the ts of the last position given
	newFile bool   // no record of the current file read yet
}

// file starts the next log file.
func (p *syncPositions) file() { p.newFile = true }

// read notes a record of any kind, with its log_start and ts. The first one of a file sets where its positions start
// (gate.PositionsFrom): the second after log_start. The hook takes log_start no earlier than the latest ts in the file
// before, nor than where that file's positions start, so past every position in it. A file from a paws that wrote no
// log_start starts 2 s past its first record's ts: the file before it ends at most 1 s past that, unless a hook took
// its ts over a second before it appended or the clock was set back. Either way the file before keeps earlier
// positions, whether it is still there or not. (A later end of a file with no log_start still carries over while
// that file is there.)
func (p *syncPositions) read(logStart, ts string) {
	if !p.newFile {
		return
	}
	p.newFile = false
	if from, ok := gate.PositionsFrom(logStart, ts); ok {
		p.last = max(p.last, from.Format(time.RFC3339))
	}
}

// next is the position of the next uploadable record, logged at ts. A hook takes its ts before it appends, so
// parallel hooks can log a second out of order: a record logged after a later one takes that one's ts.
func (p *syncPositions) next(ts string) syncCursor {
	if p.atTS == nil {
		p.atTS = map[string]int{}
	}
	ts = max(ts, p.last)
	p.last = ts
	p.atTS[ts]++
	return syncCursor{TS: ts, N: p.atTS[ts], V: 2}
}

type pendingRecord struct {
	rec   any
	after syncCursor // the cursor once this record is uploaded
	own   syncCursor // its own ts and count in that second: the cursor an older paws saved (see currentCursor)
}

const (
	maxSyncRecords = 1000
	maxSyncBytes   = 1 << 20
	dryRunShown    = 20
)

var errRevoked = errors.New("your login was revoked")

// errAccountDeleted is a revoked login whose account was deleted in the portal (403 account_deleted): this machine
// is logged out the same way, and told why.
var errAccountDeleted = fmt.Errorf("%w: the account was deleted", errRevoked)

const accountDeletedMessage = "This account was deleted. Contact support to restore it."

// loggedOutError is errRevoked for a 401 and errAccountDeleted for a 403 naming a deleted account, else nil.
func loggedOutError(status int, body []byte) error {
	switch {
	case status == http.StatusUnauthorized:
		return errRevoked
	case status == http.StatusForbidden && isAccountDeleted(body):
		return errAccountDeleted
	}
	return nil
}

func isAccountDeleted(body []byte) bool {
	var e struct {
		Error string `json:"error"`
	}
	return json.Unmarshal(body, &e) == nil && e.Error == "account_deleted"
}

// loggedOutNotice says why this machine was logged out.
func loggedOutNotice(deleted bool) string {
	if deleted {
		return accountDeletedMessage + "\npaws logged this laptop out and removed its portal rules.\n"
	}
	return fmt.Sprintf("Your login was revoked and its portal rules were removed. Run `%s login`.\n", cliName)
}

// Sync uploads new records and pulls the portal config now: `paws sync [--dry-run]`.
func Sync(args []string) int {
	if len(args) == 1 && (args[0] == "--background" || args[0] == "--background-turn") {
		// Internal: the SessionStart (--background) or Stop (--background-turn) hook's detached round. Silent and
		// throttled like a prompt hook's; a session start uploads if the last upload is a minute old.
		cwd, _ := os.Getwd()
		if args[0] == "--background" {
			syncRound(cwd, sessionStartFloor)
		} else {
			syncInHook(cwd)
		}
		return 0
	}
	dry := false
	for _, a := range args {
		if a != "--dry-run" {
			fmt.Fprintf(os.Stderr, "paws: unknown flag %q\nusage: unbound-paws sync [--dry-run]\n", a)
			return 2
		}
		dry = true
	}
	if !dry {
		recoverPortalAside()
	}
	creds, err := loadCredentials()
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	if creds == nil && !dry {
		if st := loadPortalState(); st.Revoked {
			fmt.Fprint(os.Stderr, loggedOutNotice(st.AccountDeleted))
		} else {
			fmt.Fprintf(os.Stderr, "Run `%s login` first.\n", cliName)
		}
		return 1
	}
	if gate.AuditPath() == "" {
		fmt.Fprintln(os.Stderr, "paws: no home directory for the audit log; set PAWS_HOME")
		return 1
	}
	cwd, _ := os.Getwd()
	if dry {
		return printDryRun(cwd) // stdout stays pure JSON
	}
	if creds.AccountEmail != "" {
		fmt.Printf("Account: %s\n", printable(creds.AccountEmail))
	}
	if !retryReplace(creds) {
		fmt.Fprintf(os.Stderr, "paws: the login changed while syncing; run `%s sync` again\n", cliName)
		return 1
	}
	rep, err := syncNow(creds, cwd)
	if errors.Is(err, errRevoked) {
		fmt.Fprint(os.Stderr, loggedOutNotice(errors.Is(err, errAccountDeleted)))
		return 1
	}
	printSyncReport(rep)
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	return 0
}

// syncReport is what one syncNow did, for `paws sync` and `paws login` to print.
type syncReport struct {
	Uploaded int
	Uploads  bool         // the upload step ran to the end
	Config   *applyResult // nil when the config was unchanged or never fetched
	Skills   []string     // skills the applied config turns on
}

// syncNow uploads every new record (posting once even with none, so the portal gets the
// inventory and applied hash) and then pulls the config if its hash changed. A 401 logs this
// machine out (forgetIfRevoked).
func syncNow(creds *credentials, cwd string) (syncReport, error) {
	var rep syncReport
	// One round at a time: a hook's detached round may be uploading right now. Wait for it, then read the cursor it
	// moved, so its records aren't sent twice.
	if syncRoundLock() != "" {
		unlock, ok := waitSyncRound()
		if !ok {
			return rep, errors.New("another paws sync is still running; run this again in a moment")
		}
		defer unlock()
	}
	recs, err := pendingRecords()
	if err != nil {
		return rep, err
	}
	st := loadPortalState()
	res, err := uploadRecords(creds, st.AppliedHash, cwd, recs, true)
	rep.Uploaded = res.n
	if err != nil {
		forgetIfRevoked(creds, err)
		return rep, err
	}
	rep.Uploads = true
	now := time.Now().UTC()
	st.LastUpload, st.LastCheck = now, now
	rep.Config, err = pullConfig(creds, &st, res.configHash, cwd)
	if forgetIfRevoked(creds, err) {
		return rep, err
	}
	rep.Skills = st.Skills
	if serr := whileLoggedIn(creds, func() error { return savePortalState(st) }); err == nil {
		err = serr
	}
	if rep.Config != nil && rep.Config.Hash == st.AppliedHash {
		reportApplied(creds, st.AppliedHash, cwd)
	}
	return rep, err
}

func printSyncReport(rep syncReport) {
	if rep.Uploads {
		if rep.Uploaded == 0 {
			fmt.Println("Nothing new to upload.")
		} else {
			fmt.Printf("Uploaded %d records.\n", rep.Uploaded)
		}
	}
	if rep.Config == nil {
		if rep.Uploads {
			fmt.Printf("Config: up to date, %s.\n", skillList(rep.Skills))
		}
		return
	}
	fmt.Printf("Config: %s applied.\n", skillList(rep.Config.Applied))
	for _, s := range rep.Config.Skipped {
		fmt.Printf("  skipped %s\n", printable(s))
	}
	for _, dir := range rep.Config.Kept {
		fmt.Printf("  %-12s %s\n", filepath.Base(dir), keptNote(dir))
	}
}

// skillList renders "3 skills (humanizer, tdd, git)".
func skillList(names []string) string {
	switch len(names) {
	case 0:
		return "no skills"
	case 1:
		return "1 skill (" + names[0] + ")"
	}
	return fmt.Sprintf("%d skills (%s)", len(names), strings.Join(names, ", "))
}

func syncStatePath() string {
	dir := gate.UserDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "sync-state.json")
}

func loadSyncCursor(path string) (syncCursor, error) {
	var c syncCursor
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("%s is unreadable: %v", path, err)
	}
	return c, nil
}

// pendingRecords is every rule and action record in the audit logs not uploaded yet.
func pendingRecords() ([]pendingRecord, error) {
	log := gate.AuditPath()
	if log == "" {
		return nil, errors.New("no home directory for the audit log; set PAWS_HOME")
	}
	cur, err := loadSyncCursor(syncStatePath())
	if err != nil {
		return nil, err
	}
	paths := []string{log + ".1", log}
	if cur.V == 0 && cur.TS != "" {
		cur = currentCursor(pendingSync(paths, syncCursor{}), cur)
	}
	return pendingSync(paths, cur), nil
}

// pendingSync reads the audit logs in order (rotated file first) and returns the rule and
// action records after cur. The whole log is read so already_loaded sees earlier denies.
func pendingSync(paths []string, cur syncCursor) []pendingRecord {
	var out []pendingRecord
	deniedIn := map[string]bool{} // rule|session pairs that saw a deny, as in summarize
	var pos syncPositions
	own := map[string]int{}       // records per own ts, for currentCursor
	denyAt := map[string]string{} // a deny's own ts → the ts it goes up with, for its outcome's blocked_at
	rules := sourceRules{}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		pos.file()
		rd := bufio.NewReader(f)
		for {
			line, err := rd.ReadBytes('\n')
			if len(line) == 0 && err != nil {
				break
			}
			var r auditRecord
			if json.Unmarshal(line, &r) != nil || r.TS == "" {
				continue
			}
			pos.read(r.LogStart, r.TS)
			isRule := r.Rule != "" && (r.Verdict == "allow" || r.Verdict == "deny")
			isOutcome := r.Event == "outcome" && r.Outcome != "" && r.Skill != ""
			if !isRule && !isOutcome && (r.Event != "action" || r.Action == "") {
				continue
			}
			key := r.Rule + "|" + r.Session
			already := isRule && r.Verdict == "allow" && r.SatisfiedBy == "skill-load" && !deniedIn[key]
			if isRule && r.Verdict == "deny" {
				deniedIn[key] = true
			}
			own[r.TS]++
			mine := syncCursor{TS: r.TS, N: own[r.TS]}
			after := pos.next(r.TS)
			if isRule && r.Verdict == "deny" && denyAt[r.TS] == "" {
				denyAt[r.TS] = after.TS
			}
			r.TS = after.TS // a record logged out of order, or early in its file, goes up at its position (see syncPositions)
			if at, ok := denyAt[r.BlockedAt]; isOutcome && ok {
				r.BlockedAt = at // the portal pairs an outcome with its deny by the second: give it the deny's
			}
			if cur.covers(after) {
				continue
			}
			if isOutcome {
				rec := toOutcomeUpload(r)
				rec.Seq = after.N
				out = append(out, pendingRecord{rec: rec, after: after, own: mine})
			} else if !isRule {
				rec := toActionUpload(r)
				rec.Seq = after.N
				out = append(out, pendingRecord{rec: rec, after: after, own: mine})
			} else if rec, ok := toRuleUpload(r, already, rules); ok {
				rec.Seq = after.N
				out = append(out, pendingRecord{rec: rec, after: after, own: mine})
			}
		}
		f.Close()
	}
	return out
}

// toRuleUpload keeps only the fields the portal gets. A record whose skill can't be known
// (written before the audit log carried it, rule file since removed) is dropped.
func toRuleUpload(r auditRecord, already bool, rules sourceRules) (ruleUpload, bool) {
	src := rules.get(r.Source, r.Rule)
	skill := r.Skill
	if skill == "" && src != nil {
		skill = src.Action.Skill
	}
	if skill == "" {
		return ruleUpload{}, false
	}
	rec := ruleUpload{Kind: "rule", TS: r.TS, Event: r.Event, Skill: skill, Tool: r.Tool, Verdict: r.Verdict,
		AlreadyLoaded: already, SatisfiedBy: r.SatisfiedBy, Harness: r.Harness, Model: uploadModel(r.Model)}
	if r.Tool == "Bash" {
		rec.Command = gate.RedactCommand(r.Target)
	}
	if src != nil && (fromCatalog(r.Source) || managed(r.Source)) {
		rec.Matcher = matcherText(src.Matcher)
	}
	if src != nil && managed(r.Source) {
		rec.ActionLabel = firstLine(src.Body)
	}
	return rec, true
}

// uploadModel is a model name as it may leave the machine: up to 100 printable ASCII characters, else none.
func uploadModel(m string) string {
	if len(m) > 100 {
		return ""
	}
	for _, r := range m {
		if r < 0x20 || r > 0x7e {
			return ""
		}
	}
	return m
}

// toActionUpload passes an action record through, re-checking what may leave the machine.
func toActionUpload(r auditRecord) actionUpload {
	rec := actionUpload{Kind: "action", TS: r.TS, Tool: r.Tool, Action: r.Action, File: r.File, MCP: r.MCP,
		Harness: r.Harness, Model: uploadModel(r.Model)}
	if r.Command != "" {
		rec.Command = gate.RedactCommand(r.Command)
	}
	if filepath.IsAbs(rec.File) || rec.File == ".." || strings.HasPrefix(rec.File, "../") {
		rec.File = ""
	}
	return rec
}

// toOutcomeUpload passes an outcome record through, with the trigger's action id for catalog and portal rules, so the
// portal can show which trigger the outcome belongs to.
func toOutcomeUpload(r auditRecord) outcomeUpload {
	rec := outcomeUpload{Kind: "outcome", TS: r.TS, BlockedAt: r.BlockedAt, Skill: r.Skill, Tool: r.Tool,
		Outcome: r.Outcome, Checks: r.Checks, RetryCommand: r.RetryCommand, Harness: r.Harness, Model: uploadModel(r.Model)}
	// The checks' definitions go up only when grading found them exactly as the portal sent them (see portalSent).
	// A catalog binding or portal rule the user edited in place, or their own rule, could hold their own check text:
	// of those, only pass or fail leaves the laptop.
	if r.ChecksFromPortal {
		rec.CheckDefs = r.CheckDefs
	}
	switch {
	case managed(r.Source): // a portal rule is named <skill>--<action id>
		// The skill's own name comes off the front, so a `--` inside the skill's name or the action id splits nowhere.
		name, _, _ := strings.Cut(r.Skill, "@")
		if id, ok := strings.CutPrefix(r.Rule, name+"--"); ok {
			rec.Action = id
		} else if _, id, ok := strings.Cut(r.Rule, "--"); ok {
			rec.Action = id
		}
	case fromCatalog(r.Source): // a catalog binding's name is its action id (see index_portal.go)
		rec.Action = r.Rule
	}
	return rec
}

// sourceRules parses each rule file named by the audit log once.
type sourceRules map[string]*rule.Rule

// get returns the rule at path if it still parses and still has this name.
func (s sourceRules) get(path, name string) *rule.Rule {
	r, seen := s[path]
	if !seen {
		if data, err := os.ReadFile(path); err == nil {
			r, _ = rule.Parse(data, path)
		}
		s[path] = r
	}
	if r == nil || r.Name != name {
		return nil
	}
	return r
}

// fromCatalog reports whether a rule file was installed by `paws add`: user packs live in
// $PAWS_HOME/packs, project packs in <repo>/.paws/packs.
func fromCatalog(source string) bool {
	sep := string(filepath.Separator)
	if user := gate.UserDir(); user != "" && strings.HasPrefix(source, filepath.Join(user, "packs")+sep) {
		return true
	}
	return strings.Contains(source, sep+filepath.Join(".paws", "packs")+sep)
}

// matcherText renders a matcher's set fields, e.g. "tool=Bash command_regex=\bgit\s+commit\b".
func matcherText(m rule.Matcher) string {
	var parts []string
	for _, kv := range [][2]string{{"tool", m.Tool}, {"command_regex", m.CommandRegex}, {"file_glob", m.FileGlob}, {"mcp_action", m.MCPAction}} {
		if kv[1] != "" {
			parts = append(parts, kv[0]+"="+kv[1])
		}
	}
	return strings.Join(parts, " ")
}

// batches splits records into requests of at most maxSyncRecords records and maxSyncBytes,
// base being the size of the request with no records.
func batches(recs []pendingRecord, base int) [][]pendingRecord {
	var out [][]pendingRecord
	var cur []pendingRecord
	size := base
	for _, p := range recs {
		b, _ := json.Marshal(p.rec)
		n := len(b) + 1 // the comma
		if len(cur) == maxSyncRecords || len(cur) > 0 && size+n > maxSyncBytes {
			out = append(out, cur)
			cur, size = nil, base
		}
		cur = append(cur, p)
		size += n
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

func recordsOf(batch []pendingRecord) []any {
	out := make([]any, len(batch))
	for i, p := range batch {
		out[i] = p.rec
	}
	return out
}

// newSyncBody is a request with no records yet: the applied hash (null before the first
// apply) and what is installed on this machine.
func newSyncBody(applied, cwd string) syncBody {
	b := syncBody{Records: []any{}, Inventory: inventoryFor(cwd), Clashes: clashReports(loadPortalState())}
	if applied != "" {
		b.AppliedConfigHash = &applied
	}
	return b
}

// clashReports are st's clashes for the portal, or nil before paws has checked for them.
func clashReports(st portalState) *[]clashReport {
	if !st.ClashChecked {
		return nil
	}
	out := []clashReport{}
	for _, name := range st.Clashed {
		out = append(out, clashReport{Skill: name, Paths: tildeAll(st.ClashDirs[name])})
	}
	return &out
}

// printDryRun shows the first request's body, cut to the first records, on stdout.
func printDryRun(cwd string) int {
	recs, err := pendingRecords()
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	body := newSyncBody(loadPortalState().AppliedHash, cwd)
	base, _ := json.Marshal(body)
	shown := recs
	if len(shown) > dryRunShown {
		shown = shown[:dryRunShown]
	}
	body.Records = recordsOf(shown)
	data, _ := json.MarshalIndent(body, "", "  ")
	fmt.Println(string(data))
	fmt.Fprintf(os.Stderr, "%d record(s) would be uploaded in %d request(s); showing %d. Nothing was sent.\n", len(recs), len(batches(recs, len(base))), len(shown))
	return 0
}

type uploadResult struct {
	n          int    // records the portal took
	configHash string // the portal's current config hash, from the last response
}

// uploadRecords sends recs in batches and advances the cursor after each one the portal took.
// With always set it posts once even when there is nothing new.
func uploadRecords(creds *credentials, applied, cwd string, recs []pendingRecord, always bool) (uploadResult, error) {
	var res uploadResult
	body := newSyncBody(applied, cwd)
	base, _ := json.Marshal(body)
	bs := batches(recs, len(base))
	if len(bs) == 0 && always {
		bs = [][]pendingRecord{nil}
	}
	for _, b := range bs {
		// Right before each upload, under the credentials lock: still this login (token and portal)? A round that
		// passed its check before a switch or logout stops here, and the records stay pending for the new login.
		if err := whileLoggedIn(creds, func() error { return nil }); err != nil {
			return res, err
		}
		body.Records = recordsOf(b)
		resp, err := postSync(creds, body)
		if err != nil {
			return res, err
		}
		res.configHash = resp.ConfigHash
		if len(b) == 0 {
			continue
		}
		res.n += len(b)
		// The cursor moves only while creds is still the laptop's login: an upload that finishes after a switch or a
		// logout leaves it alone and stops (see whileLoggedIn).
		if err := whileLoggedIn(creds, func() error { return writePrivate(syncStatePath(), b[len(b)-1].after) }); err != nil {
			if errors.Is(err, errLoginChanged) {
				return res, err
			}
			return res, fmt.Errorf("saving sync state: %v", err)
		}
	}
	return res, nil
}

func postSync(creds *credentials, body syncBody) (syncResponse, error) {
	var res syncResponse
	status, resp, err := postJSON(creds.API+"/paws/v1/sync", creds.Token, body)
	if err != nil {
		return res, err
	}
	if out := loggedOutError(status, resp); out != nil {
		return res, out
	}
	if status != http.StatusOK {
		return res, portalError(status, resp)
	}
	json.Unmarshal(resp, &res)
	return res, nil
}

// reportApplied tells the portal which config this machine now runs, so the website can clear
// "waiting for sync" without waiting for the next upload. Best effort.
func reportApplied(creds *credentials, applied, cwd string) {
	postSync(creds, newSyncBody(applied, cwd))
}
