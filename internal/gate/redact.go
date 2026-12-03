package gate

import (
	"regexp"
	"unicode/utf8"
)

// A value as a shell command spells it: one shell word, so quoted parts it runs into (abc"def ghi") belong to it and a
// \" inside double quotes doesn't close them. Inside an outer sh -c "...", a value quoted as \"two words\" is one
// word too. A quote that never closes is left alone, since it may close an outer string (sh -c "export TOKEN=x"). An
// already masked value stays as it is.
// wordRest is the rest of a shell word after one of its parts: more quoted or plain parts the shell joins to it.
const wordRest = `(?:'[^']*'|"(?:[^"\\]|\\.)*"|\\.|[^\s'"\\])*`

const val = `(?:(?:\\"(?:[^"\\]|\\[^"])*\\"|'[^']*'|"(?:[^"\\]|\\.)*"|\\.|[^\s'"\\])+)`

// Names that mark a header, YAML or JSON key as holding a secret.
const (
	headerName = `[\w-]*(?:auth|token|key|cookie|secret|passw|credential)[\w-]*`
	keyName    = `[\w.-]*(?:passw|secret|token|api[-_]?key|apikey|access[-_]?key|private[-_]?key|credential|cookie)[\w.-]*`
	jsonName   = `[\w.-]*(?:passw|secret|token|api[-_]?key|apikey|access[-_]?key|private[-_]?key|credential|cookie|auth)[\w.-]*`
)

// redactPatterns catch the shapes credentials take in a shell command that the gitleaks rules (gitleaks.go) do not:
// flag/env-var assignments whose name signals a secret, passwords given to CLI flags, connection-string passwords,
// auth headers, JSON and YAML keys, query parameters and private key blocks. They run before the gitleaks rules.
// Heuristic, not a guarantee: a secret in an unrecognized shape still gets logged raw. Where a pattern has a group,
// the name before the value stays visible.
var redactPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(-----BEGIN[ A-Z0-9_-]{0,100}PRIVATE KEY(?: BLOCK)?-----)[\s\S]*?(-----END[ A-Z0-9_-]{0,100}PRIVATE KEY(?: BLOCK)?-----|\z)`), "${1}***${2}"},
	{regexp.MustCompile(`(?i)(--?(?:password|passwd|pwd|token|secret|api[-_]?key|access[-_]?key)(?:=|[ \t]+))` + val), "${1}***"},
	{regexp.MustCompile(`(\s--key(?:=|[ \t]+))` + val), "${1}***"},
	{regexp.MustCompile(`(?i)\b((?:[A-Z0-9_]*(?:PASSWORD|PASSWD|SECRET|TOKEN|API_?KEY|ACCESS_KEY|PRIVATE_KEY|CREDENTIALS?|CREDS)[A-Z0-9_]*|[A-Z0-9_]*_(?:PASS|PWD|KEY|AUTH)|PASS)=)` + val), "${1}***"},
	{regexp.MustCompile(`(?i)((?:password|passwd|secret|token|api[_-]?key|credentials?)=)` + val), "${1}***"},
	{regexp.MustCompile(`(?i)([?&][\w.-]*(?:key|token|secret|sig|passw|auth|credential)[\w.-]*=)[^&\s'"#]+`), "${1}***"},
	// The password runs to the URL's last @: it may hold @, : or / itself (a:p@ss:x@host, oauth2:abc/def@gitlab.com), and
	// the host after it can be any name or address. An @ later in the URL's path masks the host too: more than the
	// password goes, never less.
	{regexp.MustCompile(`(://[^:/@\s'"]+:)[^\s'"]*(@)`), "${1}***${2}"},
	// curl -u user:pass, --user=user:pass: the user stays.
	// A quoted password runs on through any quoted or plain part the shell joins to it ('admin:abc'"def ghi").
	{regexp.MustCompile(`((?:^|\s)(?:-u|--user)(?:=|\s*)'[^:'\n]*:)[^']*(?:'` + wordRest + `)?`), "${1}***'"},
	{regexp.MustCompile(`((?:^|\s)(?:-u|--user)(?:=|\s*)"[^:"\n]*:)(?:[^"\\]|\\.)*(?:"` + wordRest + `)?`), "${1}***\""},
	{regexp.MustCompile(`((?:^|\s)(?:-u|--user)(?:=|\s*)\\"[^:"\\\n]*:)(?:[^"\\]|\\[^"])*(?:\\"` + wordRest + `)?`), "${1}***\\\""},
	{regexp.MustCompile(`((?:^|\s)(?:-u|--user)(?:=|\s*)[^\s:'"]*:)` + val), "${1}***"},
	// The user part may be its own quoted piece ('admin':pw): the shell joins it to the password.
	{regexp.MustCompile(`((?:^|\s)(?:-u|--user)(?:=|\s*)(?:'[^:'\n]*'|"[^:"\n]*"|[^\s:'"\\])+:)` + val), "${1}***"},
	// Passwords given to -p or -k, only for the commands where that flag takes one: elsewhere -p means a port.
	{regexp.MustCompile(`(?i)(\b(?:docker|podman|buildah|nerdctl|helm|skopeo|oras|crane|az|oc|cf)\b[^|;&\n]*?\slogin\b[^|;&\n]*?\s-p\s*)` + val), "${1}***"},
	{regexp.MustCompile(`(\bsshpass\b[^|;&\n]*?\s-p\s*)` + val), "${1}***"},
	// Other clients' password flags: redis-cli -a or --pass, sqlcmd -P, ldapsearch (and ldapadd...) -w, zip -P.
	{regexp.MustCompile(`(\bredis-cli\b[^|;&\n]*?\s(?:-a|--pass)\s+)` + val), "${1}***"},
	{regexp.MustCompile(`(\bsqlcmd\b[^|;&\n]*?\s-P\s*)` + val), "${1}***"},
	{regexp.MustCompile(`(\bldap\w*\b[^|;&\n]*?\s-w\s*)` + val), "${1}***"},
	{regexp.MustCompile(`(\b(?:un)?zip\b[^|;&\n]*?\s-P\s*)` + val), "${1}***"},
	// smbclient -U user%password: the user stays. A quoted user%password ('Alice Smith%pw') to its closing quote.
	{regexp.MustCompile(`(\bsmbclient\b[^|;&\n]*?\s(?:-U\s*|--user[= ])'[^'%\n]*%)[^'\n]*(?:'` + wordRest + `)?`), "${1}***'"},
	{regexp.MustCompile(`(\bsmbclient\b[^|;&\n]*?\s(?:-U\s*|--user[= ])"[^"%\n]*%)(?:[^"\\\n]|\\.)*(?:"` + wordRest + `)?`), "${1}***\""},
	{regexp.MustCompile(`(\bsmbclient\b[^|;&\n]*?\s(?:-U\s*|--user[= ])[^\s%]*%)` + val), "${1}***"},
	// htpasswd -b takes the password as its last word before a redirect or the command's end: htpasswd -b file user
	// pw, htpasswd -nb user pw > file.
	{regexp.MustCompile(`(\bhtpasswd\b[^|;&\n]*?\s-[a-zA-Z]*b[a-zA-Z]*(?:\s+[^\s<>|;&#][^\s<>|;&]*)*?\s+)(?:'[^']*'|"(?:[^"\\]|\\.)*"|\\.|[^\s'"<>|;&\\#])(?:'[^']*'|"(?:[^"\\]|\\.)*"|\\.|[^\s'"<>|;&\\])*([ \t]+#|[ \t]*(?:$|[|;&\n<>]|\d+>))`), "${1}***${2}"},
	// A cookie given to curl (-b or --cookie) as name=value, to the end of its shell word (session=abc'def' is one
	// value); a cookie file's name has no =.
	{regexp.MustCompile(`(\bcurl\b[^|;&\n]*?\s(?:-b|--cookie)(?:=|\s+))(?:'[^'\n=]*'|"[^"\n=]*"|\\.|[^\s'"\\=])*(?:=|'[^'\n]*=[^'\n]*'|"[^"\n]*=[^"\n]*")` + wordRest), "${1}***"},
	// A password echoed into a --password-stdin login: echo pw | docker login --password-stdin.
	{regexp.MustCompile(`(\b(?:echo|printf)\s+(?:-\w+\s+)*(?:'[^'\n]*%s[^'\n]*'\s+|"[^"\n]*%s[^"\n]*"\s+|[^\s'"]*%s[^\s'"]*\s+)?)` + val + `(\s*\|[^|;&\n]*--password-stdin)`), "${1}***${2}"},
	{regexp.MustCompile(`(\bopenssl\b[^|;&\n]*?\s-k\s+)` + val), "${1}***"},
	{regexp.MustCompile(`(\s-pass(?:in|out)?\s+pass:)` + val), "${1}***"},
	{regexp.MustCompile(`(?i)(\bconfigure\s+set\s+[\w.-]*(?:secret|token|password|key)[\w.-]*\s+)` + val), "${1}***"},
	// "Authorization: Bearer x" keeps the scheme; "Authorization: x" (no scheme) loses x.
	{regexp.MustCompile(`(?i)(authorization:\s*(?:\w+\s+)?)[^\s"']+`), "${1}***"},
	{regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/=-]+`), "${1}***"},
	{regexp.MustCompile(`(?i)(x-api-key:\s*)[^\s"']+`), "${1}***"},
	// Any header named for a secret (X-Auth-Token, Cookie, apikey): a quoted one to its closing quote.
	{regexp.MustCompile(`(?i)((?:-H|--header)[= ]?\s*"` + headerName + `:[ \t]*(?:(?:bearer|basic|token|digest)[ \t]+)?)(?:[^"\\\n]|\\.)+(?:"` + wordRest + `)?`), "${1}***\""},
	{regexp.MustCompile(`(?i)((?:-H|--header)[= ]?\s*\\"` + headerName + `:[ \t]*(?:(?:bearer|basic|token|digest)[ \t]+)?)(?:[^"\\\n]|\\[^"])+(?:\\"` + wordRest + `)?`), "${1}***\\\""},
	{regexp.MustCompile(`(?i)((?:-H|--header)[= ]?\s*'` + headerName + `:[ \t]*(?:(?:bearer|basic|token|digest)[ \t]+)?)[^'\n]+(?:'` + wordRest + `)?`), "${1}***'"},
	{regexp.MustCompile(`(?i)((?:-H|--header)[= ]?\s*` + headerName + `:[ \t]*)` + val), "${1}***"},
	// A YAML block scalar (password: | then indented lines), with real newlines (a heredoc) or \n inside a printf.
	{regexp.MustCompile(`(?i)((?:^|[\s'"{,])` + keyName + `(?:\\?["'])?:[ \t]*[|>][-+0-9]*[ \t]*(?:#[^\n]*)?\n)(?:(?:[ \t]*\n)*[ \t]+[^\n]*(?:\n|$))+`), "${1}  ***\n"},
	{regexp.MustCompile(`(?i)((?:^|[\s'"{,])` + keyName + `(?:\\?["'])?:[ \t]*[|>][-+0-9]*[ \t]*(?:#(?:[^\\\n'"]|\\[^n])*)?\\n)(?:(?:[ \t]*\\n)*[ \t]+(?:[^\\\n]|\\[^n])*(?:\\n|$))+`), "${1}  ***\\n"},
	// A YAML line (password: x at the start of a line, in a heredoc or after \n in a printf): a plain value runs to the
	// end of its line, spaces and punctuation included (password: correct, horse "battery"). In a heredoc the line
	// ends only at a real newline; inside a printf, at the next \n.
	{regexp.MustCompile(`(?i)((?:^|\n)[ \t]*(?:-[ \t]+)?["']?` + keyName + `["']?:[ \t]+)[^\s'"|>][^\n]*`), "${1}***"},
	{regexp.MustCompile(`(?i)(\\n[ \t]*(?:-[ \t]+)?["']?` + keyName + `["']?:[ \t]+)(?:[^\s'"|>\\]|\\[^n])(?:[^\n\\]|\\[^n])*`), "${1}***"},
	// An INI line, password = x: at the start of a line (a heredoc), after \n (a printf) or a quote (echo "x = y"). Spaces
	// around the = tell it from a shell assignment, which the patterns above take.
	{regexp.MustCompile(`(?i)((?:^|\n)[ \t]*` + keyName + `(?:[ \t]+=[ \t]*|=[ \t]+))[^\s=][^\n]*`), "${1}***"},
	{regexp.MustCompile(`(?i)(\\n[ \t]*` + keyName + `(?:[ \t]+=[ \t]*|=[ \t]+))(?:\\?"(?:[^"\\\n]|\\[^"n])*\\?"|'[^'\n]*'|(?:[^\s\\='"]|\\[^n])(?:[^\n\\'"]|\\[^n])*)`), "${1}***"},
	{regexp.MustCompile(`(?i)(["'][ \t]*` + keyName + `(?:[ \t]+=[ \t]*|=[ \t]+))(?:'[^'\n]*'|"[^"\n]*"|\\"(?:[^"\\\n]|\\[^"])*\\"|[^\s'"=\\][^'"\n]*)`), "${1}***"},
	// YAML-style "password: x" and JSON {"password": "x"}, also with the quotes escaped inside a shell string.
	{regexp.MustCompile(`(?i)((?:^|[\s'"{,])` + keyName + `:[ \t]+)(?:\\"(?:[^"\\]|\\[^"])*\\"|"(?:[^"\\]|\\.)*"|'(?:[^']|'')*'|[^\s'",}\\]+)`), "${1}***"},
	{regexp.MustCompile(`(?i)(\\?["']` + jsonName + `\\?["']\s*:\s*)(?:\\"(?:[^"\\]|\\[^"])*\\"|"(?:[^"\\]|\\.)*"|'(?:[^']|'')*'|[^\s,}\]\\]+)`), "${1}***"},
	{regexp.MustCompile(`\b(?:sk_live_|sk_test_|ghp_|gho_|ghs_|xox[baprs]-|AKIA)[A-Za-z0-9_\-]{8,}`), "***"},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`), "***"}, // OpenAI, Anthropic (sk-ant-), sk-proj-
	{regexp.MustCompile(`\bpk_[\w-]{8,}`), "***"},          // a paws login key, from before device login
	// A paws device token: paws_ and token_urlsafe(32), 43 characters. 40 or more, so a name like paws_verify_login
	// or a database paws_prodcopy_old_20261201 stays.
	{regexp.MustCompile(`\bpaws_[A-Za-z0-9_-]{40,}`), "***"},
	{regexp.MustCompile(`\bgithub_pat_\w+`), "***"},
	// Provider token prefixes, masked wherever they sit: the gitleaks rules want a delimiter after the token, and a
	// query string's & is not one of them.
	{regexp.MustCompile(`\bAIza[\w-]{35}`), "***"},                     // Google API key
	{regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36}`), "***"},               // npm token
	{regexp.MustCompile(`\bhf_[A-Za-z]{34}`), "***"},                   // Hugging Face token
	{regexp.MustCompile(`\brk_(?:live|test)_[A-Za-z0-9]{10,}`), "***"}, // Stripe restricted key
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), "***"},       // AWS access key id
	{regexp.MustCompile(`\bhvs\.[\w-]{20,}`), "***"},                   // Vault token
	{regexp.MustCompile(`\bglpat-[\w-]{16,}`), "***"},
	{regexp.MustCompile(`\beyJ[\w-]+\.[\w-]+\.[\w-]+`), "***"}, // a bare JWT
}

// mysql and mariadb take the password glued to -p (-phunter2). Elsewhere -p means a port,
// parallelism or print, so it is only redacted when the command is one of these clients.
var (
	mysqlCommand  = regexp.MustCompile(`^\s*(?:mysql|mariadb)`)
	mysqlPassword = regexp.MustCompile(`(\s-p)\S+`)
)

// maxRedact bounds the text redact reads. Every caller keeps far less (maxCommand, maxTarget), and the patterns take
// about 1 ms per 20 KB each, so a heredoc megabytes long would otherwise hold up the gate for seconds.
const maxRedact = 4 * maxTarget

// redact masks values matched by redactPatterns, then by the gitleaks rules, keeping the flag/key name visible so
// the log stays readable: only the value is replaced. Text past maxRedact bytes is dropped.
func redact(s string) string {
	if len(s) > maxRedact {
		cut := maxRedact
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut]
	}
	for _, p := range redactPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	if mysqlCommand.MatchString(s) {
		s = mysqlPassword.ReplaceAllString(s, "${1}***")
	}
	return redactGitleaks(s)
}
