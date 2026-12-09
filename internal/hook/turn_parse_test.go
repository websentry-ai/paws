package hook

import (
	"encoding/json"
	"testing"
)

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
