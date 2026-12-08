package rule

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// A Bash line is split into the simple commands the shell would run, and a rule's command_regex is also matched
// against each one: `cd web && npm install x` holds `npm install x`, and `bash -c "git push"`, `sudo git push` and
// `echo "git push" | sh` each hold `git push`. Matching only adds: what the whole-line regexes matched before still
// matches. A line, or a script it runs, that doesn't parse adds nothing.

// command is one simple command.
type command struct {
	words []string // quotes removed and wrappers (sudo, env, ...) dropped, as the program receives them
	texts []string // what a command_regex sees: the command as written, and without its wrappers
}

var shells = map[string]bool{"bash": true, "sh": true, "zsh": true, "dash": true, "ksh": true, "ash": true, "mksh": true}

const (
	maxNesting     = 8        // bash -c inside eval inside bash -c ...
	maxScriptBytes = 64 << 10 // nested script text one line may parse
	maxFuncWalks   = 64       // function bodies one line may read
)

// splitCache holds the last lines read: the gate checks every rule against the same line, and paws scan does the
// same on several goroutines at once, each with its own line. The parse runs outside the lock, so no caller waits
// for another's.
var splitCache struct {
	sync.Mutex
	next    int
	entries [splitCacheSize]struct {
		line string
		cmds []command
	}
}

const splitCacheSize = 64

func parseLine(line string) []command {
	splitCache.Lock()
	for _, e := range splitCache.entries {
		if e.cmds != nil && e.line == line {
			splitCache.Unlock()
			return e.cmds
		}
	}
	splitCache.Unlock()
	sp := &splitter{cmds: []command{}, walked: map[funcWalk]bool{}, budget: maxScriptBytes, walks: maxFuncWalks}
	sp.split(line, 0, map[string][]*syntax.Stmt{})
	splitCache.Lock()
	e := &splitCache.entries[splitCache.next]
	e.line, e.cmds = line, sp.cmds
	splitCache.next = (splitCache.next + 1) % splitCacheSize
	splitCache.Unlock()
	return sp.cmds
}

// splitter collects the commands of one line and of the scripts it runs.
type splitter struct {
	cmds   []command
	walked map[funcWalk]bool // function bodies already read, and with how many definitions known
	defs   int               // function definitions seen so far on the line
	budget int               // nested script bytes still allowed
	walks  int               // function body reads still allowed
}

// funcWalk is a body read with defs definitions known: once a function it calls is redefined, a call reads it again.
type funcWalk struct {
	body *syntax.Stmt
	defs int
}

// split adds a script's commands. funcs holds the functions of the shell it runs in: eval shares its caller's, a new
// shell starts with none. It reports whether the script parsed.
func (sp *splitter) split(script string, depth int, funcs map[string][]*syntax.Stmt) bool {
	f, err := parseShell(script)
	if err != nil {
		return false
	}
	sp.walk(f, depth, funcs)
	return true
}

// parseShell parses a script as bash, else as zsh: macOS runs an agent's commands in zsh, its default shell, which
// takes lines bash refuses and runs them, such as an anonymous function (() { git push }) or { git push } with no ;
// before the }. The zsh parser is the library's newer one: a panic in it counts as a line that doesn't parse.
func parseShell(script string) (f *syntax.File, err error) {
	f, err = syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(script), "")
	if err == nil {
		return f, nil
	}
	defer func() {
		if recover() != nil {
			f = nil
		}
	}()
	if zf, zerr := syntax.NewParser(syntax.Variant(syntax.LangZsh)).Parse(strings.NewReader(script), ""); zerr == nil {
		return zf, nil
	}
	return nil, err
}

// nested splits a script the line runs (bash -c, eval, a heredoc or pipe into a shell). Its whole text is one more
// text to match, so a rule spanning commands (`curl x | sh`) sees it too.
func (sp *splitter) nested(script string, depth int, funcs map[string][]*syntax.Stmt) {
	if script == "" || depth >= maxNesting || len(script) > sp.budget {
		return // the whole-line regexes still apply
	}
	sp.budget -= len(script)
	if funcs == nil {
		funcs = map[string][]*syntax.Stmt{}
	}
	if sp.split(script, depth+1, funcs) {
		sp.cmds = append(sp.cmds, command{texts: []string{script}})
	}
}

func (sp *splitter) walk(node syntax.Node, depth int, funcs map[string][]*syntax.Stmt) {
	syntax.Walk(node, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.FuncDecl:
			// Defining a function runs nothing: its body counts where the line calls it. A name keeps every body
			// given to it, since a definition inside if or case may not run. zsh can name several at once, and its
			// anonymous function (() git push) runs where it stands, so that body is read as run.
			names := n.Names
			if n.Name != nil {
				names = []*syntax.Lit{n.Name}
			}
			if len(names) == 0 {
				return true
			}
			for _, name := range names {
				funcs[name.Value] = append(funcs[name.Value], n.Body)
			}
			sp.defs++
			return false
		case *syntax.BinaryCmd:
			if n.Op == syntax.Pipe || n.Op == syntax.PipeAll {
				// echo "git push" | sh: a shell reading stdin runs what the stage before it prints.
				if next := pipeEnd(n.Y, false); readsStdin(shellWords(next)) {
					if out, ok := printed(pipeEnd(n.X, true)); ok {
						sp.nested(out, depth, nil)
					}
				}
			}
		case *syntax.Stmt:
			sp.stmt(n, depth, funcs)
		}
		return true
	})
}

func (sp *splitter) stmt(st *syntax.Stmt, depth int, funcs map[string][]*syntax.Stmt) {
	// Redirections stay on the command's text ("python - <<'PY'", "cmd >log"): some triggers name them.
	var redirs []string
	for _, r := range st.Redirs {
		if r.Word != nil {
			redirs = append(redirs, r.Op.String()+wordString(r.Word))
		}
	}
	switch cmd := st.Cmd.(type) {
	case *syntax.DeclClause: // export X=1, declare, local, readonly
		words := []string{cmd.Variant.Value}
		for _, a := range cmd.Args {
			words = append(words, source(a))
		}
		sp.cmds = append(sp.cmds, command{words: words, texts: []string{commandText(words, redirs)}})
	case *syntax.CallExpr:
		var assigns []string
		for _, a := range cmd.Assigns {
			assigns = append(assigns, source(a))
		}
		words := callWords(cmd)
		if len(words) == 0 {
			if len(assigns) > 0 {
				sp.cmds = append(sp.cmds, command{texts: []string{strings.Join(assigns, " ")}})
			}
			return
		}
		bare := stripWrappers(words)
		sp.runs(st, bare, depth, funcs)
		text := commandText(words, redirs)
		c := command{words: bare, texts: []string{text}}
		if len(bare) > 0 && (len(bare) < len(words) || bare[0] != words[0]) { // nohup git push, =git push
			c.texts = append(c.texts, commandText(bare, redirs))
		}
		if len(assigns) > 0 { // HUSKY=0 git commit: a trigger may name the variable
			c.texts = append(c.texts, strings.Join(assigns, " ")+" "+text)
		}
		sp.cmds = append(sp.cmds, c)
	}
}

// runs splits the script a command runs: bash -c, a heredoc or here-string fed to a shell, eval, or the body of a
// function it calls.
func (sp *splitter) runs(st *syntax.Stmt, words []string, depth int, funcs map[string][]*syntax.Stmt) {
	if len(words) == 0 {
		return
	}
	switch name := progName(words[0]); {
	case shells[name]:
		script, isC, stdin := shellArgs(words[1:])
		switch {
		case isC:
			sp.nested(script, depth, nil)
		case stdin: // bash <<EOF, bash <<< 'git push'
			if out, ok := stdinText(st); ok {
				sp.nested(out, depth, nil)
			}
		}
	case name == "eval": // eval runs in this shell, with its functions
		args := words[1:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		sp.nested(strings.Join(args, " "), depth, funcs)
	case depth < maxNesting:
		for _, body := range funcs[words[0]] {
			if k := (funcWalk{body, sp.defs}); !sp.walked[k] && sp.walks > 0 {
				sp.walked[k] = true
				sp.walks--
				sp.walk(body, depth+1, funcs)
			}
		}
	}
}

// pipeEnd is the last (or first) command on one side of a pipe: a | b | c nests as pipes within pipes.
func pipeEnd(st *syntax.Stmt, last bool) *syntax.Stmt {
	for {
		b, ok := st.Cmd.(*syntax.BinaryCmd)
		if !ok || (b.Op != syntax.Pipe && b.Op != syntax.PipeAll) {
			return st
		}
		if last {
			st = b.Y
		} else {
			st = b.X
		}
	}
}

var echoFlags = regexp.MustCompile(`^-[neE]+$`)

// printed is what st prints when the line shows it: echo's arguments, or what cat copies from its heredoc or
// here-string (cat <<EOF). Escapes are left as written.
func printed(st *syntax.Stmt) (string, bool) {
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok {
		return "", false
	}
	w := stripWrappers(callWords(call))
	if len(w) == 0 {
		return "", false
	}
	args := w[1:]
	switch path.Base(w[0]) {
	case "echo":
		for len(args) > 0 && echoFlags.MatchString(args[0]) {
			args = args[1:]
		}
		return strings.Join(args, " "), true
	case "printf": // what printf prints: its format applied to the arguments (printf '%s\n' 'git push')
		if len(args) > 0 && args[0] == "--" { // after --, a format that starts with - is printed
			args = args[1:]
		} else if len(args) > 0 && strings.HasPrefix(args[0], "-") { // printf -v var assigns, prints nothing
			return "", false
		}
		if len(args) == 0 {
			return "", false
		}
		return printfOutput(args[0], args[1:]), true
	case "cat": // with no file operands, cat prints its stdin
		for _, a := range args {
			if !strings.HasPrefix(a, "-") {
				return "", false
			}
		}
		return stdinText(st)
	}
	return "", false
}

// printfOutput is what printf prints for format and args: the format's escapes read and each % conversion filled
// from the next argument (cut to its precision, %q quoted for the shell), the format reused while arguments
// remain, as bash and zsh do. Padding to a width is one space: as many spaces split the words the same way.
func printfOutput(format string, args []string) string {
	var out strings.Builder
	all, positional := args, false
	for {
		used := 0
		next := func() string {
			if len(args) == 0 {
				return ""
			}
			a := args[0]
			args, used = args[1:], used+1
			return a
		}
		for i := 0; i < len(format); i++ {
			if out.Len() > maxScriptBytes {
				return printfTooLong(out.String(), format, all)
			}
			switch c := format[i]; {
			case c == '\\' && strings.HasPrefix(format[i+1:], "c"): // zsh stops printing here, bash prints \c: read both
				out.WriteByte('\n')
				i++
			case c == '\\':
				r, n := printfEscape(format[i+1:], false)
				out.WriteString(r)
				i += n
			case c == '%' && i+1 < len(format) && format[i+1] == '%':
				out.WriteByte('%')
				i++
			case c == '%':
				j, width, prec, left, zero := i+1, 0, -1, false, false
				alt, sign := false, "" // the # flag, and the + or space flag's sign for a positive %d
				a, taken := "", false
				if m := printfPosition.FindString(format[j:]); m != "" { // zsh's %2$s: argument 2
					if n, _ := strconv.Atoi(m[:len(m)-1]); n <= len(all) {
						a = all[n-1]
					}
					j, taken, positional = j+len(m), true, true
				}
				for j < len(format) && strings.IndexByte("-+ #0", format[j]) >= 0 {
					left, zero, alt = left || format[j] == '-', zero || format[j] == '0', alt || format[j] == '#'
					if format[j] == '+' || format[j] == ' ' && sign == "" {
						sign = string(format[j])
					}
					j++
				}
				for j < len(format) && (format[j] >= '0' && format[j] <= '9' || format[j] == '*') {
					if format[j] == '*' {
						width, _ = strconv.Atoi(next())
						if width < 0 { // a negative * width is the - flag
							left, width = true, -max(width, -1<<20)
						}
					} else {
						width = min(width*10+int(format[j]-'0'), 1<<20)
					}
					j++
				}
				if j < len(format) && format[j] == '.' {
					j, prec = j+1, 0
					for j < len(format) && (format[j] >= '0' && format[j] <= '9' || format[j] == '*') {
						if format[j] == '*' {
							prec, _ = strconv.Atoi(next())
						} else {
							prec = prec*10 + int(format[j]-'0')
						}
						j++
					}
				}
				for j < len(format) && strings.IndexByte("hjlLtz", format[j]) >= 0 { // length modifiers: %ls is %s
					j++
				}
				if j >= len(format) {
					out.WriteString(format[i:])
					i = j
					break
				}
				if !taken {
					a = next()
				}
				stop, prefix := false, "" // prefix: a number's sign and 0x, which zero padding goes after
				switch format[j] {
				case 'b':
					a, stop = printfEscapes(a, true)
				case 'c':
					a = a[:min(len(a), 1)]
				case 'q':
					if q, err := syntax.Quote(a, syntax.LangBash); err == nil {
						a = q
					}
				case 'd', 'i', 'u', 'o', 'x', 'X': // printf 'chmod %o' 511 prints 777
					n := printfNumber(a)
					base := 10
					switch format[j] {
					case 'o':
						base = 8
					case 'x', 'X':
						base = 16
					}
					digits := strconv.FormatInt(n, base)
					if n < 0 {
						prefix, digits = "-", digits[1:]
					} else if format[j] == 'd' || format[j] == 'i' {
						prefix = sign // %+d 1 prints +1
					}
					if prec > len(digits) { // %.4d 777 prints 0777
						digits = strings.Repeat("0", min(prec, maxScriptBytes)-len(digits)) + digits
					}
					switch {
					case alt && format[j] == 'o' && digits[0] != '0': // %#o 511 prints 0777
						digits = "0" + digits
					case alt && n != 0 && format[j] != 'o' && base == 16: // %#x 255 prints 0xff
						prefix += "0" + string(format[j])
					}
					a = prefix + digits
					if format[j] == 'X' {
						a = strings.ToUpper(a)
					}
				}
				if prec >= 0 && prec < len(a) && strings.IndexByte("sb", format[j]) >= 0 {
					a = a[:prec]
				}
				pad := ""
				if width > len(a) { // one space splits words as any padding does; %05d's zeros are part of the number
					pad = " "
					if zero && !left && prec < 0 && strings.IndexByte("diuoxX", format[j]) >= 0 { // a precision turns 0 off
						pad = strings.Repeat("0", max(min(width, maxScriptBytes)-len(a), 0))
						a, pad = a[:len(prefix)]+pad+a[len(prefix):], "" // %#06x 255 prints 0x00ff
					}
				}
				if left {
					a += pad
				} else {
					a = pad + a
				}
				out.WriteString(a)
				if stop { // %b's \c: no more output
					return out.String()
				}
				i = j
			default:
				out.WriteByte(c)
			}
		}
		if out.Len() > maxScriptBytes {
			return printfTooLong(out.String(), format, all)
		}
		if used == 0 || len(args) == 0 || positional {
			return out.String()
		}
	}
}

// printfTooLong is what is read of printf output too long to parse as a nested script: its start, cut at a line,
// then the format split at its conversions and each argument (its two ends if long), a line each, so a command
// in any of them is still seen.
// printfNumber is a numeric argument as printf reads it: 0x1ff, 0777, 511, or a quote and a character ('A is 65, in a
// UTF-8 locale 'ǿ is 511). Past the number, bash 5 reports "invalid number" and still prints what it read (777abc
// prints 777), so the rest is dropped as there. No digits at all is 0.
func printfNumber(a string) int64 {
	if a != "" && (a[0] == '\'' || a[0] == '"') {
		r, _ := utf8.DecodeRuneInString(a[1:])
		if len(a) == 1 {
			r = 0
		}
		return int64(r)
	}
	a = strings.TrimLeft(a, " \t\n")
	neg := strings.HasPrefix(a, "-")
	if neg || strings.HasPrefix(a, "+") {
		a = a[1:]
	}
	base := 10
	switch {
	case len(a) > 2 && (a[:2] == "0x" || a[:2] == "0X") && strings.IndexByte("0123456789abcdefABCDEF", a[2]) >= 0:
		base, a = 16, a[2:]
	case strings.HasPrefix(a, "0"):
		base = 8
	}
	end := 0
	for end < len(a) && strings.IndexByte("0123456789abcdef"[:base], lower(a[end])) >= 0 {
		end++
	}
	n, _ := strconv.ParseInt(a[:end], base, 64) // too large: ParseInt's limit, as strtol's
	if neg {
		n = -n
	}
	return n
}

// lower is an ASCII letter in lower case.
func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

func printfTooLong(out, format string, args []string) string {
	f, _ := printfEscapes(format, false)
	parts := []string{printfConversion.ReplaceAllString(f, "\n")}
	for _, a := range args {
		if len(a) > 4<<10 {
			a = a[:2<<10] + "\n" + a[len(a)-2<<10:]
		}
		parts = append(parts, a)
	}
	rest := "\n" + strings.Join(parts, "\n")
	keep := max(maxScriptBytes-len(rest), 0)
	if keep < len(out) {
		out = out[:keep]
		if nl := strings.LastIndexByte(out, '\n'); nl >= 0 {
			out = out[:nl]
		}
	}
	return out + rest
}

var printfConversion = regexp.MustCompile(`%([1-9][0-9]*\$)?[-+ #0]*[0-9*]*(\.[0-9*]*)?[hjlLtz]*[a-zA-Z]`)

// printfEscapes reads every backslash escape in s, as %b (inB) or a format does; stop: %b's \c, which ends
// printf's output.
func printfEscapes(s string, inB bool) (_ string, stop bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if inB && strings.HasPrefix(s[i+1:], "c") {
			return b.String(), true
		}
		r, n := printfEscape(s[i+1:], inB)
		b.WriteString(r)
		i += n
	}
	return b.String(), false
}

var printfPosition = regexp.MustCompile(`^[1-9][0-9]*\$`)

// printfEscape reads one backslash escape from s, the text after the backslash: what it prints and how many bytes
// of s it used. inB: %b's octal escapes are \0NNN, the format's \NNN.
func printfEscape(s string, inB bool) (string, int) {
	if s == "" {
		return `\`, 0
	}
	if r, ok := map[byte]string{'n': "\n", 't': "\t", 'r': "\r", 'a': "\a", 'b': "\b", 'f': "\f", 'v': "\v",
		'e': "\x1b", 'E': "\x1b", '\\': `\`, '"': `"`, '\'': "'"}[s[0]]; ok {
		return r, 1
	}
	const hex = "0123456789abcdefABCDEF"
	digits, base, start, most := "01234567", 8, 0, 3
	switch {
	case s[0] == 'x':
		digits, base, start, most = hex, 16, 1, 2
	case s[0] == 'u' || s[0] == 'U': // \uHHHH, \UHHHHHHHH: a code point, written as UTF-8
		end, last := 1, 5
		if s[0] == 'U' {
			last = 9
		}
		for end < len(s) && end < last && strings.IndexByte(hex, s[end]) >= 0 {
			end++
		}
		if end == 1 {
			return `\` + s[:1], 1
		}
		v, _ := strconv.ParseUint(s[1:end], 16, 32)
		return string(rune(v)), end
	case s[0] == '0' && inB:
		start = 1
	case s[0] < '0' || s[0] > '7':
		return `\` + s[:1], 1
	}
	end := start
	for end < len(s) && end-start < most && strings.IndexByte(digits, s[end]) >= 0 {
		end++
	}
	if end == start {
		return `\` + s[:end], end
	}
	v, _ := strconv.ParseUint(s[start:end], base, 32)
	return string([]byte{byte(v)}), end // \440 wraps to a space, as in bash
}

// stdinText is the heredoc or here-string a command reads on stdin.
func stdinText(st *syntax.Stmt) (string, bool) {
	for _, r := range st.Redirs {
		switch {
		case (r.Op == syntax.Hdoc || r.Op == syntax.DashHdoc) && r.Hdoc != nil:
			var b strings.Builder
			for _, p := range r.Hdoc.Parts {
				if l, ok := p.(*syntax.Lit); ok {
					b.WriteString(l.Value)
				} else {
					b.WriteString(source(p))
				}
			}
			return b.String(), true
		case r.Op == syntax.WordHdoc && r.Word != nil:
			return wordString(r.Word), true
		}
	}
	return "", false
}

// shellWords is the words of st after any wrapper, when st is a shell.
func shellWords(st *syntax.Stmt) []string {
	call, ok := st.Cmd.(*syntax.CallExpr)
	if !ok {
		return nil
	}
	if w := stripWrappers(callWords(call)); len(w) > 0 && shells[progName(w[0])] {
		return w
	}
	return nil
}

// readsStdin reports whether a shell command (words from shellWords) runs the script on its stdin.
func readsStdin(words []string) bool {
	if len(words) == 0 {
		return false
	}
	_, _, stdin := shellArgs(words[1:])
	return stdin
}

// shellArgs reads a shell's arguments as bash does: short flags combine (-euo pipefail -c), -o and -O take the next
// word, and -c runs the first operand as the script. Without -c, the shell runs its stdin when it is given no script
// file, or -s.
func shellArgs(args []string) (script string, isC, stdin bool) {
	s := false
	i := 0
loop:
	for ; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-" || a == "--": // the options end
			i++
			break loop
		case a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
			for _, ch := range a[1:] {
				switch ch {
				case 'c':
					isC = true
				case 's':
					s = true
				case 'o', 'O':
					i++ // -o pipefail
				}
			}
		default:
			break loop
		}
	}
	if isC {
		if i < len(args) {
			return args[i], true, false
		}
		return "", true, false
	}
	return "", false, s || i >= len(args)
}

// wrapper is a command that runs the rest of its words as a command, and its flags that take a value: short letters,
// and long names (which take the next word unless written with =).
type wrapper struct {
	short string
	long  []string
}

var wrappers = map[string]wrapper{
	"sudo":    {"aCcDghpRrTtUu", []string{"--user", "--group", "--chdir", "--chroot", "--host", "--prompt", "--role", "--type", "--other-user", "--close-from", "--command-timeout", "--auth-type", "--login-class"}},
	"doas":    {"aCu", nil},
	"env":     {"CPSu", []string{"--chdir", "--unset", "--split-string"}},
	"command": {}, "builtin": {}, "exec": {"a", nil}, "nohup": {}, "setsid": {},
	"noglob": {}, "nocorrect": {}, "-": {}, "repeat": {}, // zsh's precommand modifiers, and its repeat N loop
	"nice":    {"n", []string{"--adjustment"}},
	"timeout": {"ks", []string{"--kill-after", "--signal"}},
	"stdbuf":  {"eio", []string{"--error", "--input", "--output"}},
	"time":    {"fo", []string{"--format", "--output"}}, // the time program; the time keyword parses as such
	"xargs":   {"adEIJLnPRsS", []string{"--arg-file", "--delimiter", "--max-args", "--max-procs", "--max-chars", "--process-slot-var"}},
	// macOS: caffeinate -i git push, arch -arm64 git push
	"caffeinate": {"tw", nil}, "arch": {}, // stripWrappers reads arch's options itself
}

var assignWord = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// stripWrappers drops leading wrappers with their flags, flag values and VAR=value words: `sudo -u deploy git push`
// runs git push.
func stripWrappers(w []string) []string {
	for len(w) > 0 {
		if len(w[0]) > 1 && w[0][0] == '=' { // zsh runs =git as git's full path
			w = append([]string{w[0][1:]}, w[1:]...)
		}
		name := path.Base(w[0])
		wr, ok := wrappers[name]
		if !ok {
			return w
		}
		rest := w[1:]
		if name == "arch" { // arch's options: -arch NAME, -e VAR=VALUE, -d VAR, -NAME (-arm64, -x86_64, -arm64e), -32, -64, -c
			for len(rest) > 0 && strings.HasPrefix(rest[0], "-") && rest[0] != "--" {
				n := 1
				if (rest[0] == "-arch" || rest[0] == "-e" || rest[0] == "-d") && len(rest) > 1 {
					n = 2
				}
				rest = rest[n:]
			}
		}
		w = skipFlags(rest, wr.short, wr.long...)
		for len(w) > 0 && assignWord.MatchString(w[0]) {
			w = w[1:]
		}
		if (name == "timeout" || name == "repeat") && len(w) > 0 { // timeout 30 git push, repeat 3 git push
			w = w[1:]
		}
		if name == "repeat" && len(w) > 0 && w[0] == "{" { // bash reads zsh's repeat 3 { git push; ... } as words up to the first ;
			w = w[1:]
			if len(w) > 0 && w[len(w)-1] == "}" {
				w = w[:len(w)-1]
			}
		}
	}
	return w
}

// skipFlags drops leading flags. In a cluster of short flags (-iu), a letter in shortValue takes a value: the rest of
// the word when there is one (-uroot), else the next word (-iu deploy). -- ends the flags.
func skipFlags(w []string, shortValue string, longValue ...string) []string {
	for len(w) > 0 && strings.HasPrefix(w[0], "-") && w[0] != "-" {
		a := w[0]
		w = w[1:]
		switch {
		case a == "--":
			return w
		case strings.HasPrefix(a, "--"):
			if !strings.Contains(a, "=") && len(w) > 0 {
				for _, f := range longValue {
					if a == f {
						w = w[1:]
						break
					}
				}
			}
		default:
			for i := 1; i < len(a); i++ {
				if strings.IndexByte(shortValue, a[i]) >= 0 {
					if i == len(a)-1 && len(w) > 0 {
						w = w[1:]
					}
					break
				}
			}
		}
	}
	return w
}

// progName is the program a command word runs, as the shell parser sees it: its base name, after a / or a Windows \,
// in lower case and without Windows' .exe, so C:\Program Files\Git\bin\BASH.EXE is bash (Windows ignores case).
func progName(w string) string {
	w = strings.ToLower(w[strings.LastIndexAny(w, `/\`)+1:])
	if len(w) > 4 && strings.EqualFold(w[len(w)-4:], ".exe") {
		w = w[:len(w)-4]
	}
	return w
}

// gitSubcommand is the subcommand of a git command ("commit" for `git -C repo -c a=b commit -m x`), or "". On Windows
// git is git.exe, in any case, and its path may use backslashes.
func gitSubcommand(words []string) string {
	if len(words) == 0 || progName(words[0]) != "git" {
		return ""
	}
	for i := 1; i < len(words); i++ {
		switch a := words[i]; {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" || a == "--namespace" ||
			a == "--exec-path" || a == "--config-env" || a == "--super-prefix":
			i++
		case strings.HasPrefix(a, "-"):
		default:
			return a
		}
	}
	return ""
}

// commandText is what a command_regex sees for one command: its words and redirections joined by spaces.
func commandText(words, redirs []string) string {
	return strings.Join(slices.Concat(words, redirs), " ")
}

func callWords(call *syntax.CallExpr) []string {
	words := make([]string, len(call.Args))
	for i, w := range call.Args {
		words[i] = wordString(w)
	}
	return words
}

// wordString is a word as the command sees it, quotes removed; an expansion ($VAR, $(cmd)) stays as its source text.
func wordString(w *syntax.Word) string {
	var b strings.Builder
	for _, p := range w.Parts {
		writePart(&b, p, false)
	}
	return b.String()
}

// writePart writes one part of a word; inDouble is whether it sits inside double quotes, where a backslash escapes
// only $ ` " \ and a newline. Outside quotes a backslash escapes any character (\git is git).
func writePart(b *strings.Builder, p syntax.WordPart, inDouble bool) {
	switch p := p.(type) {
	case *syntax.Lit:
		b.WriteString(unbackslash(p.Value, inDouble))
	case *syntax.SglQuoted:
		if p.Dollar { // $'git\tpush': the library decodes the escapes as bash does
			if s, err := expand.Literal(nil, &syntax.Word{Parts: []syntax.WordPart{p}}); err == nil {
				b.WriteString(s)
				return
			}
		}
		b.WriteString(p.Value)
	case *syntax.DblQuoted:
		for _, q := range p.Parts {
			writePart(b, q, true)
		}
	default:
		b.WriteString(source(p))
	}
}

func unbackslash(s string, inDouble bool) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (!inDouble || strings.IndexByte("$`\"\\\n", s[i+1]) >= 0) {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// source is a node's text as written.
func source(n syntax.Node) string {
	var b strings.Builder
	syntax.NewPrinter().Print(&b, n)
	return b.String()
}

// Commands is what a Bash line runs, one simple command each, as an expect check sees them (call.commands): the
// words with quotes removed and wrappers (sudo, env, ...) dropped, joined by spaces. Text a command only reads is
// not a command: a heredoc into cat or python, a commit message, an echo's quoted argument. A script a shell runs is
// (bash -c '...', a heredoc into sh, eval), and so is a function's body where the line calls it.
// Each command is one the line may run: which side of && or || ran isn't known here. A line that doesn't
// parse (one cut short mid-heredoc, say) is split at &&, ||, ;, | and newlines outside quotes instead, as written.
func Commands(line string) []string {
	var out []string
	for _, c := range parseLine(line) {
		if len(c.words) > 0 {
			out = append(out, strings.Join(c.words, " "))
		}
	}
	lines := []string{line}
	if len(out) == 0 && !parses(line) {
		// Not Bash, so maybe PowerShell, where ` escapes a character: g`it push runs git push.
		if t := noTicks(line); t != line {
			lines = append(lines, t)
		}
		for _, l := range lines {
			for _, part := range splitOutsideQuotes(l, roughSplit) {
				if part = strings.TrimLeft(part, "( "); part != "" && !slices.Contains(out, part) {
					out = append(out, part)
				}
			}
		}
	}
	// PowerShell's call operator runs what follows it (& git push runs git push), and so does an assignment
	// ($out = git push -f).
	for _, c := range out {
		if u := unwrapped(c); u != "" && !slices.Contains(out, u) {
			out = append(out, u)
		}
	}
	// PowerShell runs the commands of its blocks and scripts (if ($ok) { git push }, pwsh -Command "..."), which the
	// Bash parser can't see into. A line that runs nothing (a function it never calls, a comment) still runs nothing.
	var texts []string
	for _, l := range lines {
		texts = append(texts, psTexts(l, 0)...)
	}
	for _, t := range texts {
		for _, part := range psCommands(t) {
			if !slices.Contains(out, part) {
				out = append(out, part)
			}
		}
	}
	return out
}

func parses(line string) bool {
	_, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(line), "")
	return err == nil
}

// The bytes splitOutsideQuotes cuts a line at, besides && and ||.
const (
	roughSplit = ";|\n"
	psSplit    = ";|\n}" // not {: each block has its own text, and { git push } alone is a value
)
