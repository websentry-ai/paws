package rule

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

// psStarts finds a block or script only where a command starts, also right after the { or ( that ends another one.
func TestPsStartsAtCommandStarts(t *testing.T) {
	cases := map[string][]string{
		"if ($a) { if ($b) { git push } }":                   {"if ($a) {", "if ($b) {"},
		"[scriptblock]::create( [scriptblock]::create( 'x')": {"[scriptblock]::create( ", "[scriptblock]::create( '"},
		"x; & { git push }":                                  {"& {"},
		"echo -x { git push }":                               nil, // -x { after a word is an argument, not a block
		"  try { a } catch { b }":                            {"try {", "catch {"},
	}
	for line, want := range cases {
		u := unquoted(line)
		var got []string
		for _, m := range psStarts(u) {
			got = append(got, u[m[0]:m[1]])
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("psStarts(%q) = %q, want %q", line, got, want)
		}
	}
}

// A 20 MB line bash can't parse used to take about 18 s to match, past the harness's 15 s hook timeout.
func TestHugeUnparsableLineMatchesInTime(t *testing.T) {
	if testing.Short() || raceOn {
		t.Skip("20 MB line; the race detector slows matching about tenfold")
	}
	line := "git commit -m x && { echo " + strings.Repeat("x", 20<<20) + " }"
	r := &Rule{Event: "pre-commit", Matcher: Matcher{Tool: "Bash"}}
	start := time.Now()
	if !r.Matches("Bash", line) || len(Commands(line)) == 0 {
		t.Fatal("the commit wasn't found")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Matches and Commands took %v on a 20 MB line", d)
	}
}
