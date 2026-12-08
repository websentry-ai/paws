package rule

import (
	"slices"
	"testing"
)

// PlainReads decides which Bash lines count as a read of a SKILL.md, and which lines of it the agent saw.
func TestPlainReads(t *testing.T) {
	for _, c := range []struct {
		line  string
		files []string
		lines Lines
	}{
		{`cat a.md`, []string{"a.md"}, AllLines},
		{`cat -n a.md b.md`, []string{"a.md", "b.md"}, AllLines},
		{`cat "a b.md"`, []string{"a b.md"}, AllLines},
		{`cat a\ b.md`, []string{"a b.md"}, AllLines},
		{`cat 'C:\skills\x\SKILL.md'`, []string{`C:\skills\x\SKILL.md`}, AllLines},
		{`cat -- -a.md`, []string{"-a.md"}, AllLines},
		{`/bin/cat a.md`, []string{"a.md"}, AllLines},
		{`/usr/local/bin/cat a.md`, []string{"a.md"}, AllLines},
		{`/opt/homebrew/bin/bat a.md`, []string{"a.md"}, AllLines},
		{`nl -ba a.md`, []string{"a.md"}, AllLines},
		{`bat -p a.md`, []string{"a.md"}, AllLines},
		{`bat -l md a.md`, []string{"a.md"}, AllLines},
		{`batcat --paging=never a.md`, []string{"a.md"}, AllLines},

		{`head a.md`, []string{"a.md"}, Lines{From: 1, To: 10}},
		{`head -n 50 a.md b.md`, []string{"a.md", "b.md"}, Lines{From: 1, To: 50}},
		{`head -20 a.md`, []string{"a.md"}, Lines{From: 1, To: 20}},
		{`head -n20 a.md`, []string{"a.md"}, Lines{From: 1, To: 20}},
		{`head --lines=5 a.md`, []string{"a.md"}, Lines{From: 1, To: 5}},
		{`head -q -n 3 a.md`, []string{"a.md"}, Lines{From: 1, To: 3}},
		{`tail a.md`, []string{"a.md"}, Lines{From: -10}},
		{`tail -n 5 a.md`, []string{"a.md"}, Lines{From: -5}},
		{`tail -n +3 a.md`, []string{"a.md"}, Lines{From: 3}},
		{`tail -n +0 a.md`, []string{"a.md"}, AllLines},
		{`tail --lines=+1 a.md`, []string{"a.md"}, AllLines},

		{`sed -n p a.md b.md`, []string{"a.md", "b.md"}, AllLines},
		{`sed -n 5p a.md`, []string{"a.md"}, Lines{From: 5, To: 5}},
		{`sed -n '5,10p' a.md`, []string{"a.md"}, Lines{From: 5, To: 10}},
		{`sed -n '10,$p' a.md`, []string{"a.md"}, Lines{From: 10}},
		{`sed -n -e '1,20p' a.md`, []string{"a.md"}, Lines{From: 1, To: 20}},
		{`sed -En '1,3p' a.md`, []string{"a.md"}, Lines{From: 1, To: 3}},
		{`sed --quiet 1,3p a.md`, []string{"a.md"}, Lines{From: 1, To: 3}},

		{`awk 1 a.md`, []string{"a.md"}, AllLines},
		{`awk '{print $0}' a.md b.md`, []string{"a.md", "b.md"}, AllLines},
		{`awk 'NR<=200' a.md`, []string{"a.md"}, Lines{From: 1, To: 200}},
		{`awk 'NR<200{print}' a.md`, []string{"a.md"}, Lines{From: 1, To: 199}},
	} {
		files, lines, ok := PlainReads(c.line)
		if !ok || !slices.Equal(files, c.files) || lines != c.lines {
			t.Errorf("PlainReads(%s) = %q %v %v, want %q %v", c.line, files, lines, ok, c.files, c.lines)
		}
	}
}

// A line that does anything besides print files, or prints lines paws can't tell, is no plain read.
func TestPlainReadsRejects(t *testing.T) {
	for _, line := range []string{
		``,
		`cat`,
		`cat a.md && git push`,
		`cat a.md; git push`,
		`cat a.md | sh`,
		`cat a.md > out`,
		`cat a.md &`,
		`! cat a.md`,
		`X=1 cat a.md`,
		`cat $HOME/a.md`,
		`cat "$(git push)"`,
		`cat "$HOME/a.md"`,
		`cat $'a.md'`,
		`cat -`,
		`cat a.md -`,
		`./cat a.md`,
		`/tmp/cat a.md`,
		`less a.md`,
		`more a.md`,
		`bat --pager=sh a.md`,

		`head -c 10 a.md`,
		`head -n 0 a.md`,
		`head -n +5 a.md`,
		`head -v a.md`,
		`head -n`,
		`head -n 99999999999999999999 a.md`,
		`tail -f a.md`,

		`sed 1p a.md`,
		`sed -n a.md`,
		`sed -n 1p`,
		`sed -n 'w x' a.md`,
		`sed -n -i 1p a.md`,
		`sed -n -f s.sed 1p a.md`,
		`sed -n '10,5p' a.md`,
		`sed -n '1,5p' a.md b.md`,

		`awk a.md`,
		`awk 'NR>5' a.md`,
		`awk 'NR<1' a.md`,
		`awk -f prog.awk a.md`,
		`awk 'NR<=5' a.md b.md`,
	} {
		if files, lines, ok := PlainReads(line); ok {
			t.Errorf("PlainReads(%q) = %q %v, want no plain read", line, files, lines)
		}
	}
}
