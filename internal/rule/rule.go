// Package rule parses .paws/*.md frontmatter into matchable rules. Pure — no I/O.
package rule

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf16"

	"gopkg.in/yaml.v3"
)

// Rule kinds: which class of agent event a rule applies to.
const (
	KindTool    = "tool"    // a pending tool call
	KindSession = "session" // a session starting (startup, resume, clear, compact)
)

// ActionRequireSkill is the one action paws runs: the bound skill is loaded before the call goes through.
const ActionRequireSkill = "require-skill"

// removedActions and removedEvents parsed in 0.1 and earlier 0.2 builds; a rule using one is
// skipped with a message saying so, never mistaken for a typo.
var removedActions = map[string]bool{
	"block": true, "warn": true, "audit": true, "exec-script": true, "prompt-inject": true, "advise": true,
}

var removedEvents = map[string]bool{"user-prompt": true}

// Matcher decides whether a rule applies to a pending call.
type Matcher struct {
	Tool         string `yaml:"tool"`          // tool name, "A|B" list, "mcp__server__*" prefix, or omit / quoted "*" for any
	CommandRegex string `yaml:"command_regex"` // matched against the extracted command
	FileGlob     string `yaml:"file_glob"`     // matched against file_path on Read/Write/Edit
	MCPAction    string `yaml:"mcp_action"`    // send|create|update|delete, or an "A|B" list; MCP tools only
}

// on_miss values: what a require-skill deny carries when the skill isn't loaded.
const (
	OnMissLoadRequired = "load-required" // name the skill; the agent invokes it (default)
	OnMissDigest       = "digest"        // the binding's compiled digest rides in the deny
)

// MaxDigest is the largest digest, in bytes, that rides in a deny. Claude Code caps hook
// output at 10,000 characters; the deny's own wording needs the rest.
const MaxDigest = 7000

// Action is what paws does when a rule matches.
type Action struct {
	Type        string `yaml:"type"`
	Skill       string `yaml:"skill"`
	DenyMessage string `yaml:"deny_message"`
	Message     string `yaml:"message"` // session-start context in place of the default
	OnMiss      string `yaml:"on_miss"`
	Digest      string `yaml:"digest"` // path to the digest file, relative to the rule's directory
}

// Upstream pins the third-party skill a catalog binding installs. The runner never reads it.
type Upstream struct {
	Repo        string `yaml:"repo" json:"repo"`
	Path        string `yaml:"path" json:"path"`
	Ref         string `yaml:"ref" json:"ref"`
	ContentHash string `yaml:"content_hash" json:"content_hash"`
}

// Provenance is catalog metadata about an upstream skill, shown on the catalog page.
type Provenance struct {
	Stars    int    `yaml:"stars" json:"stars,omitempty"`
	Installs int    `yaml:"installs" json:"installs,omitempty"`
	License  string `yaml:"license" json:"license,omitempty"`
	LastPush string `yaml:"last_push" json:"last_push,omitempty"`
	Fetched  string `yaml:"fetched" json:"fetched,omitempty"`
	Official bool   `yaml:"official" json:"official,omitempty"` // the repo belongs to the maker of what the skill is about
}

// Rule is one .paws/*.md file: frontmatter directives + a human-readable body.
// A catalog binding is the same file with upstream/provenance/tags filled in;
// unknown keys are ignored so the two formats stay one.
type Rule struct {
	Name       string     `yaml:"name"`
	Event      string     `yaml:"event"`
	Matcher    Matcher    `yaml:"matcher"`
	Action     Action     `yaml:"action"`
	When       When       `yaml:"when"`
	Upstream   Upstream   `yaml:"upstream"`
	Provenance Provenance `yaml:"provenance"`
	Summary    string     `yaml:"summary"` // what the skill teaches, for the portal; the runner never reads it
	Tags       []string   `yaml:"tags"`
	Expect     []Expect   `yaml:"expect"` // checks of what should follow a block (see Expect); graded after the turn

	ExpectErr  error  `yaml:"-"` // why an expect check was dropped (see Parse); the rule still loads
	SourcePath string `yaml:"-"`
	// PortalCopy, on a pack binding, is the portal rule for the same skill action (gate.Collect sets it): the gate
	// uses that one instead whenever it can enforce.
	PortalCopy *Rule          `yaml:"-"`
	Body       string         `yaml:"-"` // the markdown after the frontmatter: the rule's README
	re         *regexp.Regexp `yaml:"-"`
	fileRe     *regexp.Regexp `yaml:"-"`
	fileFoldRe *regexp.Regexp `yaml:"-"` // fileRe without case, for a file system that ignores it (see matchesFile)
}

// Kind maps a paws event to its rule kind; unknown events map to "".
func Kind(e string) string {
	switch e {
	case "pre-tool", "pre-commit", "pre-push":
		return KindTool
	case "session-start":
		return KindSession
	}
	return ""
}

// Parse reads one markdown file's frontmatter into a validated Rule.
func Parse(data []byte, path string) (*Rule, error) {
	data = utf8Text(data)
	fm, err := frontmatter(data)
	if err != nil {
		return nil, err
	}
	var r Rule
	if err := yaml.Unmarshal(fm, &r); err != nil {
		// An expect block of the wrong shape only measures: load the rule without it rather than not at all.
		stripped, ok := withoutExpect(fm)
		if !ok || yaml.Unmarshal(stripped, &r) != nil {
			return nil, fmt.Errorf("bad frontmatter: %w", err)
		}
		// Keep each check that decodes on its own: one bad check only drops itself.
		r.Expect, r.ExpectErr = decodableChecks(fm), fmt.Errorf("expect: %v", err)
	}
	r.SourcePath = path
	if strings.TrimSpace(r.Name) == "" {
		// The deny, the audit log and sync key on the name, so a rule without one doesn't load.
		return nil, fmt.Errorf("missing name: add name: to the frontmatter")
	}
	r.Body = body(data)
	if removedEvents[r.Event] {
		return nil, fmt.Errorf("event %q is no longer supported (paws gates tool calls and session start)", r.Event)
	}
	if Kind(r.Event) == "" {
		return nil, fmt.Errorf("missing or unknown event %q", r.Event)
	}
	if removedActions[r.Action.Type] {
		return nil, fmt.Errorf("action %q is no longer supported (paws supports require-skill only)", r.Action.Type)
	}
	if r.Action.Type != ActionRequireSkill {
		return nil, fmt.Errorf("missing or unknown action.type %q (want require-skill)", r.Action.Type)
	}
	if r.Action.Skill == "" {
		return nil, fmt.Errorf("require-skill needs a skill")
	}
	switch r.Action.OnMiss {
	case "", OnMissLoadRequired:
	case OnMissDigest:
		if r.Action.Digest == "" {
			return nil, fmt.Errorf("on_miss: digest needs a digest file")
		}
	default:
		return nil, fmt.Errorf("unknown action.on_miss %q (want %s or %s)", r.Action.OnMiss, OnMissLoadRequired, OnMissDigest)
	}
	if r.Action.Digest != "" {
		if err := RelativeInside(r.Action.Digest); err != nil {
			return nil, fmt.Errorf("digest %w", err)
		}
	}
	if len(r.Expect) > 0 && Kind(r.Event) != KindTool {
		r.Expect, r.ExpectErr = nil, fmt.Errorf("expect needs a tool event: a session-start rule blocks no call")
	}
	// A check that doesn't compile only measures: drop it and keep enforcing; the loader reports ExpectErr.
	if err := validateExpect(r.Expect); err != nil {
		r.ExpectErr = err
		r.Expect = UsableExpect(r.Expect)
	}
	if Kind(r.Event) == KindSession {
		if r.Matcher.Tool != "" || r.Matcher.FileGlob != "" || r.Matcher.MCPAction != "" {
			return nil, fmt.Errorf("session-start has no tool call; only matcher.command_regex (against the start source) applies")
		}
	}
	if r.Matcher.MCPAction != "" {
		for _, a := range strings.Split(r.Matcher.MCPAction, "|") {
			if !mcpActions[strings.TrimSpace(a)] {
				return nil, fmt.Errorf("unknown matcher.mcp_action %q (want send, create, update or delete)", a)
			}
		}
	}
	if r.Matcher.FileGlob != "" {
		re, err := globRegexp(r.Matcher.FileGlob)
		if err != nil {
			return nil, fmt.Errorf("bad file_glob: %w", err)
		}
		r.fileRe, r.fileFoldRe = re, regexp.MustCompile("(?i)"+re.String())
	}
	for _, c := range r.When {
		if c.Kind == WhenNewFile && Kind(r.Event) != KindTool {
			return nil, fmt.Errorf("when: new-file needs a tool event")
		}
	}
	if (r.Event == "pre-commit" || r.Event == "pre-push") && !matchTool(r.Matcher.Tool, "Bash") {
		return nil, fmt.Errorf("%s rules only fire on Bash; matcher.tool %q can never match", r.Event, r.Matcher.Tool)
	}
	if r.Matcher.CommandRegex != "" {
		re, err := regexp.Compile(r.Matcher.CommandRegex)
		if err != nil {
			return nil, fmt.Errorf("bad command_regex: %w", err)
		}
		r.re = re
	}
	return &r, nil
}

// IsRuleFile reports whether a path relative to a .paws or catalog root is a rule/binding file.
// READMEs, skills (skills/**, SKILL.md) and digests (digests/**) live beside rules and are not rules.
func IsRuleFile(rel string) bool {
	if filepath.Ext(rel) != ".md" {
		return false
	}
	if base := filepath.Base(rel); base == "README.md" || base == "SKILL.md" {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(filepath.Dir(rel)), "/") {
		if seg == "skills" || seg == "digests" {
			return false
		}
	}
	return true
}

// CheckKnownFields re-decodes the frontmatter strictly: a misspelled key (comand_regex) is an error.
// Parse stays lenient so a newer rule file never breaks an older runner; catalog validation uses this.
func CheckKnownFields(data []byte) error {
	fm, err := frontmatter(utf8Text(data))
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(fm))
	dec.KnownFields(true)
	var r Rule
	if err := dec.Decode(&r); err != nil && err != io.EOF {
		return fmt.Errorf("frontmatter: %w", err)
	}
	return nil
}

// RelativeInside rejects a path that is absolute or escapes the rule's directory.
func RelativeInside(p string) error {
	clean := filepath.Clean(p)
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("must be a relative path inside the rule's directory, got %q", p)
	}
	return nil
}

// utf8Text is data as UTF-8. Windows PowerShell 5.1 writes a file as UTF-16 with a byte order mark when you use > or
// Out-File, so a rule written that way is decoded; any other data is returned as it is.
func utf8Text(data []byte) []byte {
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		order = binary.LittleEndian
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		order = binary.BigEndian
	default:
		return data
	}
	units := make([]uint16, (len(data)-2)/2)
	for i := range units {
		units[i] = order.Uint16(data[2+2*i:])
	}
	return []byte(string(utf16.Decode(units)))
}

// body returns the text after the closing frontmatter fence, trimmed.
func body(data []byte) string {
	s := bytes.TrimLeft(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), " \t\r\n")
	if !bytes.HasPrefix(s, []byte("---")) {
		return ""
	}
	i := bytes.Index(s[3:], []byte("\n---"))
	if i < 0 {
		return ""
	}
	rest := s[3+i+4:]
	if j := bytes.IndexByte(rest, '\n'); j >= 0 {
		rest = rest[j+1:]
	} else {
		rest = nil
	}
	return strings.TrimSpace(string(rest))
}

// frontmatter returns the bytes between the leading "---" fence and its close.
func frontmatter(data []byte) ([]byte, error) {
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	s := bytes.TrimLeft(data, " \t\r\n")
	if !bytes.HasPrefix(s, []byte("---")) {
		return nil, fmt.Errorf("no frontmatter fence")
	}
	s = s[3:]
	if i := bytes.Index(s, []byte("\n---")); i >= 0 {
		return s[:i], nil
	}
	return nil, fmt.Errorf("unterminated frontmatter")
}

// withoutExpect is the frontmatter with its top-level expect key removed; ok is false when it has none.
// decodableChecks is the frontmatter's expect checks that decode one by one, in order.
func decodableChecks(fm []byte) []Expect {
	var doc yaml.Node
	if yaml.Unmarshal(fm, &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	m := doc.Content[0]
	var out []Expect
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == "expect" && m.Content[i+1].Kind == yaml.SequenceNode {
			for _, item := range m.Content[i+1].Content {
				var e Expect
				if item.Decode(&e) == nil {
					out = append(out, e)
				}
			}
		}
	}
	return out
}

func withoutExpect(fm []byte) ([]byte, bool) {
	var doc yaml.Node
	if yaml.Unmarshal(fm, &doc) != nil || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, false
	}
	m := doc.Content[0]
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == "expect" {
			m.Content = append(m.Content[:i], m.Content[i+2:]...)
			out, err := yaml.Marshal(&doc)
			return out, err == nil
		}
	}
	return nil, false
}
