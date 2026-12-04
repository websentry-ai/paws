package rule

import (
	"slices"
	"testing"
)

// Codex runs commands in PowerShell on Windows, and a model there reads a skill with Get-Content or cat and the
// path paws named, backslashes and all.
func TestPowerShellReads(t *testing.T) {
	md := `C:\Users\me\.claude\skills\git\SKILL.md`
	for line, want := range map[string][]string{
		`Get-Content -Raw '` + md + `'`:              {md},
		`Get-Content -Path "` + md + `"`:             {md},
		`get-content -LiteralPath '` + md + `' -Raw`: {md},
		`gc ` + md:                         {md},
		`cat ` + md:                        {md},
		`type ` + md:                       {md},
		`Get-Content -Encoding utf8 ` + md: {md},
		`cat 'C:\Users\O''Brien\skills\x\SKILL.md'`:   {`C:\Users\O'Brien\skills\x\SKILL.md`},
		`cat 'C:\a\SKILL.md' "C:\Program Files\b.md"`: {`C:\a\SKILL.md`, `C:\Program Files\b.md`},
	} {
		got, lines, ok := PowerShellReads(line)
		if !ok || !slices.Equal(got, want) || lines != AllLines {
			t.Errorf("PowerShellReads(%s) = %q %v %v, want %q", line, got, lines, ok, want)
		}
	}
	for _, line := range []string{
		`Get-Content ` + md + `; git push`,
		`Get-Content ` + md + ` | Set-Content x`,
		`Get-Content ` + md + ` > out.txt`,
		`Get-Content $env:USERPROFILE\.claude\skills\git\SKILL.md`,
		`Get-Content "$(git push)"`,
		"Get-Content `\n" + md,
		`Get-Content ` + md + ` -Wait`,
		`Get-Content ` + md + ` -TotalCount 5`,
		`Get-Content C:\Users\*\.claude\skills\git\SKILL.md`,
		`Get-Content @('a','b')`,
		`Get-Content 'C:\a'b`,
		`Get-Content 'C:\a`,
		`Get-Content`,
		`Get-Content -Path`,
		`Set-Content ` + md,
		`'Get-Content' ` + md,
		`& gc ` + md,
		`gc ` + md + ` # note`,
	} {
		if got, _, ok := PowerShellReads(line); ok {
			t.Errorf("PowerShellReads(%q) = %q, want no plain read", line, got)
		}
	}
}
