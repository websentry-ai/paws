package gate

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/websentry-ai/paws/internal/rule"
)

// A junction (mklink /J, how Windows tools link a workspace package) leads a file rule to the real folder, as a
// symlink does.
func TestFileRuleMatchesThroughJunction(t *testing.T) {
	root := repoWith(t, map[string]string{`packages\shared\x.ts`: "x"})
	mustMkdir(t, filepath.Join(root, "apps", "web"))
	link := filepath.Join(root, "apps", "web", "shared")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, filepath.Join(root, "packages", "shared")).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v %s", err, out)
	}
	r, err := rule.Parse([]byte("---\nname: shared\nevent: pre-tool\nmatcher:\n  tool: Write|Edit\n  file_glob: 'packages/shared/**'\naction:\n  type: require-skill\n  skill: s\n---\n"), "t.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(link, "x.ts"), filepath.Join(link, "new.ts")} {
		if !Applies(r, Event{Kind: rule.KindTool, Tool: "Write", Target: p, Cwd: root}) {
			t.Errorf("Write %s: want applies", p)
		}
	}
}
