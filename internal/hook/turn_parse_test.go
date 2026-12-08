package hook

import (
	"encoding/json"
	"testing"
)

// hookDenied reads a tool_result's content, a bare string or a list of text blocks, and finds a call that never ran
// only at its start: a command that ran and printed the same words did run.
func TestHookDenied(t *testing.T) {
	for _, c := range []struct {
		name    string
		content string
		want    bool
	}{
		{"hook deny", `"PreToolUse:Bash hook error: paws (x): load s first"`, true},
		{"hook deny in tool_use_error", `"<tool_use_error>PreToolUse:Edit hook error: paws (x): no"`, true},
		{"hook deny as text blocks", `[{"type":"text","text":"PreToolUse:Bash hook error: "},{"type":"text","text":"paws (x): no"}]`, true},
		{"user rejected", `"The user doesn't want to proceed with this tool use. The tool use was rejected."`, true},
		{"user rejected as text blocks", `[{"type":"text","text":"The user doesn't want to proceed with this tool use."}]`, true},
		{"output quoting a deny", `"ok\nPreToolUse:Bash hook error: x"`, false},
		{"output quoting a rejection", `"echo The user doesn't want to proceed with this tool use"`, false},
		{"failed command", `"Exit code 1\nboom"`, false},
		{"empty", `""`, false},
		{"neither string nor blocks", `{"a":1}`, false},
	} {
		if got := hookDenied(json.RawMessage(c.content)); got != c.want {
			t.Errorf("%s: hookDenied(%s) = %v, want %v", c.name, c.content, got, c.want)
		}
	}
}

// mainText is the text a call writes or sends, per tool; for any other tool, the gate's target.
func TestMainText(t *testing.T) {
	for _, c := range []struct {
		tool  string
		input string
		want  string
	}{
		{"Write", `{"file_path":"a.go","content":"package a"}`, "package a"},
		{"Edit", `{"file_path":"a.go","old_string":"x","new_string":"y"}`, "y"},
		{"NotebookEdit", `{"notebook_path":"n.ipynb","new_source":"print(1)"}`, "print(1)"},
		{"MultiEdit", `{"file_path":"a.go","edits":[{"new_string":"one"},{"old_string":"no new"},"not an edit",{"new_string":"two"}]}`, "one\ntwo"},
		{"MultiEdit", `{"file_path":"a.go"}`, ""},
		{"Write", `{"file_path":"a.go","content":7}`, ""},
		{"mcp__s__send", `{"to":"x","body":{"text":"hi"},"n":3}`, "hi\nx"},
		{"Bash", `{"command":"ls"}`, "target"},
		{"Read", `{"file_path":"a.go"}`, "target"},
	} {
		var input map[string]any
		if err := json.Unmarshal([]byte(c.input), &input); err != nil {
			t.Fatal(err)
		}
		if got := mainText(c.tool, input, "target"); got != c.want {
			t.Errorf("mainText(%s, %s) = %q, want %q", c.tool, c.input, got, c.want)
		}
	}
}
