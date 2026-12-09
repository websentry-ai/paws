package rule

import (
	"fmt"
	"os"
	"path"
	"regexp"
	"runtime"
	"strings"
)

// foldCase is set where the file system ignores case by default (APFS on macOS, NTFS on Windows): there
// Secrets/a.env is the same file as secrets/a.env.
const foldCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// onWSL is set under WSL, which sets WSL_DISTRO_NAME in every process it starts. There wslDrive is a Windows drive
// (/mnt/c/...): NTFS, which ignores case. On other Linux a /mnt/c folder is an ordinary one.
var (
	onWSL    = runtime.GOOS == "linux" && os.Getenv("WSL_DISTRO_NAME") != ""
	wslDrive = regexp.MustCompile(`^/mnt/[a-zA-Z]/`)
)

// SlashPath is a Windows path (C:\Users\..., \\server\share\...) with forward slashes, as file globs match it;
// any other path as it is, since a backslash is an ordinary character in a Unix file name.
func SlashPath(p string) string {
	if strings.HasPrefix(p, `\\`) || len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') &&
		(p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z') {
		return strings.ReplaceAll(p, `\`, "/")
	}
	return p
}

// matchesFile reports whether file_glob names path p. Where the file system ignores case (macOS, Windows, a Windows
// drive in WSL), a path that differs only in case is the same file, so it matches too: Secrets/a.env is in secrets/**.
// Only file_glob folds: a when: no-edit-matching glob that matched more would lift a gate on an edit of another file.
func (r *Rule) matchesFile(p, cwd string) bool {
	return r.fileRe.MatchString(p) || (foldCase || onWSL && onWSLDrive(p, cwd)) && r.fileFoldRe.MatchString(p)
}

// getwd is os.Getwd, swapped in tests.
var getwd = os.Getwd

// onWSLDrive reports whether p, under WSL, is on a Windows drive. A relative p is resolved from cwd (the call's folder;
// empty for this process's), and .. is taken out: from /mnt/c/repo, Secrets/a.env is on drive C, and so is
// ../../mnt/c/repo/Secrets/a.env from /home/me.
func onWSLDrive(p, cwd string) bool {
	if !strings.HasPrefix(p, "/") {
		if cwd == "" {
			wd, err := getwd()
			if err != nil {
				return true // unknown folder: match more and gate, rather than let a case variant through
			}
			cwd = wd
		}
		p = cwd + "/" + p
	}
	return wslDrive.MatchString(path.Clean(p) + "/")
}

// globRegexp compiles a file glob into a regexp over an absolute path.
//
//	**       any characters, across directories
//	*        any characters within one path segment
//	?        one character within a segment
//	{a,b}    either alternative (no nesting)
//
// A relative glob matches at any directory boundary, so "src/**/*.ts" matches
// /home/me/repo/src/a/b.ts. An absolute glob is anchored at the root.
func globRegexp(glob string) (*regexp.Regexp, error) {
	var b strings.Builder
	if strings.HasPrefix(glob, "/") {
		b.WriteString("^")
	} else {
		b.WriteString("(^|/)")
	}
	inBrace := false
	for i := 0; i < len(glob); i++ {
		c := glob[i]
		switch {
		case c == '*' && i+1 < len(glob) && glob[i+1] == '*':
			i++
			if i+1 < len(glob) && glob[i+1] == '/' {
				i++
				b.WriteString("(.*/)?") // "**/" also matches zero directories
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '{':
			if inBrace {
				return nil, fmt.Errorf("nested { in %q", glob)
			}
			inBrace = true
			b.WriteString("(")
		case c == '}' && inBrace:
			inBrace = false
			b.WriteString(")")
		case c == ',' && inBrace:
			b.WriteString("|")
		default:
			b.WriteString(regexp.QuoteMeta(glob[i : i+1])) // byte-wise: keeps UTF-8 sequences intact
		}
	}
	if inBrace {
		return nil, fmt.Errorf("unclosed { in %q", glob)
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
