package rule

import "strings"

// psReaders are the PowerShell commands that print a file: Get-Content and its aliases.
var psReaders = map[string]bool{"get-content": true, "gc": true, "cat": true, "type": true}

// PowerShellReads is PlainReads for a PowerShell line, as Codex runs commands on Windows: Get-Content (gc, cat, type)
// of one or more files, alone on the line, with no parameter but -Raw, -Path, -LiteralPath or -Encoding. A backslash
// there is a path separator, not an escape. A line with anything that can chain, pipe, redirect, expand, comment or
// glob (; | & < > $ ` ( ) { } @ , # * ? [ ]) is no plain read, wherever it stands. Such a read prints the whole file.
func PowerShellReads(line string) ([]string, Lines, bool) {
	if strings.ContainsAny(line, ";|&<>$`(){}@,#*?[]\r\n‘’‚‛“”„") {
		return nil, Lines{}, false
	}
	words, ok := psWords(line)
	if !ok || len(words) < 2 || !psReaders[strings.ToLower(words[0].text)] || words[0].quoted {
		return nil, Lines{}, false
	}
	var files []string
	for i := 1; i < len(words); i++ {
		w := words[i]
		if w.quoted || !strings.HasPrefix(w.text, "-") {
			files = append(files, w.text)
			continue
		}
		switch strings.ToLower(w.text) {
		case "-raw":
		case "-path", "-literalpath", "-encoding":
			if i+1 >= len(words) {
				return nil, Lines{}, false
			}
			i++
			if strings.ToLower(w.text) != "-encoding" {
				files = append(files, words[i].text)
			}
		default:
			return nil, Lines{}, false
		}
	}
	if len(files) == 0 {
		return nil, Lines{}, false
	}
	return files, AllLines, true
}

type psWord struct {
	text   string
	quoted bool
}

// psWords splits a line into words: bare, 'single' or "double" quoted, where a doubled quote stands for one (no
// expansion: PowerShellReads refuses $ and `). A quote opens or closes only a whole word.
func psWords(line string) ([]psWord, bool) {
	var words []psWord
	for i := 0; i < len(line); {
		switch c := line[i]; {
		case c == ' ' || c == '\t':
			i++
		case c == '\'' || c == '"':
			var b strings.Builder
			for i++; ; i++ {
				if i >= len(line) {
					return nil, false // unclosed
				}
				if line[i] == c {
					if i+1 < len(line) && line[i+1] == c {
						b.WriteByte(c)
						i++
						continue
					}
					break
				}
				b.WriteByte(line[i])
			}
			i++
			if i < len(line) && line[i] != ' ' && line[i] != '\t' {
				return nil, false // 'a'b joins words
			}
			words = append(words, psWord{b.String(), true})
		default:
			j := i
			for j < len(line) && line[j] != ' ' && line[j] != '\t' {
				if line[j] == '\'' || line[j] == '"' {
					return nil, false
				}
				j++
			}
			words = append(words, psWord{line[i:j], false})
			i = j
		}
	}
	return words, true
}
