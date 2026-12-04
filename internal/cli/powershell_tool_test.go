package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Claude Code on Windows has a PowerShell tool (CLAUDE_CODE_USE_POWERSHELL_TOOL=1). It runs commands as Bash does,
// so Bash rules, pre-commit rules and SKILL.md reads hold for it too; before, every PowerShell call went through.
func TestClaudePowerShellToolIsGatedAsBash(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-tool\nmatcher:\n  tool: Bash\n  command_regex: git push\naction:\n  type: require-skill\n  skill: deployer\n")
	writeRule(t, filepath.Join(home, "commit.md"), "name: commit\nevent: pre-commit\naction:\n  type: require-skill\n  skill: deployer\n")
	md := skillMD(t, "deployer")
	ps := func(cmd string) map[string]any { return map[string]any{"command": cmd} }
	for _, cmd := range []string{"git push origin main", "git add -A; git commit -m x"} {
		if out := gateCall(t, "PowerShell", ps(cmd), ""); !strings.Contains(out, `"deny"`) {
			t.Errorf("PowerShell %q without the skill should be denied, got %s", cmd, out)
		}
	}
	read := "cat '" + md + "'"
	if out := gateCall(t, "PowerShell", ps(read), ""); out != "{}" {
		t.Errorf("a PowerShell read of SKILL.md is never gated, got %s", out)
	}
	p := filepath.Join(t.TempDir(), "s.jsonl")
	input, _ := json.Marshal(ps(read))
	lines := []string{
		`{"type":"user","isSidechain":false,"message":{"role":"user","content":"push it"}}`,
		`{"type":"assistant","isSidechain":false,"message":{"model":"claude-sonnet-4-6","content":[{"type":"tool_use","id":"toolu_r","name":"PowerShell","input":` + string(input) + `}]}}`,
		`{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_r","is_error":false,"content":"x"}]},"toolUseResult":{"stdout":"x"}}`,
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := gateCall(t, "PowerShell", ps("git push origin main"), p); out != "{}" {
		t.Errorf("the PowerShell read of SKILL.md loaded the skill: the push should pass, got %s", out)
	}
}
