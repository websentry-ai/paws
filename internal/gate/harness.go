package gate

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/websentry-ai/paws/internal/pack"
	"github.com/websentry-ai/paws/internal/rule"
)

// Session is what the engine asks about the calling session's past. Each harness adapter answers from its own
// record of the session: Claude Code's transcript, or the ledger paws keeps for a harness without a stable one.
type Session interface {
	// SkillLoaded: the calling thread loaded skill successfully within the last window turns, with no compaction since.
	SkillLoaded(skill string, window int) bool
	// DenyDelivered: a paws deny whose reason holds marker reached the calling thread within the last window turns.
	DenyDelivered(marker string, window int) bool
	// EditedMatching: the main thread already edited or wrote a path matching glob, successfully.
	EditedMatching(glob *regexp.Regexp) bool
	// AgentsSinceUserTurn counts the subagents the main thread started since the last prompt the user typed.
	AgentsSinceUserTurn() int
	// Model is the model the calling thread runs on, "" when unknown.
	Model() string
}

// Harness is what the engine needs from the harness a call came from, beyond the call itself: where its skills live,
// and how to tell its agent to load one.
type Harness interface {
	// SkillDirs are the folders this harness loads skills from for cwd: the user's, then the project's.
	SkillDirs(cwd string) []string
	// LoadSkills ends a require-skill deny: how to load skills (each with the SKILL.md paws found, or ""), then retry
	// the call, named by noun ("command", "edit", "tool call").
	LoadSkills(skills []Skill, noun string) string
	// LoadAtStart ends the session-start context of a rule that needs skill.
	LoadAtStart(skill Skill) string
}

// Skill is a skill a deny or a session-start context names, and its SKILL.md in the harness's skill folders ("" if
// none is there: a plugin's skill, say).
type Skill struct {
	Name string
	File string
}

// TranscriptLog is the Session read from Claude Code's session log at transcript, and own, a subagent's own log when
// the call comes from one ("" for the main thread). cwd is the session's working directory: a relative SKILL.md read
// in a record that names no cwd (a request blob) is taken from it.
func TranscriptLog(transcript, own, cwd string) Session {
	return transcriptLog{transcript: transcript, own: own, cwd: cwd}
}

type transcriptLog struct{ transcript, own, cwd string }

// ownLog is the log of the thread making the call: where its own skill loads and the denies it was shown are.
// Session-wide conditions (agent-count, edits) read the transcript.
func (t transcriptLog) ownLog() string {
	if t.own != "" {
		return t.own
	}
	return t.transcript
}

func (t transcriptLog) SkillLoaded(skill string, window int) bool {
	return skillLoaded(t.ownLog(), skill, window, t.cwd)
}

func (t transcriptLog) DenyDelivered(marker string, window int) bool {
	return DenyDelivered(t.ownLog(), marker, window)
}

func (t transcriptLog) EditedMatching(glob *regexp.Regexp) bool {
	return editedMatching(t.transcript, glob)
}
func (t transcriptLog) AgentsSinceUserTurn() int { return agentsSinceUserTurn(t.transcript) }
func (t transcriptLog) Model() string            { return transcriptModel(t.ownLog()) }

// SkillTool is the canonical harness: skills in Claude Code's folders, loaded with the Skill tool. An Event with no
// Harness uses it.
var SkillTool Harness = skillTool{}

type skillTool struct{}

func (skillTool) SkillDirs(cwd string) []string {
	return []string{pack.UserTarget(UserDir()).SkillsDir, pack.ProjectTarget(repoRoot(cwd)).SkillsDir}
}

func (skillTool) LoadSkills(skills []Skill, noun string) string { return LoadOrRead(skills, noun) }

// LoadOrRead is every harness's instruction to load skills and retry a call: "Load or read it (<file>), then run the
// command again." Claude Code loads a skill with its Skill tool or by reading its SKILL.md; Codex, which has no Skill
// tool, reads it. One sentence serves both, and names the file for a skill the Skill tool can't find.
func LoadOrRead(skills []Skill, noun string) string {
	return fmt.Sprintf("Load or read %s (%s), then %s again.", ItOrThem(skills), skillFiles(skills), Retry(noun))
}

// LoadOrReadAtStart ends the session-start context of a rule that needs s: "Load or read it (<file>) before you start
// work."
func LoadOrReadAtStart(s Skill) string {
	return fmt.Sprintf("Load or read it (%s) before you start work.", skillFiles([]Skill{s}))
}

// skillFiles lists each skill's SKILL.md: "a, b and c". A skill paws found nowhere is "the <name> skill's SKILL.md".
func skillFiles(skills []Skill) string {
	files := make([]string, len(skills))
	for i, s := range skills {
		files[i] = s.File
		if s.File == "" {
			files[i] = fmt.Sprintf("the %s skill's SKILL.md", s.Name)
		}
	}
	if len(files) == 1 {
		return files[0]
	}
	return strings.Join(files[:len(files)-1], ", ") + " and " + files[len(files)-1]
}

// ItOrThem is "it" for one skill and "them" for several.
func ItOrThem(skills []Skill) string {
	if len(skills) > 1 {
		return "them"
	}
	return "it"
}

// Retry is the second half of a deny's instruction: "run the command", or "make the edit" / "make the tool call".
func Retry(noun string) string {
	if noun == "command" {
		return "run the command"
	}
	return "make the " + noun
}

func (skillTool) LoadAtStart(s Skill) string { return LoadOrReadAtStart(s) }

// session is the Session the event's harness supplied, else Claude Code's transcript (events built without an
// adapter: tests, a hand-made event).
func (ev Event) session() Session {
	if ev.Log != nil {
		return ev.Log
	}
	return TranscriptLog(ev.Transcript, ev.Own, ev.Cwd)
}

func (ev Event) harness() Harness {
	if ev.Harness != nil {
		return ev.Harness
	}
	return SkillTool
}

// skillFile is skill's SKILL.md in the event's harness's skill folders, or "".
func (ev Event) skillFile(skill string) string {
	return SkillFileIn(ev.harness().SkillDirs(ev.Cwd), skill)
}

// SkillFileIn is skill's SKILL.md in the first of dirs that has one, as the harness resolves the name; "" if none.
func SkillFileIn(dirs []string, skill string) string {
	for _, dir := range dirs {
		p := filepath.Join(dir, skill, "SKILL.md")
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// OfResolved keeps the reads of the SKILL.md the harness resolves skill to (dirs in its order): a read of another
// skill by the same name loaded other instructions. When nothing resolves, every read stays.
func OfResolved(reads []FileRead, dirs []string, skill string) []FileRead {
	want := SkillFileIn(dirs, skill)
	if want == "" {
		return reads
	}
	ws, _ := os.Stat(want)
	var out []FileRead
	for _, r := range reads {
		if rs, err := os.Stat(r.File); filepath.Clean(r.File) == want || err == nil && ws != nil && os.SameFile(ws, rs) {
			out = append(out, r)
		}
	}
	return out
}

// SkillRoots are where a SKILL.md read counts as a skill load, for cwd: dirs are skills folders (the file is
// <dir>/<skill>/SKILL.md), trees are folders where any skills/<skill>/SKILL.md below counts (Claude Code's plugins).
// The CLI sets it from every harness it knows; the default is Claude Code's folders.
var SkillRoots = func(cwd string) (dirs, trees []string) {
	dirs = SkillTool.SkillDirs(cwd)
	return dirs, []string{filepath.Join(filepath.Dir(dirs[0]), "plugins")}
}

// ToolName is the name rules see for a harness's tool: Claude Code's PowerShell tool (on Windows) runs a command as
// Bash does, so it is Bash, as Codex's shell already is when it runs PowerShell there. Its lines are not Bash, so a
// SKILL.md read is still told by the tool's own name: a PowerShell call loads no skill (the Skill and Read tools do).
func ToolName(name string) string {
	if name == "PowerShell" {
		return "Bash"
	}
	return name
}

// PastSkillRead names the skill a call already made loaded by reading its SKILL.md: the Read tool on
// <dir>/skills/<skill>/SKILL.md, or a Bash line that does nothing but print that file (see rule.PlainReads). The file
// must sit under one of the SkillRoots, so a SKILL.md the agent wrote somewhere else loads nothing; it may be gone
// since, and the read still put the skill in the agent's context. A relative path is taken from cwd, or from the
// hook's own working directory (the session's) when the record names none. "" for any other call. Such a read is
// never gated, whatever part of the file it prints; the skill counts as loaded once successful reads cover the whole
// file (Covered).
func PastSkillRead(tool, target, cwd string) string {
	r, _ := ReadOf(tool, target, nil, cwd, false)
	return r.Skill
}

// FileRead is a read of a skill's SKILL.md: the skill, the file, the lines the read printed, and when (zero if
// unknown).
type FileRead struct {
	Skill string
	File  string
	Lines rule.Lines
	At    time.Time
	// Cut is set when the harness showed the agent only the first Shown lines of the read's output (too long).
	Cut   bool
	Shown int
	// Of is how many files the call read (cat a/SKILL.md b/SKILL.md is 2): a cut output of several files can't say
	// which lines of which file the agent saw, so it covers none.
	Of int
}

// cutMark is how a harness marks output it shortened before the agent saw it, on a line of its own: Codex's
// "…N tokens truncated…", Claude Code's "... [N lines truncated] ...". A skill's text that merely mentions one in a
// sentence isn't a cut.
var cutMark = regexp.MustCompile(`(?m)^[ \t]*(?:…|\.\.\.)?[ \t]*\[?\d+ (?:tokens|lines|chars|characters|bytes) truncated\]?[ \t]*(?:…|\.\.\.)?[ \t]*$`)

// ShownLines reports whether a read's output reached the agent cut short, and how many whole lines from its start
// did. Claude Code puts a <persisted-output> note with a 2KB preview in place of a long output; Codex cuts out the
// middle and marks it.
func ShownLines(output string) (cut bool, shown int) {
	if rest, ok := strings.CutPrefix(output, "<persisted-output>"); ok {
		_, preview, _ := strings.Cut(rest, "Preview (first ")
		_, preview, _ = strings.Cut(preview, "\n")
		return true, strings.Count(preview, "\n") // a line the preview cuts in two doesn't count
	}
	if loc := cutMark.FindStringIndex(output); loc != nil {
		return true, strings.Count(output[:loc[0]], "\n")
	}
	return false, 0
}

// readLimit is how many lines Claude Code's Read prints when the call sets no limit.
const readLimit = 2000

// ReadOf is the SKILL.md read a call makes (see PastSkillRead), with the lines it prints: a Read's offset and limit from
// input, a Bash reader's range. With exists false the file may be gone since. A read of several SKILL.md files is
// its first; ReadsOf has them all.
func ReadOf(tool, target string, input map[string]any, cwd string, exists bool) (FileRead, bool) {
	rs := ReadsOf(tool, target, input, cwd, exists)
	if len(rs) == 0 {
		return FileRead{}, false
	}
	return rs[0], true
}

// ReadsOf is every SKILL.md read a call makes: the Read tool's file, or each file a plain Bash read prints (cat
// a/SKILL.md b/SKILL.md). A read of several files is a skill read only when every one is a skill's SKILL.md.
func ReadsOf(tool, target string, input map[string]any, cwd string, exists bool) []FileRead {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	var files []string
	var lines rule.Lines
	switch tool {
	case "Read":
		// Without a limit, a Read prints readLimit lines: Claude Code cuts a longer file there.
		offset, _ := input["offset"].(float64)
		limit, _ := input["limit"].(float64)
		if limit <= 0 {
			limit = readLimit
		}
		lines = rule.Lines{From: max(int(offset), 1)}
		lines.To = lines.From + int(limit) - 1
		files = []string{target}
	case "Bash":
		files, lines, _ = rule.PlainReads(target)
		if reads := readsOfFiles(files, lines, cwd, exists); reads != nil {
			return reads
		}
		// Codex runs commands in PowerShell on Windows: Get-Content prints a file, and C:\Users\... keeps its backslashes.
		files, lines, _ = rule.PowerShellReads(target)
	}
	return readsOfFiles(files, lines, cwd, exists)
}

// readsOfFiles is a read of each of files when every one is a skill's SKILL.md (see skillFile), else nil.
func readsOfFiles(files []string, lines rule.Lines, cwd string, exists bool) []FileRead {
	var reads []FileRead
	for _, p := range files {
		r, ok := skillFile(p, lines, cwd, exists)
		if !ok {
			return nil
		}
		r.Of = len(files)
		reads = append(reads, r)
	}
	return reads
}

// SkillLoadOf names the skills a call reads the SKILL.md of, and whether the call alone prints each file whole.
func SkillLoadOf(tool, target string, input map[string]any, cwd string) (skills []string, whole bool) {
	reads := ReadsOf(tool, target, input, cwd, true)
	whole = len(reads) > 0
	for _, r := range reads {
		skills = append(skills, r.Skill)
		whole = whole && Covered([]FileRead{r})
	}
	return skills, whole
}

// skillFile is a read of p when p is a skill's SKILL.md under one of the SkillRoots (and, with exists, still there).
func skillFile(p string, lines rule.Lines, cwd string, exists bool) (FileRead, bool) {
	if p == "" {
		return FileRead{}, false
	}
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		home, err := os.UserHomeDir()
		if err != nil {
			return FileRead{}, false
		}
		p = filepath.Join(home, rest)
	}
	if !filepath.IsAbs(p) && cwd != "" {
		p = filepath.Join(cwd, p)
	}
	p = filepath.Clean(p)
	dir := filepath.Dir(p)
	skill := filepath.Base(dir)
	if filepath.Base(p) != "SKILL.md" || filepath.Base(filepath.Dir(dir)) != "skills" || skill == "skills" ||
		strings.ContainsAny(skill, "*?[") { // skills/*/SKILL.md is many files, no one skill

		return FileRead{}, false
	}
	if exists {
		if st, err := os.Stat(p); err != nil || !st.Mode().IsRegular() {
			return FileRead{}, false
		}
	}
	if !underSkillRoot(filepath.Dir(dir), cwd) {
		return FileRead{}, false
	}
	return FileRead{Skill: skill, File: p, Lines: lines}, true
}

// Covered reports whether successful reads together printed every line of one SKILL.md, in any order: 1,240p then
// 241,480p of a 300-line file covers it, 1,240p alone doesn't. A read made before the file last changed printed an
// older version, so it doesn't count; nor does a read of a file deleted since, as for an edit.
func Covered(reads []FileRead) bool {
	byFile := map[string][]rule.Lines{}
	for _, r := range reads {
		if r.Cut { // only the first lines of the output reached the agent
			if r.Of > 1 {
				continue
			}
			if r.Lines.From < 0 { // tail -n N: its output starts N lines from the end
				n, ok := lineCount(r.File)
				if !ok {
					continue
				}
				r.Lines.From = max(n+r.Lines.From+1, 1)
			}
			if r.Shown < 1 {
				continue
			}
			r.Lines.To = r.Lines.From + r.Shown - 1
		}
		if st, err := os.Stat(r.File); err == nil && !r.At.IsZero() && r.At.Before(st.ModTime()) {
			continue // both times come from this machine's clock
		}
		byFile[r.File] = append(byFile[r.File], r.Lines)
	}
	for file, ranges := range byFile {
		if n, ok := lineCount(file); covers(ranges, n, ok) {
			return true
		}
	}
	return false
}

// covers reports whether ranges hold lines 1 through n. With n unknown (the file is gone) nothing does: the skill
// was deleted after the read, which counts no more than one edited after it.
func covers(ranges []rule.Lines, n int, known bool) bool {
	if !known {
		return false
	}
	type span struct{ from, to int }
	var spans []span
	for _, l := range ranges {
		from, to := l.From, l.To
		if from < 0 {
			from = max(n+from+1, 1) // the last -From lines
		}
		if to == 0 || to > n {
			to = n
		}
		spans = append(spans, span{from, to})
	}
	slices.SortFunc(spans, func(a, b span) int { return a.from - b.from })
	next := 1 // the first line not yet printed
	for _, sp := range spans {
		if sp.from > next {
			break
		}
		next = max(next, sp.to+1)
	}
	return next > n
}

// lineCount is how many lines the file at p has; ok is false when it can't be read.
func lineCount(p string) (int, bool) {
	data, err := os.ReadFile(p)
	if err != nil {
		return 0, false
	}
	n := bytes.Count(data, []byte("\n"))
	if len(data) > 0 && data[len(data)-1] != '\n' {
		n++
	}
	return n, true
}

// underSkillRoot reports whether skills, the folder holding a skill's folder, is one of the SkillRoots dirs or lies
// under one of its trees, as written or with symlinks resolved.
func underSkillRoot(skills, cwd string) bool {
	dirs, trees := SkillRoots(cwd)
	for _, p := range forms(skills) {
		for _, d := range dirs {
			for _, r := range forms(d) {
				if p == r {
					return true
				}
			}
		}
		for _, t := range trees {
			for _, r := range forms(t) {
				if strings.HasPrefix(p, r+string(filepath.Separator)) {
					return true
				}
			}
		}
	}
	return false
}

// forms is p cleaned, and with its symlinks resolved when that differs (macOS's /var is /private/var).
func forms(p string) []string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil && r != p {
		return []string{p, r}
	}
	return []string{p}
}
