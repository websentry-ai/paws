package gate

import (
	"path/filepath"
	"testing"
)

// A Bash call's action key is the first real command of its chain, with the subcommands of a known CLI, or a
// destructive SQL verb found anywhere in it.
func TestDescribeActionBash(t *testing.T) {
	for cmd, want := range map[string]string{
		"git commit -m x":                  "git commit",
		"cd repo && git push origin main":  "git push",
		"pushd x; ls -la":                  "ls",
		"FOO=1 sudo npm test":              "npm test",
		"gh pr create --fill":              "gh pr create",
		"gh --repo x pr view":              "gh",
		"git -C repo status":               "git status",
		"git -c user.name=x commit":        "git commit",
		"/usr/bin/git log --oneline":       "git log",
		"make -C build all":                "make all",
		"cat notes.txt":                    "cat",
		"kubectl --context prod get pods":  "kubectl",
		"go test ./... | tee out.txt":      "go test",
		"psql -c 'delete from users'":      "DELETE",
		"sqlite3 db 'DROP TABLE t'":        "DROP",
		"psql -c 'update users set a = 1'": "UPDATE",
		"echo 'truncate table t'":          "TRUNCATE",
		"echo TRUNCATE":                    "TRUNCATE",
		"truncate -s 0 f":                  "truncate",
		"cd /tmp":                          "bash",
		"":                                 "bash",
	} {
		a := DescribeAction(Event{Tool: "Bash", Target: cmd})
		if a.Tool != "Bash" || a.Action != want || a.Command != cmd || a.File != "" || a.MCP != nil {
			t.Errorf("DescribeAction(Bash %q) = %+v, want action %q", cmd, a, want)
		}
	}
}

// A file call's key is its top-level folder in the repo, or its name at the root; a path outside the repo is never
// kept.
func TestDescribeActionFile(t *testing.T) {
	repo := t.TempDir()
	mustMkdir(t, filepath.Join(repo, ".git"))
	sub := filepath.Join(repo, "sub")
	outside := t.TempDir()
	for _, c := range []struct {
		tool, target, cwd string
		file, action      string
	}{
		{"Edit", filepath.Join(repo, "migrations", "0001.sql"), repo, "migrations/0001.sql", "edit migrations/**"},
		{"Write", filepath.Join(repo, "a", "b", "c.go"), repo, "a/b/c.go", "edit a/**"},
		{"NotebookEdit", filepath.Join(repo, "nb.ipynb"), repo, "nb.ipynb", "edit nb.ipynb"},
		{"Read", "README.md", repo, "README.md", "read README.md"},
		{"Read", "x.go", sub, "sub/x.go", "read sub/**"},
		{"Read", filepath.Join("..", "README.md"), sub, "README.md", "read README.md"},
		{"Edit", filepath.Join(outside, "x.go"), repo, "", "edit"},
		{"Read", filepath.Join("..", "..", "x.go"), repo, "", "read"},
		{"Read", repo, repo, "", "read"},
		{"Read", "", repo, "", "read"},
		{"Read", "x.go", "", "", "read"},
	} {
		a := DescribeAction(Event{Tool: c.tool, Target: c.target, Cwd: c.cwd})
		if a.Tool != c.tool || a.File != c.file || a.Action != c.action || a.Command != "" || a.MCP != nil {
			t.Errorf("DescribeAction(%s %q in %q) = %+v, want file %q action %q", c.tool, c.target, c.cwd, a, c.file, c.action)
		}
	}
}

// An MCP call keeps the server and tool as the harness spells them, keyed by their readable names.
func TestDescribeActionMCP(t *testing.T) {
	for _, c := range []struct {
		tool, action, server, name, class string
	}{
		{"mcp__claude_ai_Gmail__create_draft", "gmail create-draft", "claude_ai_Gmail", "create_draft", "send"},
		{"mcp__plugin_slack_slack__slack_send_message", "slack send-message", "plugin_slack_slack", "slack_send_message", "send"},
		{"mcp__github__get_issue", "github get-issue", "github", "get_issue", ""},
	} {
		a := DescribeAction(Event{Tool: c.tool, Target: `{"x":1}`})
		if a.Tool != c.tool || a.Action != c.action || a.MCP == nil || *a.MCP != (MCPCall{Server: c.server, Tool: c.name, Class: c.class}) {
			t.Errorf("DescribeAction(%s) = %+v %+v, want %q", c.tool, a, a.MCP, c.action)
		}
	}
}

// A skill load is keyed "skill" however it was made, and any other tool by its name in lower case.
func TestDescribeActionOther(t *testing.T) {
	for _, c := range []struct {
		ev           Event
		tool, action string
	}{
		{Event{Tool: "Skill", SkillLoad: "tdd"}, "Skill", "skill"},
		{Event{Tool: "Read", Target: "/x/skills/tdd/SKILL.md", SkillLoad: "tdd"}, "Skill", "skill"},
		{Event{Tool: "WebFetch", Target: "https://x"}, "WebFetch", "webfetch"},
		{Event{Tool: "mcp__nameonly"}, "mcp__nameonly", "mcp__nameonly"},
	} {
		a := DescribeAction(c.ev)
		if a.Tool != c.tool || a.Action != c.action || a.File != "" || a.Command != "" || a.MCP != nil {
			t.Errorf("DescribeAction(%+v) = %+v, want %s %q", c.ev, a, c.tool, c.action)
		}
	}
}

func TestMCPParts(t *testing.T) {
	for tool, want := range map[string][2]string{
		"mcp__claude_ai_Gmail__create_draft":          {"gmail", "create-draft"},
		"mcp__plugin_slack_slack__slack_send_message": {"slack", "send-message"},
		"mcp__notion__notion-create-pages":            {"notion", "create-pages"},
		"mcp__Linear__List_Issues":                    {"linear", "list-issues"},
	} {
		if server, name, ok := MCPParts(tool); !ok || server != want[0] || name != want[1] {
			t.Errorf("MCPParts(%s) = %q %q %v, want %q", tool, server, name, ok, want)
		}
	}
	for _, tool := range []string{"Bash", "mcp__", "mcp__server", "mcp____tool", "mcp__server__"} {
		if server, name, ok := MCPParts(tool); ok {
			t.Errorf("MCPParts(%s) = %q %q, want not an MCP tool", tool, server, name)
		}
	}
}
