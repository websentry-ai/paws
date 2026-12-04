package cli

import (
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"
)

// A binding the catalog can't load (here one saved as UTF-16) is never pinned, so pin fails instead of saying every
// upstream skill is already pinned.
func TestPinFailsOnABindingThatDidNotLoad(t *testing.T) {
	root := t.TempDir()
	text := "---\nname: wide\nevent: pre-tool\naction:\n  type: require-skill\n  skill: x\n---\n"
	data := []byte{0xff, 0xfe}
	for _, u := range utf16.Encode([]rune(text)) {
		data = append(data, byte(u), byte(u>>8))
	}
	p := filepath.Join(root, "catalog", "writing", "wide.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if code := Pin([]string{root}); code != 1 {
		t.Errorf("pin with a binding that didn't load: exit %d, want 1", code)
	}
}
