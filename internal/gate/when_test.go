package gate

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/websentry-ai/paws/internal/rule"
)

// repoWith is a git repo holding files (path to content).
func repoWith(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, ".git"))
	for p, body := range files {
		mustWrite(t, filepath.Join(root, p), body)
	}
	return root
}

func TestHasDependency(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		pkg   string
		want  bool
	}{
		{"package.json dep", map[string]string{"package.json": `{"dependencies":{"stripe":"^14"}}`}, "stripe", true},
		{"package.json devDep scoped", map[string]string{"package.json": `{"devDependencies":{"@supabase/supabase-js":"2"}}`}, "@supabase/supabase-js", true},
		{"package.json absent", map[string]string{"package.json": `{"dependencies":{"stripe-mock":"1"}}`}, "stripe", false},
		{"go.mod full path", map[string]string{"go.mod": "module x\n\nrequire (\n\tgithub.com/stripe/stripe-go/v76 v76.0.0\n)\n"}, "github.com/stripe/stripe-go/v76", true},
		{"go.mod single require", map[string]string{"go.mod": "module x\nrequire gopkg.in/yaml.v3 v3.0.1\n"}, "gopkg.in/yaml.v3", true},
		{"go.mod own module ignored", map[string]string{"go.mod": "module github.com/me/stripe\n"}, "stripe", false},
		{"go.mod major suffix", map[string]string{"go.mod": "module x\nrequire (\n\tgithub.com/stripe/stripe-go/v76 v76.0.0\n)\n"}, "stripe-go", true},
		{"go.mod indirect", map[string]string{"go.mod": "module x\nrequire (\n\tgithub.com/foo/bar v1.0.0 // indirect\n)\n"}, "bar", false},
		{"go.mod replace", map[string]string{"go.mod": "module x\nreplace (\n\tgithub.com/foo/bar => ../bar\n)\n"}, "bar", false},
		{"Cargo key", map[string]string{"Cargo.toml": "[package]\nname = \"x\"\n\n[dependencies]\nserde = \"1\"\n"}, "serde", true},
		{"Cargo dotted table", map[string]string{"Cargo.toml": "[dependencies.tokio]\nversion = \"1\"\n"}, "tokio", true},
		{"Cargo package name not a dep", map[string]string{"Cargo.toml": "[package]\nname = \"serde\"\n"}, "serde", false},
		{"Cargo field names", map[string]string{"Cargo.toml": "[dependencies.tokio]\nversion = \"1\"\nfeatures = [\"full\"]\n"}, "version", false},
		{"Cargo rename", map[string]string{"Cargo.toml": "[dependencies]\nsj = { package = \"serde_json\", version = \"1\" }\n"}, "serde_json", true},
		{"Cargo dev and target", map[string]string{"Cargo.toml": "[dev-dependencies]\ncriterion = \"0.5\"\n[target.'cfg(unix)'.dependencies]\nnix = \"0.29\"\n"}, "nix", true},
		{"pyproject list", map[string]string{"pyproject.toml": "[project]\ndependencies = [\n  \"Django>=4\",\n  \"requests\",\n]\n"}, "django", true},
		{"pyproject one-line list", map[string]string{"pyproject.toml": "[project]\ndependencies = [\"httpx>=0.27\", \"pydantic\"]\n"}, "httpx", true},
		{"pyproject extras", map[string]string{"pyproject.toml": "[project]\ndependencies = [\"requests[socks]>=2\"]\n"}, "requests", true},
		{"pyproject optional", map[string]string{"pyproject.toml": "[project.optional-dependencies]\ndev = [\"pytest\", \"ruff\"]\n"}, "pytest", true},
		{"pyproject dependency-groups", map[string]string{"pyproject.toml": "[dependency-groups]\ntest = [\"pytest\", {include-group = \"lint\"}]\n"}, "pytest", true},
		{"pyproject keywords", map[string]string{"pyproject.toml": "[project]\nname = \"x\"\nkeywords = [\"stripe\"]\n"}, "stripe", false},
		{"pyproject tool config", map[string]string{"pyproject.toml": "[tool.isort]\nknown_third_party = [\"stripe\"]\n"}, "stripe", false},
		{"pyproject own name", map[string]string{"pyproject.toml": "[project]\nname = \"stripe\"\n"}, "stripe", false},
		{"poetry table", map[string]string{"pyproject.toml": "[tool.poetry.dependencies]\nsupabase_py = \"^2\"\n"}, "supabase-py", true},
		{"requirements", map[string]string{"requirements.txt": "# deps\nstripe==8.0\n"}, "stripe", true},
		{"requirements include line", map[string]string{"requirements.txt": "-r stripe.txt\n"}, "stripe", false},
		{"no manifests", map[string]string{}, "stripe", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := hasDependency(repoWith(t, c.files), c.pkg); got != c.want {
				t.Errorf("hasDependency(%q) = %v, want %v", c.pkg, got, c.want)
			}
		})
	}
}

func TestWhenRepoConditionsResolveFromCwd(t *testing.T) {
	root := repoWith(t, map[string]string{"package.json": `{"dependencies":{"next":"14"}}`, "next.config.js": "", "src/app/page.tsx": ""})
	sub := filepath.Join(root, "src", "app")
	r := mustRule(t, "---\nname: n\nevent: pre-tool\nwhen:\n  - dependency:next\n  - repo-marker:next.config.js\naction:\n  type: require-skill\n  skill: s\n---\n")
	ev := Event{Kind: rule.KindTool, Tool: "Bash", Target: "ls", Cwd: sub}
	if !Applies(r, ev) {
		t.Error("both repo conditions hold from a subdirectory")
	}
	ev.Cwd = t.TempDir()
	if Applies(r, ev) {
		t.Error("conditions must fail outside that repo")
	}
}

func TestWhenNewFile(t *testing.T) {
	root := repoWith(t, map[string]string{"exists.go": "package x"})
	r := mustRule(t, "---\nname: n\nevent: pre-tool\nmatcher:\n  tool: Write\nwhen: new-file\naction:\n  type: require-skill\n  skill: s\n---\n")
	if !Applies(r, Event{Kind: rule.KindTool, Tool: "Write", Target: filepath.Join(root, "new.go"), Cwd: root}) {
		t.Error("a missing target is a new file")
	}
	if Applies(r, Event{Kind: rule.KindTool, Tool: "Write", Target: filepath.Join(root, "exists.go"), Cwd: root}) {
		t.Error("an existing target is not a new file")
	}
	if !Applies(r, Event{Kind: rule.KindTool, Tool: "Write", Target: "rel/new.go", Cwd: root}) {
		t.Error("a relative target resolves against cwd")
	}
}

const (
	lnEditTest  = `{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"/r/src/a_test.go","old_string":"a","new_string":"b"}}]}}`
	lnEditOK    = `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}}`
	lnEditFail  = `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"denied","is_error":true}]}}`
	lnEditSide  = `{"type":"assistant","isSidechain":true,"message":{"role":"assistant","content":[{"type":"tool_use","id":"t2","name":"Write","input":{"file_path":"/r/src/b_test.go"}}]}}`
	lnAgent     = `{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"a1","name":"Agent","input":{"prompt":"x"}},{"type":"tool_use","id":"a2","name":"Task","input":{"prompt":"y"}}]}}`
	lnUserTyped = `{"type":"user","isSidechain":false,"message":{"role":"user","content":"do the thing"}}`
	lnUserBlock = `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"text","text":"do it"}]}}`
	lnToolRes   = `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a1","content":"done"}]}}`
)

func TestWhenNoEditMatching(t *testing.T) {
	r := mustRule(t, "---\nname: tdd\nevent: pre-tool\nmatcher:\n  file_glob: \"src/**\"\nwhen: no-edit-matching:**/*_test.go\naction:\n  type: require-skill\n  skill: s\n---\n")
	ev := Event{Kind: rule.KindTool, Tool: "Edit", Target: "/r/src/a.go"}
	ev.Transcript = write(t, lnAssistant)
	if !Applies(r, ev) {
		t.Error("no test edited yet: the rule applies")
	}
	ev.Transcript = write(t, lnEditTest, lnEditOK, lnAssistant)
	if Applies(r, ev) {
		t.Error("a test file was edited: the rule must not apply")
	}
	ev.Transcript = write(t, lnEditTest, lnEditFail, lnAssistant)
	if !Applies(r, ev) {
		t.Error("a denied or failed test edit does not count")
	}
	ev.Transcript = write(t, lnEditSide, lnAssistant)
	if !Applies(r, ev) {
		t.Error("subagent edits do not count")
	}
}

// A test edited through a Windows path counts for no-edit-matching like the same path with forward slashes.
func TestWhenNoEditMatchingWindowsPath(t *testing.T) {
	r := mustRule(t, "---\nname: tdd\nevent: pre-tool\nmatcher:\n  file_glob: \"src/**\"\nwhen: no-edit-matching:tests/**\naction:\n  type: require-skill\n  skill: s\n---\n")
	ev := Event{Kind: rule.KindTool, Tool: "Edit", Target: "/r/src/a.go"}
	ev.Transcript = write(t, lnAssistant)
	if !Applies(r, ev) {
		t.Fatal("no test edited yet: the rule applies")
	}
	edit := `{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"C:\\r\\tests\\a_test.go"}}]}}`
	ev.Transcript = write(t, edit, lnEditOK, lnAssistant)
	if Applies(r, ev) {
		t.Error("a test under tests\\ was edited: the rule must not apply")
	}
}

// agentCountRule gates a spawn once more than one agent started since the user's last message.
const agentCountRule = "---\nname: par\nevent: pre-tool\nmatcher:\n  tool: Agent\nwhen: agent-count>1\naction:\n  type: require-skill\n  skill: s\n---\n"

func TestWhenAgentCount(t *testing.T) {
	r := mustRule(t, agentCountRule)
	ev := Event{Kind: rule.KindTool, Tool: "Agent", Target: "x"}
	ev.Transcript = write(t, lnUserTyped, lnAgent, lnToolRes)
	if !Applies(r, ev) {
		t.Error("two spawns since the user turn exceed 1")
	}
	ev.Transcript = write(t, lnAgent, lnUserBlock, lnAssistant)
	if Applies(r, ev) {
		t.Error("spawns before the last user turn do not count")
	}
}

// A spawn a hook denied or the user rejected started no agent: its retry is still the first spawn.
func TestWhenAgentCountSkipsDeniedSpawns(t *testing.T) {
	r := mustRule(t, agentCountRule)
	lnDenied := `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a1","content":"PreToolUse:Agent hook error: paws (x): load s first","is_error":true}]}}`
	lnRetry := `{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"a3","name":"Agent","input":{"prompt":"x"}}]}}`
	lnOne := `{"type":"assistant","isSidechain":false,"message":{"role":"assistant","content":[{"type":"tool_use","id":"a1","name":"Agent","input":{"prompt":"x"}}]}}`
	ev := Event{Kind: rule.KindTool, Tool: "Agent", Target: "x"}
	ev.Transcript = write(t, lnUserTyped, lnOne, lnDenied, lnRetry)
	if Applies(r, ev) {
		t.Error("a denied spawn and its retry are one agent, not two")
	}
	lnRejected := `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a1","content":"The user doesn't want to proceed with this tool use. The tool use was rejected.","is_error":true}]}}`
	ev.Transcript = write(t, lnUserTyped, lnOne, lnRejected, lnRetry)
	if Applies(r, ev) {
		t.Error("a spawn the user rejected at the permission prompt started no agent")
	}
	// The rejection reached the log only as the request blob that sent it, before or after the spawn's own record.
	blobRejected := `{"type":"api-request-blob","hash":"h1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a1","content":"The user doesn't want to proceed with this tool use. The tool use was rejected.","is_error":true}]}}`
	for _, lines := range [][]string{{lnUserTyped, lnOne, blobRejected, lnRetry}, {lnUserTyped, blobRejected, lnOne, lnRetry}} {
		ev.Transcript = write(t, lines...)
		if Applies(r, ev) {
			t.Error("a spawn rejected in a request blob started no agent")
		}
	}
	lnFailed := `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a1","content":"agent crashed","is_error":true}]}}`
	ev.Transcript = write(t, lnUserTyped, lnOne, lnFailed, lnRetry)
	if !Applies(r, ev) {
		t.Error("an agent that started and failed still counts")
	}
}

// A subagent's call keeps the session log as Transcript: agent-count still sees the main thread's spawns,
// which its own log (Own) does not hold.
func TestWhenAgentCountForASubagentCall(t *testing.T) {
	r := mustRule(t, "---\nname: par\nevent: pre-tool\nmatcher:\n  tool: Bash\nwhen: agent-count>1\naction:\n  type: require-skill\n  skill: s\n---\n")
	ev := Event{Kind: rule.KindTool, Tool: "Bash", Target: "git push", AgentID: "a1"}
	ev.Transcript = write(t, lnUserTyped, lnAgent, lnToolRes)
	ev.Own = write(t, lnUserTyped, lnAssistant)
	if !Applies(r, ev) {
		t.Error("the main thread's two spawns should count for a subagent's call")
	}
}

func TestWhenParseErrors(t *testing.T) {
	for name, md := range map[string]string{
		"unknown":             "---\nname: x\nevent: pre-tool\nwhen: phase-of-moon\naction:\n  type: require-skill\n  skill: s\n---\n",
		"empty dependency":    "---\nname: x\nevent: pre-tool\nwhen: \"dependency:\"\naction:\n  type: require-skill\n  skill: s\n---\n",
		"marker traversal":    "---\nname: x\nevent: pre-tool\nwhen: repo-marker:../x\naction:\n  type: require-skill\n  skill: s\n---\n",
		"new-file on session": "---\nname: x\nevent: session-start\nwhen: new-file\naction:\n  type: require-skill\n  skill: s\n---\n",
		"bad glob":            "---\nname: x\nevent: pre-tool\nwhen: \"no-edit-matching:{a\"\naction:\n  type: require-skill\n  skill: s\n---\n",
		"map not list":        "---\nname: x\nevent: pre-tool\nwhen:\n  a: b\naction:\n  type: require-skill\n  skill: s\n---\n",
	} {
		if _, err := rule.Parse([]byte(md), "t.md"); err == nil {
			t.Errorf("%s: should fail to parse", name)
		}
	}
}

func TestAgentCountIgnoresHarnessUserRecords(t *testing.T) {
	r := mustRule(t, agentCountRule)
	lnCmdOut := `{"type":"user","isSidechain":false,"message":{"role":"user","content":"<local-command-stdout>ok</local-command-stdout>"}}`
	lnSummary := `{"type":"user","isSidechain":false,"isCompactSummary":true,"message":{"role":"user","content":"This session is being continued..."}}`
	lnNotify := `{"type":"user","isSidechain":false,"message":{"role":"user","content":[{"type":"text","text":"<task-notification>done</task-notification>"}]}}`
	ev := Event{Kind: rule.KindTool, Tool: "Agent", Target: "x"}
	ev.Transcript = write(t, lnUserTyped, lnAgent, lnCmdOut, lnSummary, lnNotify, lnToolRes)
	if !Applies(r, ev) {
		t.Error("harness-written user records must not reset the count")
	}
}

// A file rule matches the file a path reaches through a linked folder: apps/web/shared links to packages/shared.
func TestFileRuleMatchesThroughSymlinkedFolder(t *testing.T) {
	root := repoWith(t, map[string]string{"packages/shared/x.ts": "x"})
	mustMkdir(t, filepath.Join(root, "apps", "web"))
	if err := os.Symlink(filepath.Join(root, "packages", "shared"), filepath.Join(root, "apps", "web", "shared")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	mustMkdir(t, filepath.Join(root, "packages", "shared", "inner"))
	for link, target := range map[string]string{
		"evil.ts": filepath.Join("..", "..", "packages", "shared", "made.ts"), // a link to a file not there yet
		"deep":    filepath.Join(root, "packages", "shared", "inner"),
		"loop":    "loop",
	} {
		if err := os.Symlink(target, filepath.Join(root, "apps", "web", link)); err != nil {
			t.Fatal(err)
		}
	}
	r, err := rule.Parse([]byte("---\nname: shared\nevent: pre-tool\nmatcher:\n  tool: Write|Edit\n  file_glob: 'packages/shared/**'\naction:\n  type: require-skill\n  skill: s\n---\n"), "t.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		want bool
	}{
		{filepath.Join(root, "apps", "web", "shared", "x.ts"), true},
		{filepath.Join(root, "apps", "web", "shared", "new", "y.ts"), true}, // a file not there yet, in a linked folder
		{filepath.Join("apps", "web", "shared", "x.ts"), true},              // relative to the session's folder
		{filepath.Join(root, "packages", "shared", "x.ts"), true},
		{filepath.Join(root, "apps", "web", "x.ts"), false},
		{filepath.Join(root, "apps") + string(filepath.Separator) + filepath.Join("..", "packages", "shared", "x.ts"), true}, // ".." and no link
		{filepath.Join(root, "apps", "web", "evil.ts"), true},
		{filepath.Join(root, "apps", "web", "deep") + string(filepath.Separator) + filepath.Join("..", "y.ts"), runtime.GOOS != "windows"}, // ".." leaves the folder the link led to; Windows drops it by text
		{filepath.Join(root, "apps", "web", "loop", "x.ts"), false},
		{filepath.Join(root, "apps", "web", "nope") + string(filepath.Separator) + filepath.Join("..", "shared", "x.ts"), true}, // a folder not there yet, then ".."
	} {
		ev := Event{Kind: rule.KindTool, Tool: "Edit", Target: c.path, Cwd: root}
		if got := Applies(r, ev); got != c.want {
			t.Errorf("Edit %s: applies = %v, want %v", c.path, got, c.want)
		}
	}
	// command_regex may name the path as the agent wrote it; file_glob reads where the file lands.
	rx, err := rule.Parse([]byte("---\nname: shared-web\nevent: pre-tool\nmatcher:\n  tool: Edit\n  file_glob: 'packages/shared/**'\n  command_regex: 'apps.web.'\naction:\n  type: require-skill\n  skill: s\n---\n"), "t.md")
	if err != nil {
		t.Fatal(err)
	}
	if !Applies(rx, Event{Kind: rule.KindTool, Tool: "Edit", Target: filepath.Join(root, "apps", "web", "shared", "x.ts"), Cwd: root}) {
		t.Error("command_regex apps.web. on the path as written, file_glob on the real path: want applies")
	}
	// And the other way round: file_glob on the path as written, command_regex on the real path.
	gx, err := rule.Parse([]byte("---\nname: web-shared\nevent: pre-tool\nmatcher:\n  tool: Edit\n  file_glob: 'apps/web/**'\n  command_regex: 'packages.shared.'\naction:\n  type: require-skill\n  skill: s\n---\n"), "t.md")
	if err != nil {
		t.Fatal(err)
	}
	if !Applies(gx, Event{Kind: rule.KindTool, Tool: "Edit", Target: filepath.Join(root, "apps", "web", "shared", "x.ts"), Cwd: root}) {
		t.Error("file_glob apps/web/** on the path as written, command_regex packages.shared. on the real path: want applies")
	}
	if Applies(gx, Event{Kind: rule.KindTool, Tool: "Edit", Target: filepath.Join(root, "apps", "web", "x.ts"), Cwd: root}) {
		t.Error("apps/web/x.ts: neither path names packages/shared: want not applies")
	}
	// when: new-file asks about the file the call writes: deep/../y.ts is packages/shared/y.ts, new though apps/web/y.ts exists.
	mustWrite(t, filepath.Join(root, "apps", "web", "y.ts"), "y")
	nf, err := rule.Parse([]byte("---\nname: shared-new\nevent: pre-tool\nmatcher:\n  tool: Write\n  file_glob: 'packages/shared/**'\nwhen:\n  - new-file\naction:\n  type: require-skill\n  skill: s\n---\n"), "t.md")
	if err != nil {
		t.Fatal(err)
	}
	if got := Applies(nf, Event{Kind: rule.KindTool, Tool: "Write", Target: filepath.Join("apps", "web", "deep") + string(filepath.Separator) + filepath.Join("..", "y.ts"), Cwd: root}); got != (runtime.GOOS != "windows") {
		t.Errorf("new-file through deep/..: applies = %v (on Windows the path is apps\\web\\y.ts, which exists)", got)
	}
	if Applies(r, Event{Kind: rule.KindTool, Tool: "Read", Target: filepath.Join(root, "apps", "web", "shared", "x.ts"), Cwd: root}) {
		t.Error("a Read is not a tool the rule names")
	}
}
