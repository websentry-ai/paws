package cli

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// zsh runs an anonymous function where it stands: () git push pushes. The shell parser panicked on it (no function
// name), and the gate, which allows on a panic, let the push through.
func TestGateDeniesAnAnonymousFunctionPush(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writeRule(t, filepath.Join(home, "push.md"), "name: push\nevent: pre-push\naction:\n  type: require-skill\n  skill: deployer\n")
	if out := gateCall(t, "Bash", map[string]any{"command": "() git push"}, ""); !strings.Contains(out, `"deny"`) {
		t.Errorf("() git push should be denied, got %s", out)
	}
}
