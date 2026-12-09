package rule

import (
	"regexp"
	"strings"
)

// The regexes below read a Bash line whole. The shell parser (shell.go) adds the git it finds by its words.
//
// gitStart requires git to start a command: at the start, after ;/&/|/newline, or inside $( ) (which runs even
// within double quotes), PowerShell's @( ) or a cast ([void](git push)). gitWrap then reads through any mix of ( subshells and shells that run a script (bash -c "...",
// sh -lc '...', /bin/zsh -ec "...": c anywhere in the combined short flags), as in bash -c '(git push)'. Echoed
// text and commit messages can't trip it: a "(" or a "bash -c" inside a quoted argument doesn't start a command.
// PowerShell's and cmd's own ways to run a line count too, which the Bash parser can't see into: pwsh -Command "...",
// powershell -c '...', iex / Invoke-Expression, cmd /c and an assignment ($out = git push).
const gitStart = `((^|[;&|\n])\s*|[$@\]]\()`
const gitWrap = `(\(\s*|(sudo\s+)?(\S*[\\/])?(?i:(ba|z|da|k)?sh(\.exe)?)(\s+-\w+)*\s+-\w*c\w*\s+["']?|` +
	`(["']([^"'\n]*[\\/])?(?i:(pwsh|powershell)(\.exe)?)["']|(\S*[\\/])?(?i:(pwsh|powershell)(\.exe)?))(\s+-\w+(\s+[^-\s'"]\S*)?)*\s+-(?i:c|command)\s+["'{]?|(?i:iex|invoke-expression)(\s+-(?i:command))?\s+["']?|` +
	`(["']([^"'\n]*[\\/])?(?i:cmd(\.exe)?)["']|(\S*[\\/])?(?i:cmd(\.exe)?))\s+/[cCkK]\s+["']?|\$[\w:]+\s*=\s*)*\s*`

const gitFlags = `(\s+(-[Cc]|--(git-dir|work-tree|namespace|super-prefix|config-env))\s+("[^"\n]*"|'[^'\n]*'|\S+)|\s+-[Cc]("[^"\n]*"|'[^'\n]*')|\s+["']?--?[\w-]+(=("[^"\n]*"|'[^'\n]*'|[^\s'"]+))?["']?|\s+--%)*` // quoted options: & git '--no-pager' push; --%: PowerShell's stop-parsing token

// gitEnd ends the subcommand word (space, ;, a redirect, a paren...); \b alone would let
// `commit-graph` match. `commit-tree` makes a real commit, so pre-commit names it explicitly.
const gitEnd = `($|[^\w-])`

// gitName is the git program, also by a path, quoted or not, and as Windows names it: C:\Git\cmd\git.exe or
// & "C:\Program Files\Git\cmd\git.exe" (any case, as Windows ignores it). PowerShell keeps the backslashes the
// shell parser would remove, and its & call doesn't parse as Bash.
const gitName = `(\(\s*["']([^"'\n]*[\\/])?(?i:git(\.exe)?)["']\s*\)|["']([^"'\n]*[\\/])?(?i:git(\.exe)?)["']|(\S*[\\/])?(?i:git(\.exe)?))`

// gitProc is git started by PowerShell's Start-Process (or its aliases saps and start), where a command starts: options
// may come before the program and before its arguments, and the subcommand is the first argument, given after
// -ArgumentList (or -Args) or positionally (Start-Process -Wait -FilePath git -ArgumentList 'push','origin';
// Start-Process git push; start git push).
const psOpts = `(\s+-\w+(\s+("[^"\n]*"|'[^'\n]*'|[^-\s'"]\S*))?)*?`
const startProc = `(?i:start-process|saps|start)`
const gitProc = gitStart + gitWrap + `(?i:` + startProc + psOpts + `\s+(-filepath\s+)?)` + gitName + psOpts +
	`(?i:\s+-(argumentlist|args))?\s+` + gitProcArgs

// gitProcArgs opens git's arguments: git's own options may come before the subcommand, inside the quoted arguments
// ('-C repo push', '-C','repo','push').
const gitProcArgs = `(@\(\s*)?(["'](-[\w-]+(=[^\s,'"]+)?["']?[\s,]+["']?([^-\s,'"][^\s,'"]*["']?[\s,]+["']?)?)*)?`

// gitProcLate is Start-Process given its arguments before the program: the subcommand, then -FilePath git further on
// (Start-Process -ArgumentList push -FilePath git), or git given positionally after the arguments and any options
// (Start-Process -ArgumentList 'push','origin' -Wait git).
func gitProcLate(sub string) string {
	return gitStart + gitWrap + `(?i:` + startProc + psOpts + `\s+-(argumentlist|args)\s+)` + gitProcArgs + sub +
		`(` + gitEnd + `([^;|\n]*?\s)?(?i:-filepath)\s+|["']?(\s*,\s*("[^"\n]*"|'[^'\n]*'|[^\s,'";|()]+))*\)?` + psOpts + `\s+)` +
		gitName + `($|[\s;|)])`
}

var (
	gitCommitRe     = regexp.MustCompile(gitStart + gitWrap + gitName + gitFlags + `\s+["']?commit(-tree)?` + gitEnd) // & git 'commit'
	gitPushRe       = regexp.MustCompile(gitStart + gitWrap + gitName + gitFlags + `\s+["']?push` + gitEnd)
	gitCommitProcRe = regexp.MustCompile(gitProc + `commit(-tree)?` + gitEnd + `|` + gitProcLate(`commit(-tree)?`))
	gitPushProcRe   = regexp.MustCompile(gitProc + `push` + gitEnd + `|` + gitProcLate(`push`))
)

// psStart opens what PowerShell runs as commands of their own, which the Bash parser can't read:
//   - a block: the { of an if, elseif, foreach, for, while, switch, else, try, catch, finally or do, of a script
//     block's begin, process, end or clean, of a script block that ForEach-Object (%), Where-Object (?),
//     Invoke-Command, Start-Job, Start-ThreadJob or Measure-Command runs (parameters and their values, also
//     ("a" + "b") or @{...}, may come first), a later script-block parameter of the same call (-Process { }), one run
//     by & or . on its own, or one kept in a variable ($sb = { git push }).
//     An if's condition may span lines. A function's body runs where it is called, so `function f {` isn't one.
//   - a script pwsh -Command, powershell -c, iex / Invoke-Expression or cmd /c runs, or one made into a script block
//     by [scriptblock]::Create('...'), which & or .Invoke() runs.
const psStart = `(?i:(\b(if|elseif|foreach|for|while|switch(\s+-\w+)*)\s*\(([^{]|@\{[^{}]*\})*\)|\b(else|try|finally|do|begin|process|end|clean)|\bcatch(\s*\[[^\]\n]*\](\s*,)?)*|` +
	`\b(foreach-object|foreach|where-object|where|invoke-command|icm|start-job|start-threadjob|measure-command)(\s+-\w+(\s+("[^"]*"|'[^']*'|\([^(){}\n]*\)|@\{[^{}\n]*\}\S*|[^-\s{][^\s{]*))?)*|\$[\w:]+\s*=|-\w+|[%?&.])\s*\{|` +
	`(["']([^"'\n]*[\\/])?(pwsh|powershell)(\.exe)?["']|([^\s;&|]*[\\/])?(pwsh|powershell)(\.exe)?)(\s+-\w+(\s+[^-\s'"]\S*)?)*\s+-(c|command)\s+["'{]?|\b(iex|invoke-expression)(\s+-command)?\s+["']?|\[scriptblock\]::create\(\s*["']?|(["']([^"'\n]*[\\/])?cmd(\.exe)?["']|([^\s;&|]*[\\/])?cmd(\.exe)?)\s+/[ck]\s+["']?)`

// psStartHead and psStartAfter find psStart only where a command starts (see psStarts): at the line's start, or after
// ; & | a newline { } ( or = and any spaces. Group 1 is psStart's own match.
var (
	psStartHead  = regexp.MustCompile(`^[ \t]*(` + psStart + `)`)
	psStartAfter = regexp.MustCompile(`[;&|\n{}(=][ \t]*(` + psStart + `)`)
)

// pipedScript is a quoted string that starts a command and is piped to iex or Invoke-Expression, which runs it.
var pipedScript = regexp.MustCompile(`(^|[;&|\n{}(])\s*("[^"\n]*"|'[^'\n]*')\s*\|\s*(?i:iex|invoke-expression)\b`)

// psTexts is the text of each block and script (see psStart) on line that starts a command (at the start, after
// ; & | or a newline, after another block's { or }, or inside $( ) or ( )), as in if ($a) { if ($b) { git push } }, each up to the next
// one, so the texts add up to the line, not more. A command at the start of one starts its text, where the regexes and
// a rule's ^ anchor see it. A script is read again for its own blocks and scripts. A block in a quoted argument
// (echo "a; try { git push }") isn't one.
func psTexts(line string, depth int) []string {
	if depth > 3 {
		return nil
	}
	if depth == 0 {
		line = noHeredocs(line)
	}
	u := unquoted(line)
	// The regexes cost about a second per 20 MB, so they run only when they can match: a block needs an unquoted {,
	// a script one of the words that run one.
	brace := strings.IndexByte(u, '{') >= 0
	var bodies, called [][2]int
	if brace {
		bodies, called = funcBodies(u)
	}
	inBody, inParen := &cursor{ranges: bodies}, &cursor{ranges: bodies}
	var found [][]int
	if brace || hasScriptWord(u) {
		found = psStarts(u)
	}
	var starts [][]int
	for _, m := range found {
		if inBody.at(m[0]) {
			continue // a function's body runs where it is called, not where it is defined
		}
		starts = append(starts, m)
	}
	var out []string
	for _, c := range called { // a body that runs where the line calls it, read again for what it defines and calls
		body := line[c[0]+1 : c[1]]
		out = append(out, strings.TrimLeft(body, " \t\r\n"))
		out = append(out, psTexts(body, depth+1)...)
	}
	for i, m := range starts {
		end := len(line)
		if i+1 < len(starts) {
			end = starts[i+1][0]
		}
		t := line[m[1]:end]
		if u[m[1]-1] != '{' { // a script: inside its quotes, read again
			if q := line[m[1]-1]; q == '"' || q == '\'' {
				if j := closingQuote(t, q); j >= 0 {
					t = t[:j]
				}
			}
			out = append(out, psTexts(t, depth+1)...)
		}
		out = append(out, strings.TrimLeft(t, " \t\r\n"))
		if strings.HasPrefix(strings.ToLower(u[m[0]:m[1]]), "switch") {
			// A switch's arms are blocks of their own: switch ($x) { 1 { git push } }.
			tu := u[m[1]:end]
			for i := 0; i < len(tu); i++ {
				if tu[i] == '{' {
					j := strings.IndexByte(tu[i+1:], '{')
					if j < 0 {
						j = len(tu) - i - 1
					}
					out = append(out, strings.TrimLeft(t[i+1:i+1+j], " \t\r\n"))
				}
			}
		}
	}
	// A string piped to iex is a script too: "git push" | iex.
	if hasScriptWord(u) {
		for _, m := range pipedScript.FindAllStringSubmatchIndex(u, -1) {
			if rest := strings.TrimLeft(u[m[1]:], " \t\r"); rest != "" && strings.IndexByte(";&|\n})", rest[0]) < 0 {
				continue // iex given a script of its own: the piped string isn't it
			}
			t := line[m[4]+1 : m[5]-1]
			out = append(out, strings.TrimLeft(t, " \t\r\n"))
			out = append(out, psTexts(t, depth+1)...)
		}
	}
	// A ( that starts a group runs what is in it: a condition (if (git push) { }) or an argument
	// (Write-Output (git push)). Not one after a word, $, @ or ] (gitStart has those), nor one in quotes.
	var parens []int
	for i := 0; i < len(u); i++ {
		if u[i] == '(' && !inParen.at(i) && (i == 0 || strings.IndexByte(" \t\n;&|{}(=,!", u[i-1]) >= 0) {
			parens = append(parens, i)
		}
	}
	for _, p := range parens {
		end := p + 1 // to the next ( or ), so the texts add up to the line
		for end < len(u) && u[end] != '(' && u[end] != ')' {
			end++
		}
		// Only a group that starts like a command: a name, & or . (a call), or a path; ($ok) is a value.
		if t := strings.TrimLeft(line[p+1:end], " \t\r\n"); t != "" && (isLetter(t[0]) || strings.IndexByte("&./\\", t[0]) >= 0) {
			out = append(out, t)
		}
	}
	return out
}

// psStarts are the [start, end) of each psStart on u that starts a command: at the start, or after ; & | a newline
// { } ( or = and spaces. The regexes look for one only after such a byte: searching for psStart at every byte took
// about 15 s on a 20 MB line, past the harness's hook timeout. The { that opens a block also starts the next command
// (if ($a) { if ($b) { git push } }), so the next search starts on it.
func psStarts(u string) [][]int {
	var out [][]int
	from := 0
	m := psStartHead.FindStringSubmatchIndex(u)
	if m == nil {
		m = psStartAfter.FindStringSubmatchIndex(u)
	}
	for m != nil {
		out = append(out, []int{from + m[2], from + m[3]})
		from += m[1]
		if end := len(strings.TrimRight(u[:from], " \t")); end > 0 && strings.IndexByte(";&|\n{}(=", u[end-1]) >= 0 {
			from = end - 1
		}
		m = psStartAfter.FindStringSubmatchIndex(u[from:])
	}
	return out
}

// noComments is line with its # and <# #> comments (see unquoted) blanked whole, so a command after or around one
// starts where the regexes look for it.
func noComments(line string) string {
	if !strings.Contains(line, "#") {
		return line
	}
	b := []byte(line)
	var q byte
	var outer []byte // as in unquoted: a $( ) inside "..." is code, comments included
	var depth []int
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case q == '#':
			if c == '\n' {
				q = 0
			} else {
				b[i] = ' '
			}
		case q == '"' && c == '$' && i+1 < len(b) && b[i+1] == '(':
			outer, depth, q = append(outer, q), append(depth, 0), 0
		case q == 0 && len(outer) > 0 && c == '(':
			depth[len(depth)-1]++
		case q == 0 && len(outer) > 0 && c == ')':
			if depth[len(depth)-1]--; depth[len(depth)-1] == 0 {
				q, outer, depth = outer[len(outer)-1], outer[:len(outer)-1], depth[:len(depth)-1]
			}
		case q == '<':
			b[i] = ' '
			if c == '#' && i+1 < len(b) && b[i+1] == '>' {
				q, b[i+1] = 0, ' '
				i++
			}
		case c == '`' && q != '\'':
			i++
		case q == 0 && c == '<' && i+1 < len(b) && b[i+1] == '#':
			q, b[i], b[i+1] = '<', ' ', ' '
			i++
		case q == 0 && c == '#' && (i == 0 || strings.IndexByte(" \t\n;&|(", b[i-1]) >= 0):
			q, b[i] = '#', ' '
		case q == 0 && (c == '\'' || c == '"'):
			q = c
		case q == c:
			q = 0
		}
	}
	return string(b)
}

// noStringLines is line with each newline inside a string blanked: a line of a here-string (@'...'@) or of a
// multi-line string is text, not a command that starts there.
func noStringLines(line string) string {
	if !strings.Contains(line, "\n") {
		return line
	}
	b := []byte(line)
	var q byte
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case c == '`' && q != '\'':
			i++
		case q == 0 && (c == '\'' || c == '"'):
			q = c
		case q == c:
			q = 0
		case c == '\n' && q != 0:
			b[i] = ' '
		}
	}
	return string(b)
}

// noIdleBodies is line with the bodies of the functions it defines and doesn't call blanked (see funcBodies).
func noIdleBodies(line string) string {
	if !strings.Contains(line, "{") || !strings.Contains(line, "()") && !strings.Contains(strings.ToLower(line), "function") {
		return line // no function can be defined here
	}
	idle, _ := funcBodies(unquoted(line))
	if len(idle) == 0 {
		return line
	}
	b := []byte(line)
	for _, r := range idle {
		for i := r[0] + 1; i < r[1] && i < len(b); i++ {
			b[i] = ' '
		}
	}
	return string(b)
}

// heredoc is a Bash heredoc operator (<<EOF, <<-'EOF', <<"EOF"), not a here-string (<<<).
var heredoc = regexp.MustCompile(`(^|[^<])<<-?\s*(['"]?)([A-Za-z_]\w*)(['"]?)`)

// noHeredocs is line without the bodies of its Bash heredocs: text a command reads, not PowerShell to run. Bodies
// follow one another: with two heredocs on one command (cat <<A <<B), B's body starts after A's. A heredoc whose
// closing line isn't there is left as it is.
func noHeredocs(line string) string {
	if !strings.Contains(line, "<<") {
		return line
	}
	u := unquoted(line)
	var dropped [][2]int
	last := 0 // where the last body dropped ends
	for _, m := range heredoc.FindAllStringSubmatchIndex(u, -1) {
		if len(dropped) > 0 && inside(m[0], dropped[len(dropped)-1:]) {
			continue // in a body already dropped
		}
		p := max(m[1], last)
		nl := strings.IndexByte(line[p:], '\n')
		if nl < 0 {
			break
		}
		start, delim := p+nl+1, line[m[6]:m[7]]
		end := -1
		for i := start; i <= len(line); {
			j := strings.IndexByte(line[i:], '\n')
			if j < 0 {
				j = len(line) - i
			}
			if strings.TrimLeft(line[i:i+j], "\t") == delim {
				end = i + j
				break
			}
			i += j + 1
		}
		if end < 0 {
			continue
		}
		dropped = append(dropped, [2]int{start - 1, end}) // inside() counts from just after the first index
		last = end
	}
	var b strings.Builder
	from := 0
	for _, d := range dropped {
		b.WriteString(line[from : d[0]+1])
		from = d[1]
	}
	b.WriteString(line[from:])
	return b.String()
}

// scriptWords are the words psStart's scripts start with, in lower case.
var scriptWords = []string{"pwsh", "powershell", "iex", "invoke-expression", "cmd", "[scriptblock]::"}

func hasScriptWord(u string) bool {
	l := strings.ToLower(u)
	for _, w := range scriptWords {
		if strings.Contains(l, w) {
			return true
		}
	}
	return false
}

// commandWords adds to words each word of seg (unquoted, from one line) that starts a command, in lower case, and each
// quoted name after & or . (& 'p'). seg is changed: its strings are blanked.
func commandWords(seg []byte, words map[string]bool) {
	var q byte
	var outer []byte // as in unquoted: a $( ) inside "..." is code, so a call there counts ("$(p 1)")
	var depth []int
	var str []byte // the text of the string being read, for & 'p'
	start := 0
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		switch {
		case q == '"' && c == '$' && i+1 < len(seg) && seg[i+1] == '(':
			outer, depth, q = append(outer, q), append(depth, 0), 0
		case q == 0 && len(outer) > 0 && c == '(':
			depth[len(depth)-1]++
		case q == 0 && len(outer) > 0 && c == ')':
			if depth[len(depth)-1]--; depth[len(depth)-1] == 0 {
				q, outer, depth = outer[len(outer)-1], outer[:len(outer)-1], depth[:len(depth)-1]
			}
		case q == 0 && (c == '\'' || c == '"'):
			q, start, str, seg[i] = c, i, str[:0], ' '
		case q != 0 && c == q:
			q, seg[i] = 0, ' '
			if p := prevByte(seg, start); p == '&' || p == '.' {
				words[strings.ToLower(noScope(string(str)))] = true
			}
		case q != 0:
			str, seg[i] = append(str, c), ' '
		}
	}
	for i := 0; i < len(seg); i++ {
		if !isWordByte(seg[i]) || i > 0 && isWordByte(seg[i-1]) {
			continue
		}
		if p := prevByte(seg, i); p != 0 && strings.IndexByte(";&|\n{(.=", p) < 0 {
			continue // an argument, not a command
		}
		j := i
		for j < len(seg) && isWordByte(seg[j]) {
			j++
		}
		words[strings.ToLower(noScope(string(seg[i:j])))] = true
	}
}

// noScope is a PowerShell name without its scope: global:p, script:p, local:p and private:p are p.
func noScope(name string) string {
	if i := strings.IndexByte(name, ':'); i >= 0 {
		switch strings.ToLower(name[:i]) {
		case "global", "script", "local", "private":
			return name[i+1:]
		}
	}
	return name
}

// prevByte is the last byte of b before i that isn't a space or a tab, or 0.
func prevByte(b []byte, i int) byte {
	for i--; i >= 0; i-- {
		if b[i] != ' ' && b[i] != '\t' {
			return b[i]
		}
	}
	return 0
}

func isWordByte(c byte) bool {
	return isLetter(c) || c >= '0' && c <= '9' || c == '_' || c == '.' || c == ':' || c == '-'
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// psCommands splits the text of a PowerShell block or script into its commands, at ; | && || newlines and braces
// outside quotes: Write-Output 'a; npm install x' is one command.
// hasCallOp reports whether s has a & that may be PowerShell's call operator: one followed by a space or a tab and
// not part of &&.
func hasCallOp(s string) bool {
	for i := strings.IndexByte(s, '&'); i >= 0 && i+1 < len(s); {
		if (s[i+1] == ' ' || s[i+1] == '\t') && (i == 0 || s[i-1] != '&') {
			return true
		}
		j := strings.IndexByte(s[i+1:], '&')
		if j < 0 {
			break
		}
		i += j + 1
	}
	return false
}

// assignTo is a PowerShell assignment at the start of a command: what follows it runs.
var assignTo = regexp.MustCompile(`^\$[\w:]+\s*=\s*`)

// callOp is PowerShell's call operator and its whitespace at the start of a command.
var callOp = regexp.MustCompile(`^&[ \t]+`)

// called is what & runs, its program unquoted: & 'git' push -f runs git push -f.
func called(rest string) string {
	rest = strings.TrimSpace(rest)
	if rest != "" && (rest[0] == '\'' || rest[0] == '"') {
		if j := closingQuote(rest[1:], rest[0]); j >= 0 {
			rest = rest[1:j+1] + rest[j+2:]
		}
	}
	return rest
}

// unwrapped is what command p runs past its leading assignments and call operators, in any number and order
// ($result = terraform apply, & 'git' push, $r = & npm install), or "" when it has none.
func unwrapped(p string) string {
	out := p
	for {
		if m := assignTo.FindStringIndex(out); m != nil && m[1] < len(out) {
			out = out[m[1]:]
		} else if m := callOp.FindStringIndex(out); m != nil {
			out = called(out[m[1]:])
		} else {
			break
		}
	}
	if out == p {
		return ""
	}
	return out
}

func psCommands(text string) []string {
	parts := splitOutsideQuotes(text, psSplit)
	for _, p := range parts {
		if u := unwrapped(p); u != "" {
			parts = append(parts, u)
		}
	}
	return parts
}

// splitOutsideQuotes is text cut at each && and || and each byte of seps outside quotes (see unquoted), each part
// trimmed, empty ones dropped. A byte loop, not a regex: a regex search costs about a second on a 20 MB line.
func splitOutsideQuotes(text, seps string) []string {
	var out []string
	from := 0
	add := func(part string) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	u := unquoted(text)
	for i := 0; i < len(u); i++ {
		n := 0
		if i+1 < len(u) && (u[i] == '&' && u[i+1] == '&' || u[i] == '|' && u[i+1] == '|') {
			n = 2
		} else if strings.IndexByte(seps, u[i]) >= 0 {
			n = 1
		}
		if n > 0 {
			add(text[from:i])
			from = i + n
			i += n - 1
		}
	}
	add(text[from:])
	return out
}

// funcStart opens a function's body: function name { (PowerShell, Bash) or name() { (Bash).
var funcStart = regexp.MustCompile(`(?i:\bfunction\s+[\w:.-]+(\s*\([^)\n]*\))?|[\w.:-]+\s*\(\s*\))\s*\{`)

// emptyParens is what a name() { needs. funcBodies looks for funcStart only on a line that has it or the word function:
// the search costs seconds on a 20 MB line, past the harness's hook timeout.
var emptyParens = regexp.MustCompile(`\(\s*\)`)

// funcBodies are the [open, close] byte ranges of the function bodies on u (a line with its quoted braces blanked),
// from each body's { to the } that closes it, or to the end of the line: idle, the bodies of functions the line
// doesn't call, and called, those it does (function p { git push }; p), whose bodies run.
func funcBodies(u string) (idle, called [][2]int) {
	type def struct {
		name       string
		start, end int // the definition, from its first byte to the body's }
		body       [2]int
	}
	if !emptyParens.MatchString(u) && !strings.Contains(strings.ToLower(u), "function") {
		return nil, nil
	}
	var defs []def
	var all [][2]int
	for _, m := range funcStart.FindAllStringSubmatchIndex(u, -1) {
		if len(all) > 0 && inside(m[0], all[len(all)-1:]) { // matches come in order: only the last body can hold it
			continue // a function defined inside another one's body
		}
		end, depth := len(u), 0
		for i := m[1] - 1; i < len(u); i++ {
			if u[i] == '{' {
				depth++
			} else if u[i] == '}' {
				if depth--; depth == 0 {
					end = i
					break
				}
			}
		}
		name := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(u[m[0]:m[1]-1]), "()"))
		if f := strings.Fields(name); len(f) > 1 { // function name, function name (...)
			name = f[1]
		}
		if i := strings.IndexByte(name, '('); i >= 0 { // function p($x), p()
			name = name[:i]
		}
		name = noScope(name) // function global:p is called as p
		defs = append(defs, def{name, m[0], end, [2]int{m[1] - 1, end}})
		all = append(all, [2]int{m[1] - 1, end})
	}
	if len(defs) == 0 {
		return nil, nil
	}
	rest := []byte(u) // the line without its definitions: where a call would be
	for _, d := range defs {
		for i := d.start; i < d.end && i < len(rest); i++ {
			rest[i] = ' '
		}
	}
	words := map[string]bool{} // each word that starts a command, in lower case (PowerShell ignores case)
	commandWords(rest, words)
	// A called function's body runs, and so do the functions it calls (cycles stop at a body already read).
	read := make([]bool, len(defs))
	for more := true; more; {
		more = false
		for k, d := range defs {
			if !read[k] && words[strings.ToLower(d.name)] {
				read[k], more = true, true
				commandWords([]byte(u[d.body[0]+1:d.body[1]]), words)
			}
		}
	}
	for k, d := range defs {
		if read[k] {
			called = append(called, d.body)
		} else {
			idle = append(idle, d.body)
		}
	}
	return idle, called
}

// cursor answers inside(i, ranges) for ranges sorted and apart, asked with i that never goes down: in time linear in
// both.
type cursor struct {
	ranges [][2]int
	k      int
}

func (c *cursor) at(i int) bool {
	for c.k < len(c.ranges) && c.ranges[c.k][1] < i {
		c.k++
	}
	return c.k < len(c.ranges) && i > c.ranges[c.k][0] && i <= c.ranges[c.k][1]
}

func inside(i int, ranges [][2]int) bool {
	for _, r := range ranges {
		if i > r[0] && i <= r[1] {
			return true
		}
	}
	return false
}

// closingQuote is the index in s of the q that closes a string s is inside (a " skips ` escapes), or -1.
func closingQuote(s string, q byte) int {
	for i := 0; i < len(s); i++ {
		switch {
		case q == '"' && s[i] == '`':
			i++
		case s[i] == q && i+1 < len(s) && s[i+1] == q: // '' (or "") is one quote inside the string
			i++
		case s[i] == q:
			return i
		}
	}
	return -1
}

// colonArg is a PowerShell parameter bound to its value with a colon (-Command:"git push", -FilePath:git).
var colonArg = regexp.MustCompile(`(^|[\s;&|({])-[A-Za-z]\w*:\S`)

// noColonArgs is line with a space for the colon of each parameter bound to its value outside quotes:
// pwsh -Command:"git push" reads as pwsh -Command "git push".
func noColonArgs(line string) string {
	if !strings.Contains(line, ":") {
		return line
	}
	ms := colonArg.FindAllStringIndex(unquoted(line), -1)
	if ms == nil {
		return line
	}
	b := []byte(line)
	for _, m := range ms {
		b[m[1]-2] = ' '
	}
	return string(b)
}

// noTicks drops PowerShell's ` escapes outside quotes, where a command's name is: g`it push is git push. Inside double
// quotes, or before a separator (`;), a ` and the byte it escapes stay as they are.
func noTicks(line string) string {
	if !strings.Contains(line, "`") {
		return line
	}
	var b strings.Builder
	var q byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case c == '`' && q == 0 && (strings.HasPrefix(line[i+1:], "\n") || strings.HasPrefix(line[i+1:], "\r\n")):
			// A line continuation: the command goes on.
			if line[i+1] == '\r' {
				i++
			}
			i++
			c = ' '
		case c == '`' && q == 0 && i+1 < len(line) && strings.IndexByte(";&|{}()<\n", line[i+1]) < 0:
			i++
			c = line[i]
		case c == '`' && q != '\'' && i+1 < len(line): // in "...", or before a separator: the ` stays, so it's still text
			b.WriteByte(c)
			i++
			c = line[i]
		case q == 0 && (c == '\'' || c == '"'):
			q = c
		case q == c:
			q = 0
		}
		b.WriteByte(c)
	}
	return b.String()
}

func anyText(texts []string, re *regexp.Regexp) bool {
	for _, t := range texts {
		if re.MatchString(t) {
			return true
		}
	}
	return false
}

// unquoted blanks the separators, braces, parentheses and < inside PowerShell quotes ('...' as is, "..." with `
// escapes; a ` outside quotes escapes too), the one a ` escapes, and those inside a # comment, keeping each byte's
// place, also inside a <# ... #> comment. A $( ) inside "..." is code, as PowerShell runs it: it stays as it is.
func unquoted(line string) string {
	b := []byte(line)
	var q byte
	var outer []byte // the "..." each open $( ) inside a string returns to
	var depth []int  // the open parentheses of each of those $( )
	for i := 0; i < len(b); i++ {
		switch c := b[i]; {
		case q == '#': // a comment, to the end of its line
			if c == '\n' {
				q = 0
			} else if strings.IndexByte(";&|{}()<", c) >= 0 {
				b[i] = ' '
			}
		case q == '<': // a <# ... #> comment, blanked whole
			b[i] = ' '
			if c == '#' && i+1 < len(b) && b[i+1] == '>' {
				q = 0
				b[i+1] = ' '
				i++
			}
		case q == 0 && c == '<' && i+1 < len(b) && b[i+1] == '#':
			q = '<'
			b[i], b[i+1] = ' ', ' '
			i++
		case q == '"' && c == '$' && i+1 < len(b) && b[i+1] == '(':
			// $( ) runs even inside "...": read it as code until its ) closes.
			outer, depth, q = append(outer, q), append(depth, 0), 0
		case q == 0 && len(outer) > 0 && c == '(':
			depth[len(depth)-1]++
		case q == 0 && len(outer) > 0 && c == ')':
			if depth[len(depth)-1]--; depth[len(depth)-1] == 0 {
				q, outer, depth = outer[len(outer)-1], outer[:len(outer)-1], depth[:len(depth)-1]
			}
		case c == '`' && q != '\'':
			// The escaped byte is text: a `; doesn't end a command.
			if i++; i < len(b) && strings.IndexByte(";&|{}()<\n", b[i]) >= 0 {
				b[i] = ' '
			}
		case q == 0 && c == '#' && (i == 0 || strings.IndexByte(" \t\n;&|(", b[i-1]) >= 0):
			q = '#'
		case q == 0 && (c == '\'' || c == '"'):
			q = c
		case q == c:
			q = 0
		case q == '"' && c == '`':
			i++
		case q != 0 && strings.IndexByte(";&|{}()<\n", c) >= 0:
			b[i] = ' '
		}
	}
	return string(b)
}

// fileTools carry a file path target (file_path, notebook_path), the only tools a file_glob can match.
var fileTools = map[string]bool{"Read": true, "Write": true, "Edit": true, "NotebookEdit": true}

// FileTool reports whether tool carries a file path target: Read, Write, Edit or NotebookEdit.
func FileTool(tool string) bool { return fileTools[tool] }

// Matches reports whether this rule applies to a call by tool, against target (the extracted command or prompt).
// MatchesAnyFile reports whether r is a file rule for tool: it matches a call to some file of that tool whose name
// paws can't tell, so the call is gated, not let through.
func (r *Rule) MatchesAnyFile(tool string) bool {
	return r.fileRe != nil && fileTools[tool] && matchTool(r.Matcher.Tool, tool) && r.Event != "pre-commit" && r.Event != "pre-push"
}

// MatchesFileAt is Matches for a file call whose path, target, leads to real through symlinks: file_glob and
// command_regex each match either path, the one the agent wrote or the file the call writes.
func (r *Rule) MatchesFileAt(tool, target, real string) bool {
	if r.re != nil && !r.re.MatchString(target) && !r.re.MatchString(real) {
		return false
	}
	c := *r
	c.re = nil
	return c.Matches(tool, real) || c.Matches(tool, target)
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
	// The whole-line regexes also read the line as PowerShell would: without its ` escapes (g`it push is git push),
	// and from the start of each block it runs (psTexts leaves out heredoc bodies, which are text a command reads).
	cmds := parseLine(target)
	texts := []string{target}
	// The line without its comments (<# note #> git push) and the bodies of functions it doesn't call: what runs.
	base := noIdleBodies(noComments(target))
	if base != target {
		texts = append(texts, base)
	}
	if t := noTicks(texts[len(texts)-1]); t != texts[len(texts)-1] {
		texts = append(texts, t)
	}
	if t := noColonArgs(texts[len(texts)-1]); t != texts[len(texts)-1] {
		texts = append(texts, t)
	}
	for _, t := range texts { // & npm install runs npm install
		if m := callOp.FindStringIndex(strings.TrimLeft(t, " \t")); m != nil {
			texts = append(texts, called(strings.TrimLeft(t, " \t")[m[1]:]))
		}
	}
	lines := len(texts) // the whole-line variants: as written, without comments, without ` escapes or a leading &
	for k, t := range texts {
		if k == 0 && base != target {
			continue // psTexts reads past comments and idle bodies itself: base gives the same texts
		}
		for _, b := range psTexts(t, 0) {
			texts = append(texts, b)
			texts = append(texts, psCommands(b)...) // each command in it, for a rule's ^ anchor
		}
	}
	if strings.Contains(base, "$") && strings.Contains(base, "=") || hasCallOp(base) { // what $r = ... or & ... runs
		for _, p := range splitOutsideQuotes(noHeredocs(base), psSplit) {
			if u := unwrapped(p); u != "" {
				texts = append(texts, u)
			}
		}
	}
	if r.re != nil && !anyText(texts, r.re) && !anyCommand(cmds, func(c command) bool {
		return anyText(c.texts, r.re)
	}) {
		return false
	}
	// Start-Process's regexes are slow on a long line, so they run only on a line that names it (also as
	// Start-Pro`cess, which noTicks reads as Start-Process).
	proc := false
	for _, t := range texts[:lines] {
		l := strings.ToLower(t)
		proc = proc || strings.Contains(l, "start") || strings.Contains(l, "saps")
	}
	// The git events read only what runs: not a comment (echo done # ; git push) nor the body of a function the line
	// doesn't call (function f { x; git push }). A rule's own regex above sees the line as written too.
	// Nor a line inside a string (a here-string's): each text the git events read has those newlines blanked.
	var git []string
	for k, t := range texts {
		if k == 0 && base != target {
			continue
		}
		git = append(git, noStringLines(t))
	}
	switch r.Event {
	case "pre-commit":
		return anyText(git, gitCommitRe) || proc && anyText(git, gitCommitProcRe) || anyCommand(cmds, func(c command) bool {
			sub := gitSubcommand(c.words)
			return sub == "commit" || sub == "commit-tree"
		})
	case "pre-push":
		return anyText(git, gitPushRe) || proc && anyText(git, gitPushProcRe) || anyCommand(cmds, func(c command) bool { return gitSubcommand(c.words) == "push" })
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
