package rule

import (
	"encoding/binary"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

func mustRule(t *testing.T, md string) *Rule {
	t.Helper()
	r, err := Parse([]byte(md), "test.md")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return r
}

func TestFrontmatter(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"basic", "---\nname: x\n---\nbody", "\nname: x", false},
		{"leading blank lines", "\n\n---\nname: x\n---\n", "\nname: x", false},
		{"utf8 bom", "\xef\xbb\xbf---\nname: x\n---\n", "\nname: x", false},
		{"no fence", "name: x\nbody", "", true},
		{"unterminated", "---\nname: x\nbody", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := frontmatter([]byte(c.in))
			if c.wantErr {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(got) != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

// Windows PowerShell 5.1 writes UTF-16 with a byte order mark for > and Out-File, and Notepad can save a file that
// way: such a rule loads like a UTF-8 one instead of being skipped for having no frontmatter.
func TestParseUTF16(t *testing.T) {
	text := "---\r\nname: win\r\nevent: pre-tool\r\nmatcher:\r\n  tool: Bash\r\naction:\r\n  type: require-skill\r\n  skill: s\r\n---\r\nBody \u00e9.\r\n"
	units := utf16.Encode([]rune(text))
	for name, order := range map[string]binary.ByteOrder{"LE": binary.LittleEndian, "BE": binary.BigEndian} {
		data := make([]byte, 2+2*len(units))
		order.PutUint16(data, 0xfeff)
		for i, u := range units {
			order.PutUint16(data[2+2*i:], u)
		}
		r, err := Parse(data, "win.md")
		if err != nil || r.Name != "win" || r.Action.Skill != "s" || r.Body != "Body \u00e9." {
			t.Errorf("UTF-16 %s: %+v, %v", name, r, err)
		}
		if err := CheckKnownFields(data); err != nil {
			t.Errorf("UTF-16 %s: CheckKnownFields: %v", name, err)
		}
	}
}

func TestParseValidation(t *testing.T) {
	cases := []struct {
		name string
		md   string
	}{
		{"missing event", "---\nname: x\naction:\n  type: require-skill\n  skill: s\n---\n"},
		{"unknown event", "---\nname: x\nevent: bogus\naction:\n  type: require-skill\n  skill: s\n---\n"},
		{"session-start with a tool matcher", "---\nname: x\nevent: session-start\nmatcher:\n  tool: Bash\naction:\n  type: require-skill\n  skill: s\n---\n"},
		{"missing action type", "---\nname: x\nevent: pre-tool\n---\n"},
		{"unknown action", "---\nname: x\nevent: pre-tool\naction:\n  type: nope\n---\n"},
		{"require-skill no skill", "---\nname: x\nevent: pre-tool\naction:\n  type: require-skill\n---\n"},
		{"bad regex", "---\nname: x\nevent: pre-tool\nmatcher:\n  command_regex: \"([\"\naction:\n  type: require-skill\n  skill: s\n---\n"},
		{"unknown on_miss", "---\nname: x\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n  on_miss: maybe\n---\n"},
		{"digest without file", "---\nname: x\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n  on_miss: digest\n---\n"},
		{"digest traversal", "---\nname: x\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n  on_miss: digest\n  digest: ../secret.md\n---\n"},
		{"pre-push non-bash tool", "---\nname: x\nevent: pre-push\nmatcher:\n  tool: Edit\naction:\n  type: require-skill\n  skill: s\n---\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := Parse([]byte(c.md), "t.md"); err == nil {
				t.Fatalf("expected error for %s", c.name)
			}
		})
	}
}

func TestRemovedActionsAndEventsSayWhy(t *testing.T) {
	for _, a := range []string{"block", "warn", "audit", "exec-script", "prompt-inject", "advise"} {
		_, err := Parse([]byte("---\nname: x\nevent: pre-tool\naction:\n  type: "+a+"\n  message: m\n  script: s.sh\n---\n"), "t.md")
		want := `action "` + a + `" is no longer supported (paws supports require-skill only)`
		if err == nil || err.Error() != want {
			t.Errorf("%s: got %v, want %q", a, err, want)
		}
	}
	_, err := Parse([]byte("---\nname: x\nevent: user-prompt\naction:\n  type: require-skill\n  skill: s\n---\n"), "t.md")
	if err == nil || !strings.Contains(err.Error(), `event "user-prompt" is no longer supported`) {
		t.Errorf("user-prompt: got %v", err)
	}
}

func TestParseWildcardToolQuoted(t *testing.T) {
	r := mustRule(t, "---\nname: x\nevent: pre-tool\nmatcher:\n  tool: \"*\"\naction:\n  type: require-skill\n  skill: s\n  message: hi\n---\n")
	if !r.Matches("AnyTool", "anything") {
		t.Error("quoted \"*\" should match any tool")
	}
}

func TestMatchTool(t *testing.T) {
	cases := []struct {
		spec, tool string
		want       bool
	}{
		{"", "Bash", true},
		{"*", "Anything", true},
		{"Bash", "Bash", true},
		{"Bash", "Edit", false},
		{"Edit|Write", "Write", true},
		{"Edit|Write", "Read", false},
		{" Edit | Write ", "Edit", true},
	}
	for _, c := range cases {
		if got := matchTool(c.spec, c.tool); got != c.want {
			t.Errorf("matchTool(%q,%q)=%v want %v", c.spec, c.tool, got, c.want)
		}
	}
}

func TestMatchesGitSyntheticEvents(t *testing.T) {
	push := mustRule(t, "---\nname: p\nevent: pre-push\naction:\n  type: require-skill\n  skill: s\n---\n")
	commit := mustRule(t, "---\nname: c\nevent: pre-commit\naction:\n  type: require-skill\n  skill: s\n---\n")

	for _, c := range []struct {
		r         *Rule
		tool, cmd string
		want      bool
		why       string
	}{
		{push, "Bash", "git push origin main", true, "pre-push matches git push"},
		{push, "Bash", "git commit -m x", false, "pre-push doesn't match git commit"},
		{push, "Edit", "git push", false, "pre-push only applies to Bash"},
		{commit, "Bash", "git commit -am wip", true, "pre-commit matches git commit"},
		{push, "Bash", "git push>log 2>&1", true, "a redirect may follow git push"},
		{commit, "Bash", `git tag -m "first commit"`, false, "a commit-flavored message is no commit"},
		{push, "Bash", `echo "we should git push soon"`, false, "echoed text is no git push"},
		{push, "Bash", `git commit -m "docs: explain sh -c 'git push'"`, false, "a shell -c inside a commit message runs nothing"},
		{push, "Bash", `git commit -m "revert (git push broke prod)"`, false, "a ( inside a commit message opens no subshell"},
		{push, "Bash", `bash -ce "git push origin main"`, true, "a shell's -c may be combined with other flags"},
		{push, "Bash", `bash -c 'git push origin main'`, true, "a git push a shell runs is a git push"},
		{push, "Bash", "git -C sub push", true, "flags may come before the subcommand"},
	} {
		if got := c.r.Matches(c.tool, c.cmd); got != c.want {
			t.Errorf("%s on %s %q = %v, want %v: %s", c.r.Name, c.tool, c.cmd, got, c.want, c.why)
		}
	}
	for c, want := range map[string]bool{
		"git commit-tree HEAD^{tree} -m x": true, "git commit-graph write": false, "git commit": true,
		"git commit>/dev/null -m x": true, "git commit</dev/null": true,
		// git run by a shell or in a subshell is still git
		`bash -c "git commit -m x"`: true, `sh -c 'git commit -m x'`: true, `bash -lc "cd x && git commit"`: true,
		`/bin/zsh -e -c "git commit"`: true, "(git commit -m x)": true, `out=$(git commit -m x)`: true,
		`ssh -c aes git commit`: false, `echo "sh-c git commit"`: false, `bash script.sh "git commit"`: false,
		`echo "(git commit)"`: false, `echo "$(git commit -m x)"`: true, "ls; (git commit -m x)": true,
		`sh -ce 'git commit -m x'`: true, `bash -euxc "git commit"`: true, `bash --rcfile x git commit`: false,
		`echo "use bash -c git commit"`: false, `sudo bash -c "git commit"`: true, "cd x; sh -c 'git commit'": true,
		`bash -c '(git commit -m x)'`: true, `(bash -c 'git commit -m x')`: true, `x=$(sh -c "git commit")`: true,
	} {
		if got := commit.Matches("Bash", c); got != want {
			t.Errorf("pre-commit on %q = %v, want %v", c, got, want)
		}
	}
}

func TestParseBindingSuperset(t *testing.T) {
	r := mustRule(t, `---
name: humanizer-pr
event: pre-tool
matcher:
  tool: Bash
  command_regex: (^|[;&|\n])\s*gh\s+pr\s+create\b
action:
  type: require-skill
  skill: humanizer
  on_miss: digest
  digest: humanizer.digest.md
upstream:
  repo: github.com/blader/humanizer
  path: SKILL.md
  ref: main
  content_hash: sha256:abc
provenance:
  stars: 56905
  license: MIT
  last_push: 2026-09-28
  fetched: 2026-10-14
tags: [practice, writing]
some_future_key: ignored
---
Removes the AI tells from PR bodies.
`)
	if r.Action.OnMiss != OnMissDigest || r.Action.Digest != "humanizer.digest.md" {
		t.Errorf("on_miss/digest not parsed: %+v", r.Action)
	}
	if r.Upstream.Repo != "github.com/blader/humanizer" || r.Upstream.ContentHash != "sha256:abc" {
		t.Errorf("upstream not parsed: %+v", r.Upstream)
	}
	if r.Provenance.Stars != 56905 || r.Provenance.License != "MIT" {
		t.Errorf("provenance not parsed: %+v", r.Provenance)
	}
	if len(r.Tags) != 2 || r.Tags[1] != "writing" {
		t.Errorf("tags not parsed: %v", r.Tags)
	}
	if !r.Matches("Bash", "git add . && gh pr create --fill") {
		t.Error("binding should match like a plain rule")
	}
}

func TestParseKeepsBody(t *testing.T) {
	r := mustRule(t, "---\nname: x\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n\nFirst line.\nSecond.\n")
	if r.Body != "First line.\nSecond." {
		t.Errorf("body = %q", r.Body)
	}
}

// A rule without a name takes its file's, so its deny, audit record and sync key name it.
func TestParseNameDefaultsToFileName(t *testing.T) {
	const noName = "---\nevent: pre-tool\naction:\n  type: require-skill\n  skill: s\n---\n"
	for path, want := range map[string]string{
		"/home/me/.paws/pre-tool/commit-style.md": "commit-style",
		`C:\Users\me\.paws\no-push.md`:            "no-push",
		"a.b.md":                                  "a.b",
	} {
		if path[0] == 'C' && filepath.Separator != '\\' {
			continue
		}
		r, err := Parse([]byte(noName), path)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if r.Name != want {
			t.Errorf("%s: name = %q, want %q", path, r.Name, want)
		}
	}
	if r := mustRule(t, strings.Replace(noName, "event:", "name: '  '\nevent:", 1)); r.Name != "test" {
		t.Errorf("blank name: got %q, want the file's", r.Name)
	}
	if r := mustRule(t, strings.Replace(noName, "event:", "name: own\nevent:", 1)); r.Name != "own" {
		t.Errorf("a set name is kept: got %q", r.Name)
	}
}
