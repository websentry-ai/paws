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

// The gate's own deny check counts only an error result whose string content opens with a PreToolUse hook's deny.
func TestToolResultHookDenied(t *testing.T) {
	for _, c := range []struct {
		name string
		r    toolResult
		want bool
	}{
		{"deny", toolResult{IsError: true, Content: json.RawMessage(`"PreToolUse:Agent hook error: paws (x): no"`)}, true},
		{"not an error", toolResult{Content: json.RawMessage(`"PreToolUse:Agent hook error: paws (x): no"`)}, false},
		{"deny quoted later", toolResult{IsError: true, Content: json.RawMessage(`"boom\nPreToolUse:Agent hook error: x"`)}, false},
		{"with Error: prefix", toolResult{IsError: true, Content: json.RawMessage(`"Error: PreToolUse:Agent hook error: x"`)}, false},
		{"failed", toolResult{IsError: true, Content: json.RawMessage(`"agent crashed"`)}, false},
	} {
		if got := c.r.hookDenied(); got != c.want {
			t.Errorf("%s: hookDenied = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestIsHookDeny(t *testing.T) {
	for s, want := range map[string]bool{
		"PreToolUse:Bash hook error: paws (x): no":         true,
		"PreToolUse:mcp__s__t hook error: x":               true,
		"Error: PreToolUse:Bash hook error: x":             false,
		"PreToolUse: hook error: x":                        false,
		"PostToolUse:Bash hook error: x":                   false,
		"ran it\nPreToolUse:Bash hook error: paws (x): no": false,
	} {
		if got := IsHookDeny(s); got != want {
			t.Errorf("IsHookDeny(%q) = %v, want %v", s, got, want)
		}
	}
}
