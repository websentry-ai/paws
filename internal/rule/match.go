package rule

import (
	"regexp"
	"strings"
)

// The regexes below read a Bash line whole. The shell parser (shell.go) adds the git it finds by its words.
//
// gitStart requires git to start a command: at the start, after ;/&/|/newline, or inside $( ) (which runs even
// within double quotes). gitWrap then reads through any mix of ( subshells and shells that run a script (bash -c "...",
// sh -lc '...', /bin/zsh -ec "...": c anywhere in the combined short flags), as in bash -c '(git push)'. Echoed
// text and commit messages can't trip it: a "(" or a "bash -c" inside a quoted argument doesn't start a command.
// PowerShell's and cmd's own ways to run a line count too, which the Bash parser can't see into: pwsh -Command "...",
// powershell -c '...', iex / Invoke-Expression, cmd /c and an assignment ($out = git push).
const gitStart = `((^|[;&|\n])\s*|\$\()`
const gitWrap = `(\(\s*|(sudo\s+)?(\S*[\\/])?(?i:(ba|z|da|k)?sh(\.exe)?)(\s+-\w+)*\s+-\w*c\w*\s+["']?|` +
	`(\S*[\\/])?(?i:(pwsh|powershell)(\.exe)?)(\s+-\w+)*\s+-(?i:c|command)\s+["']?|(?i:iex|invoke-expression)\s+["']?|` +
	`(\S*[\\/])?(?i:cmd(\.exe)?)\s+/[cCkK]\s+["']?|\$[\w:]+\s*=\s*)*\s*`

// gitBlock is where a PowerShell block starts a command: the block of an if, foreach, while, switch, else, try,
// catch, finally or do that itself starts a command or follows a } (if ($x) { git push }). It is matched against
// unquoted (below), so `echo "a; try { git push }"` doesn't trip it.
const gitBlock = `(^|[;&|\n}])\s*(?i:(if|elseif|foreach|for|while|switch)\s*\([^\n{]*\)|else|try|catch(\s*\[[^\]\n]*\](\s*,)?)*|finally|do)\s*\{\s*`

const gitFlags = `(\s+-[Cc]\s+("[^"\n]*"|'[^'\n]*'|\S+)|\s+--?[\w-]+(=("[^"\n]*"|'[^'\n]*'|\S+))?)*`

// gitEnd ends the subcommand word (space, ;, a redirect, a paren...); \b alone would let
// `commit-graph` match. `commit-tree` makes a real commit, so pre-commit names it explicitly.
const gitEnd = `($|[^\w-])`

// gitName is the git program, also by a path, quoted or not, and as Windows names it: C:\Git\cmd\git.exe or
// & "C:\Program Files\Git\cmd\git.exe" (any case, as Windows ignores it). PowerShell keeps the backslashes the
// shell parser would remove, and its & call doesn't parse as Bash.
const gitName = `(["']([^"'\n]*[\\/])?(?i:git(\.exe)?)["']|(\S*[\\/])?(?i:git(\.exe)?))`

var (
	gitCommitRe      = regexp.MustCompile(gitStart + gitWrap + gitName + gitFlags + `\s+commit(-tree)?` + gitEnd)
	gitPushRe        = regexp.MustCompile(gitStart + gitWrap + gitName + gitFlags + `\s+push` + gitEnd)
	gitCommitBlockRe = regexp.MustCompile(gitBlock + gitWrap + gitName + gitFlags + `\s+commit(-tree)?` + gitEnd)
	gitPushBlockRe   = regexp.MustCompile(gitBlock + gitWrap + gitName + gitFlags + `\s+push` + gitEnd)
)

// gitRuns reports whether line runs the git subcommand that re (from gitStart) or blockRe (from gitBlock) finds.
func gitRuns(line string, re, blockRe *regexp.Regexp) bool {
	return re.MatchString(line) || blockRe.MatchString(unquoted(line))
}

// unquoted blanks the separators and braces inside PowerShell quotes ('...' as is, "..." with ` escapes), so a block
// keyword in a quoted argument starts no command. Quoted names stay, as in if ($x) { & "git.exe" push }.
func unquoted(line string) string {
	b := []byte(line)
	var q byte
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case q == 0 && (c == '\'' || c == '"'):
			q = c
		case q == c:
			q = 0
		case q == '"' && c == '`':
			i++
		case q != 0 && strings.IndexByte(";&|{}\n", c) >= 0:
			b[i] = ' '
		}
	}
	return string(b)
}

// fileTools carry a file path target (file_path, notebook_path), the only tools a file_glob can match.
var fileTools = map[string]bool{"Read": true, "Write": true, "Edit": true, "NotebookEdit": true}

// Matches reports whether this rule applies to a call by tool, against target (the extracted command or prompt).
// MatchesAnyFile reports whether r is a file rule for tool: it matches a call to some file of that tool whose name
// paws can't tell, so the call is gated, not let through.
func (r *Rule) MatchesAnyFile(tool string) bool {
	return r.fileRe != nil && fileTools[tool] && matchTool(r.Matcher.Tool, tool) && r.Event != "pre-commit" && r.Event != "pre-push"
}

func (r *Rule) Matches(tool, target string) bool {
	if !matchTool(r.Matcher.Tool, tool) {
		return false
	}
	if r.Matcher.MCPAction != "" && !matchMCPAction(r.Matcher.MCPAction, tool) {
		return false
	}
	if r.fileRe != nil && (!fileTools[tool] || !r.fileRe.MatchString(SlashPath(target))) {
		return false
	}
	if tool != "Bash" {
		return (r.re == nil || r.re.MatchString(target)) && r.Event != "pre-commit" && r.Event != "pre-push"
	}
	// The shell parser only adds matches: a call matches whenever the whole-line regexes match, as before, and also
	// when one of the commands the parser finds (inside bash -c, behind sudo, ...) matches.
	cmds := parseLine(target)
	if r.re != nil && !r.re.MatchString(target) && !anyCommand(cmds, func(c command) bool {
		for _, t := range c.texts {
			if r.re.MatchString(t) {
				return true
			}
		}
		return false
	}) {
		return false
	}
	switch r.Event {
	case "pre-commit":
		return gitRuns(target, gitCommitRe, gitCommitBlockRe) || anyCommand(cmds, func(c command) bool {
			sub := gitSubcommand(c.words)
			return sub == "commit" || sub == "commit-tree"
		})
	case "pre-push":
		return gitRuns(target, gitPushRe, gitPushBlockRe) || anyCommand(cmds, func(c command) bool { return gitSubcommand(c.words) == "push" })
	}
	return true
}

func anyCommand(cmds []command, f func(command) bool) bool {
	for _, c := range cmds {
		if f(c) {
			return true
		}
	}
	return false
}

// MatchToolSpec reports whether a matcher tool spec (a pipe list of names, * for any run of characters) covers tool.
func MatchToolSpec(spec, tool string) bool { return matchTool(spec, tool) }

// matchTool matches a matcher tool spec ("", "*", or a pipe list of names where * stands for any run of
// characters, such as "mcp__slack__*" or "mcp__*__get_issue") against a tool.
func matchTool(spec, tool string) bool {
	spec = strings.TrimSpace(spec)
	if spec == "" || spec == "*" {
		return true
	}
	for _, p := range strings.Split(spec, "|") {
		if matchStar(strings.TrimSpace(p), tool) {
			return true
		}
	}
	return false
}

// matchStar reports whether s matches pattern p, where each * stands for any run of characters.
func matchStar(p, s string) bool {
	parts := strings.Split(p, "*")
	if len(parts) == 1 {
		return p == s
	}
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(s, mid)
		if i < 0 {
			return false
		}
		s = s[i+len(mid):]
	}
	return strings.HasSuffix(s, last)
}
