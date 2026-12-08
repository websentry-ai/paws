package gate

import (
	"encoding/json"
	"testing"
)

// A tool_result's content is a bare string or a list of blocks; text joins the blocks' text with newlines.
func TestBlockText(t *testing.T) {
	for _, c := range []struct {
		content string
		want    string
	}{
		{`"plain"`, "plain"},
		{`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`, "a\nb"},
		{`[{"type":"image"},{"type":"text","text":"b"}]`, "\nb"},
		{`[]`, ""},
		{`{"text":"an object"}`, ""},
		{`7`, ""},
	} {
		if got := (block{Content: json.RawMessage(c.content)}).text(); got != c.want {
			t.Errorf("text(%s) = %q, want %q", c.content, got, c.want)
		}
	}
}

// The gate's check counts only an error result for a call that never ran.
func TestToolResultNeverRan(t *testing.T) {
	for _, c := range []struct {
		name string
		r    toolResult
		want bool
	}{
		{"deny", toolResult{IsError: true, Content: json.RawMessage(`"PreToolUse:Agent hook error: paws (x): no"`)}, true},
		{"user rejected", toolResult{IsError: true, Content: json.RawMessage(`"The user doesn't want to proceed with this tool use. The tool use was rejected."`)}, true},
		{"not an error", toolResult{Content: json.RawMessage(`"PreToolUse:Agent hook error: paws (x): no"`)}, false},
		{"deny quoted later", toolResult{IsError: true, Content: json.RawMessage(`"boom\nPreToolUse:Agent hook error: x"`)}, false},
		{"with Error: prefix", toolResult{IsError: true, Content: json.RawMessage(`"Error: PreToolUse:Agent hook error: x"`)}, false},
		{"failed", toolResult{IsError: true, Content: json.RawMessage(`"agent crashed"`)}, false},
	} {
		if got := c.r.neverRan(); got != c.want {
			t.Errorf("%s: neverRan = %v, want %v", c.name, got, c.want)
		}
	}
}

// NeverRan reads a tool_result's content, a bare string or a list of text blocks, and finds a call that never ran
// only at its start: a command that ran and printed the same words did run.
func TestNeverRan(t *testing.T) {
	for _, c := range []struct {
		name    string
		content string
		want    bool
	}{
		{"hook deny", `"PreToolUse:Bash hook error: paws (x): load s first"`, true},
		{"mcp hook deny", `"PreToolUse:mcp__s__t hook error: x"`, true},
		{"hook deny in tool_use_error", `"<tool_use_error>PreToolUse:Edit hook error: paws (x): no"`, true},
		{"hook deny as text blocks", `[{"type":"text","text":"PreToolUse:Bash hook error: "},{"type":"text","text":"paws (x): no"}]`, true},
		{"user rejected", `"The user doesn't want to proceed with this tool use. The tool use was rejected."`, true},
		{"user rejected as text blocks", `[{"type":"text","text":"The user doesn't want to proceed with this tool use."}]`, true},
		{"prefix split across blocks", `[{"type":"text","text":"PreToolUse:Bash hook "},{"type":"text","text":"error: no"}]`, true},
		{"rejection split across blocks", `[{"type":"text","text":"The user doesn't want "},{"type":"text","text":"to proceed with this tool use."}]`, true},
		{"with Error: prefix", `"Error: PreToolUse:Bash hook error: x"`, false},
		{"no tool name", `"PreToolUse: hook error: x"`, false},
		{"PostToolUse", `"PostToolUse:Bash hook error: x"`, false},
		{"output quoting a deny", `"ok\nPreToolUse:Bash hook error: x"`, false},
		{"output quoting a rejection", `"echo The user doesn't want to proceed with this tool use"`, false},
		{"failed command", `"Exit code 1\nboom"`, false},
		{"empty", `""`, false},
		{"neither string nor blocks", `{"a":1}`, false},
	} {
		if got := NeverRan(json.RawMessage(c.content)); got != c.want {
			t.Errorf("%s: NeverRan(%s) = %v, want %v", c.name, c.content, got, c.want)
		}
	}
}
