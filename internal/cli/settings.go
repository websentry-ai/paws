package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/websentry-ai/paws/internal/codex"
	"github.com/websentry-ai/paws/internal/harness"
)

// settingsDoc keeps every top-level value as raw bytes so foreign keys survive a rewrite verbatim.
type settingsDoc map[string]json.RawMessage

func readSettings(path string) (settingsDoc, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return settingsDoc{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var doc settingsDoc
	if len(bytes.TrimSpace(data)) == 0 {
		return settingsDoc{}, nil // an empty file is an empty object, e.g. one just created by hand
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if doc == nil {
		doc = settingsDoc{}
	}
	return doc, nil
}

// writeSettings writes atomically: temp file in the same dir, then rename.
// marshalPlain is json.Marshal (or MarshalIndent, with indent) that leaves < > & as they are. Go escapes them as
// \u003c \u003e \u0026 by default, which makes the guard command unreadable in a committed settings.json. Every
// step that wraps a hook command in JSON must use it, because each json.Marshal of a RawMessage escapes it again.
func marshalPlain(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent != "" {
		enc.SetIndent("", indent)
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// userSettings reports whether path is a harness's user settings file (~/.claude/settings.json, ~/.codex/hooks.json).
func userSettings(path string) bool {
	for _, a := range adapters {
		if filepath.Clean(a.HookFile(true, "")) == filepath.Clean(path) {
			return true
		}
	}
	return false
}

// repoSettings reports whether path is a harness's settings file of the repo at root.
func repoSettings(path, root string) bool {
	for _, a := range adapters {
		if filepath.Clean(a.HookFile(false, root)) == filepath.Clean(path) {
			return true
		}
	}
	return false
}

// inside reports whether path is in the folder root, through symlinks to either.
func inside(path, root string) bool {
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	// The deepest folder of path that exists, resolved; the rest (not created yet) joined back on.
	rest := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if d, err := filepath.EvalSymlinks(dir); err == nil {
			path = filepath.Join(d, rest)
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// maxLinkHops bounds how many links danglingTarget follows, as the kernel bounds a path's links (Linux's limit).
const maxLinkHops = 40

// danglingTarget follows a chain of links from path to the file at its end that isn't there yet.
func danglingTarget(path string) (string, error) {
	for range maxLinkHops {
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}
		next, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(next) {
			next = filepath.Join(filepath.Dir(path), next)
		}
		path = next
	}
	return "", errors.New("too many links")
}

// writeSettings replaces the settings file atomically. A settings.json that is a link (to a dotfiles repo, say) stays
// a link: the file it points to is the one replaced. A file that isn't writable is left alone, with an error.
func writeSettings(path string, doc settingsDoc) error {
	// A repo's own settings file (<repo>/.claude/settings.json, <repo>/.codex/hooks.json) is checked to stay inside
	// the repo; the user's own, and one named with --settings, are written wherever they point.
	root := filepath.Dir(filepath.Dir(path))
	user := userSettings(path) || !repoSettings(path, root)
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(path)
		if errors.Is(err, os.ErrNotExist) {
			// A link to a file not there yet (a dotfiles repo not filled in): paws writes that file, at the end of
			// the chain of links.
			target, err = danglingTarget(path)
		}
		if err != nil {
			return fmt.Errorf("%s is a link paws can't follow (%v); it left it as it is", path, err)
		}
		target = filepath.Join(filepath.Dir(target), filepath.Base(target))
		if !user && !inside(target, root) {
			return fmt.Errorf("%s is a link to %s, outside the repo; paws doesn't write through a repo's link to another place, and left it as it is", path, target)
		}
		path = target
	}
	// A repo's settings file comes with the repo, and so do the links in it: the file itself, or its .claude or
	// .codex folder, may point anywhere on this laptop. paws writes it only inside the repo; the user's own settings
	// (a dotfiles link) it writes wherever they point.
	if !user && !inside(path, root) {
		return fmt.Errorf("%s is outside the repo through a link; paws doesn't write through a repo's link to another place, and left it as it is", path)
	}
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		f.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("can't write %s (%v); paws left it as it is. Make it writable and run this again, or add the paws hook yourself", path, err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := marshalPlain(doc, "  ")
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if st, err := os.Stat(path); err == nil {
		mode = st.Mode().Perm()
	}
	return writeAtomic(path, append(b, '\n'), mode)
}

// ensureHooksFor adds (or repoints, if the binary moved) a paws entry per event the harness registers; idempotent,
// other hooks untouched.
func ensureHooksFor(a harness.Adapter, doc settingsDoc, command string, guard hookGuardKind) (bool, error) {
	hooks, err := hooksBlock(doc)
	if err != nil {
		return false, err
	}
	changed := false
	for _, event := range a.Events() {
		var list []json.RawMessage
		if raw, ok := hooks[event]; ok {
			if err := json.Unmarshal(raw, &list); err != nil {
				return false, fmt.Errorf("hooks.%s: %w", event, err)
			}
		}
		entry := a.Entry(event, guard.command(command, event))
		desired, err := marshalPlain(entry, "")
		if err != nil {
			return false, err
		}
		idx := pawsEntryIndex(list)
		switch {
		case idx < 0:
			list = append(list, desired)
		case jsonEqual(list[idx], desired):
			continue
		default:
			// Repoint our hook; a hook someone else added to the same entry stays where it is.
			if rest, _ := withoutPawsHooks(list[idx]); rest == nil {
				list[idx] = desired
			} else {
				list[idx] = rest
				list = append(list, desired)
			}
		}
		changed = true
		b, err := marshalPlain(list, "")
		if err != nil {
			return false, err
		}
		hooks[event] = b
	}
	if changed {
		return true, setHooksBlock(doc, hooks)
	}
	return false, nil
}

// removeHooks strips paws entries from every event list.
func removeHooks(doc settingsDoc) (bool, error) {
	hooks, err := hooksBlock(doc)
	if err != nil {
		return false, err
	}
	changed := false
	for event, raw := range hooks {
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			continue // not an entry list; leave it alone
		}
		kept, stripped := stripPaws(list)
		if !stripped {
			continue
		}
		changed = true
		if len(kept) == 0 {
			delete(hooks, event)
			continue
		}
		b, err := marshalPlain(kept, "")
		if err != nil {
			return false, err
		}
		hooks[event] = b
	}
	if changed {
		if len(hooks) == 0 {
			delete(doc, "hooks")
			return true, nil
		}
		return true, setHooksBlock(doc, hooks)
	}
	return false, nil
}

func hooksBlock(doc settingsDoc) (map[string]json.RawMessage, error) {
	hooks := map[string]json.RawMessage{}
	if raw, ok := doc["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return nil, fmt.Errorf("hooks block: %w", err)
		}
	}
	if hooks == nil { // "hooks": null unmarshals to a nil map: no hooks yet
		hooks = map[string]json.RawMessage{}
	}
	return hooks, nil
}

func setHooksBlock(doc settingsDoc, hooks map[string]json.RawMessage) error {
	b, err := marshalPlain(hooks, "")
	if err != nil {
		return err
	}
	doc["hooks"] = b
	return nil
}

// pawsEntryIndex finds our entry in an event list, tolerating older formats so re-running init upgrades, not duplicates.
func pawsEntryIndex(list []json.RawMessage) int {
	for i, entry := range list {
		if isPawsEntry(entry) {
			return i
		}
	}
	return -1
}

func isPawsEntry(entry json.RawMessage) bool {
	var e struct {
		Hooks []struct {
			Command string `json:"command"`
		} `json:"hooks"`
	}
	if json.Unmarshal(entry, &e) != nil {
		return false
	}
	for _, h := range e.Hooks {
		if isPawsCommand(h.Command) {
			return true
		}
	}
	return false
}

// stripPaws removes paws's hooks from an event's entry list, dropping entries left empty.
func stripPaws(list []json.RawMessage) (kept []json.RawMessage, stripped bool) {
	for _, entry := range list {
		rest, had := withoutPawsHooks(entry)
		stripped = stripped || had
		if rest != nil {
			kept = append(kept, rest)
		}
	}
	return kept, stripped
}

// withoutPawsHooks returns entry minus paws's own hook objects and whether it had any; rest is
// nil when nothing else was in it. A hook a user added beside ours in the same entry survives.
func withoutPawsHooks(entry json.RawMessage) (rest json.RawMessage, had bool) {
	var e map[string]json.RawMessage
	var hooks []json.RawMessage
	if json.Unmarshal(entry, &e) != nil || json.Unmarshal(e["hooks"], &hooks) != nil {
		return entry, false
	}
	var kept []json.RawMessage
	for _, h := range hooks {
		var c struct {
			Command string `json:"command"`
		}
		if json.Unmarshal(h, &c) == nil && isPawsCommand(c.Command) {
			continue
		}
		kept = append(kept, h)
	}
	if len(kept) == len(hooks) {
		return entry, false
	}
	if len(kept) == 0 {
		return nil, true
	}
	e["hooks"], _ = marshalPlain(kept, "")
	rest, _ = marshalPlain(e, "")
	return rest, true
}

// missingMsg is what a teammate sees when a committed hook runs on a machine without paws.
const missingMsg = "paws is not installed; install it with npm i -g unbound-paws (or see https://paws.getunbound.ai)"

// guardMid is the middle of a guarded hook command. exit is 2 for PreToolUse, where Claude Code blocks the call and
// shows stderr to Claude, and 1 for the other events, where it only shows the error: exit 2 on UserPromptSubmit or
// Stop would block the prompt or the end of the turn.
func guardMid(exit string) string {
	return " >/dev/null 2>&1 || { echo '" + missingMsg + "' >&2; exit " + exit + "; }; "
}

// guardedCommand makes a project hook fail loudly where the binary is missing, instead of a vague "command not
// found". It is for sh, which Claude Code runs hooks with on macOS and Linux.
func guardedCommand(command, event string) string {
	exit := "1"
	if event == "PreToolUse" {
		exit = "2"
	}
	prog, _, _ := strings.Cut(command, " gate") // `unbound-paws gate --agent codex` runs unbound-paws too
	return "command -v " + prog + guardMid(exit) + command
}

// hookGuardKind is how a hook file's paws command is guarded.
type hookGuardKind int

const (
	unguarded hookGuardKind = iota
	// guardRepo is for a repo's hook file, which teammates run: without the binary, PreToolUse blocks the call.
	guardRepo
	// guardUser is for the user's own hook file, which every repo runs: without the binary, every event shows the
	// message and blocks nothing. Its commands for the events other than PreToolUse are the same strings as
	// guardRepo's, so Claude Code runs those once when both files name them. PreToolUse differs, so both copies run,
	// and the gate takes the call once by its tool_use_id.
	guardUser
)

func (k hookGuardKind) command(command, event string) string {
	switch k {
	case guardRepo:
		return guardedCommand(command, event)
	case guardUser:
		return guardedCommand(command, "Stop") // exit 1 on every event
	}
	return command
}

// guardOf tells how init guarded command, a PreToolUse command it wrote.
func guardOf(command string) hookGuardKind {
	switch plain := unguard(command); command {
	case plain:
		return unguarded
	case guardedCommand(plain, "PreToolUse"):
		return guardRepo
	}
	return guardUser
}

// sameHookCommand reports whether two PreToolUse commands make the harness run paws once for the other events: the
// same binary, both guarded or both plain.
func sameHookCommand(a, b string) bool {
	return unguard(a) == unguard(b) && (guardOf(a) == unguarded) == (guardOf(b) == unguarded)
}

// unguard returns the plain `<prog> gate` inside a command guardedCommand wrote, or command itself.
func unguard(command string) string {
	rest, ok := strings.CutPrefix(command, "command -v ")
	if !ok {
		return command
	}
	for _, exit := range []string{"1", "2"} {
		mid := guardMid(exit)
		if i := strings.Index(rest, mid); i >= 0 {
			if prog, plain := rest[:i], rest[i+len(mid):]; plain == prog+" gate" || strings.HasPrefix(plain, prog+" gate --agent ") {
				return plain
			}
		}
	}
	return command
}

// agentName is a harness id as `paws gate --agent` takes it.
var agentName = regexp.MustCompile(`^[a-z][a-z-]*$`)

// legacyMarker prefixed hook commands written by paws 0.3.0 and earlier; still recognised so
// init upgrades and uninstall removes those entries.
const legacyMarker = "PAWS_MANAGED=1 "

// isPawsCommand recognises exactly the commands init writes: `paws gate`, `"$HOME/<path>" gate` or a
// shellQuote'd path (for Codex on Windows, `& ` and a PowerShell-quoted path) then ` gate`, the binary named paws
// (paws.exe), or any such single path after 0.3.0's marker. Nothing that can expand or chain (`"$(x)/paws"`, `scan; paws gate`) counts.
func isPawsCommand(command string) bool {
	command = unguard(command)
	rest, marked := strings.CutPrefix(command, legacyMarker)
	if i := strings.LastIndex(rest, " gate --agent "); i >= 0 && agentName.MatchString(rest[i+len(" gate --agent "):]) {
		rest = rest[:i+len(" gate")] // a harness named after the gate: `unbound-paws gate --agent codex`
	}
	prog, ok := strings.CutSuffix(rest, " gate")
	if !ok {
		return false
	}
	if prog == cliName {
		return true
	}
	var path string
	switch {
	case strings.HasPrefix(prog, `"$HOME/`) && strings.HasSuffix(prog, `"`) && len(prog) > len(`"$HOME/"`):
		path = prog[len(`"$HOME/`) : len(prog)-1]
		if strings.ContainsAny(path, "\"$`\\") {
			return false
		}
	case strings.HasPrefix(prog, "'") && len(prog) >= 2:
		path = strings.ReplaceAll(prog[1:len(prog)-1], `'\''`, "'")
		if shellQuote(path) != prog {
			return false
		}
	case strings.HasPrefix(prog, "& '") && len(prog) >= 4: // PowerShell, as Codex runs hooks on Windows
		path = prog[3 : len(prog)-1]
		for _, q := range codex.PSQuotes {
			path = strings.ReplaceAll(path, q+q, q)
		}
		if "& "+codex.PSQuote(path) != prog {
			return false
		}
	default:
		return false
	}
	if marked {
		return true // only paws wrote the marker; before it, the copy kept its build name (paws-dev)
	}
	base := path[strings.LastIndexAny(path, `/\`)+1:]
	return base == "paws" || base == "paws.exe"
}

// hasPawsHook reports whether the settings file at path registers paws for any event.
func hasPawsHook(path string) bool {
	doc, err := readSettings(path)
	if err != nil {
		return false
	}
	hooks, err := hooksBlock(doc)
	if err != nil {
		return false
	}
	for _, raw := range hooks {
		var list []json.RawMessage
		if json.Unmarshal(raw, &list) == nil && pawsEntryIndex(list) >= 0 {
			return true
		}
	}
	return false
}

func jsonEqual(a, b json.RawMessage) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}
