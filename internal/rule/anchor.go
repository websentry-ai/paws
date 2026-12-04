package rule

// CommandStart is the regex the catalog's command triggers begin with: a command starting the line, after ; & | or a
// newline, inside $( ), a subshell, or the script of bash -c "...". The triggers hold this exact text, so it stays as
// is when the git matchers learn new forms.
const CommandStart = `((^|[;&|\n])\s*|\$\()(\(\s*|(sudo\s+)?(\S*/)?(ba|z|da|k)?sh(\s+-\w+)*\s+-\w*c\w*\s+["']?)*\s*`
