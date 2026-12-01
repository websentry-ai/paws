package gate

import (
	_ "embed"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// gitleaksTOML is the gitleaks default ruleset, pinned at gitleaks v8.30.1 (commit
// 83d9cd684c87d95d656c1458ef04895a7f1cbd8e), config/gitleaks.toml as published, MIT licence (gitleaks/LICENSE).
// To update it, replace both files and this note, then run the tests: TestGitleaksRulesCompile counts the rules.
//
//go:embed gitleaks/gitleaks.toml
var gitleaksTOML string

// gitleaksRule is the part of a gitleaks rule redaction uses. Allowlists, paths and stopwords are left out: they
// keep a scanner quiet on known false positives, and masking a non-secret costs a redactor little.
type gitleaksRule struct {
	id          string
	regex       string
	secretGroup int
	entropy     float64
	keywords    []string // lower case; none means the rule always runs

	once sync.Once
	re   *regexp.Regexp // nil when the regex does not compile in Go
}

var gitleaksRules = sync.OnceValue(func() []*gitleaksRule { return parseGitleaks(gitleaksTOML) })

// parseGitleaks reads the fields above out of gitleaks.toml. The file is generated in one fixed layout, so a line
// scanner reads it far faster than a TOML decoder (about 2 ms), which every gate call that redacts would pay.
// TestParseGitleaks checks it against a full TOML decode.
func parseGitleaks(src string) []*gitleaksRule {
	var rules []*gitleaksRule
	var cur *gitleaksRule // nil outside a [[rules]] table: in an allowlist, or before the first rule
	lines := strings.Split(src, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		switch {
		case line == "[[rules]]":
			cur = &gitleaksRule{}
			rules = append(rules, cur)
		case strings.HasPrefix(line, "["):
			cur = nil
		case cur == nil:
		case strings.HasPrefix(line, "id = "):
			cur.id = strings.Trim(strings.TrimPrefix(line, "id = "), `"`)
		case strings.HasPrefix(line, "regex = '''"):
			cur.regex = strings.TrimSuffix(strings.TrimPrefix(line, "regex = '''"), "'''")
		case strings.HasPrefix(line, "secretGroup = "):
			cur.secretGroup, _ = strconv.Atoi(strings.TrimPrefix(line, "secretGroup = "))
		case strings.HasPrefix(line, "entropy = "):
			cur.entropy, _ = strconv.ParseFloat(strings.TrimPrefix(line, "entropy = "), 64)
		case strings.HasPrefix(line, "keywords = ["):
			list := strings.TrimPrefix(line, "keywords = [")
			for ; !strings.HasSuffix(strings.TrimSpace(list), "]") && i+1 < len(lines); i++ {
				list += lines[i+1]
			}
			for _, k := range strings.Split(strings.TrimSuffix(strings.TrimSpace(list), "]"), ",") {
				if k = strings.Trim(strings.TrimSpace(k), `"`); k != "" {
					cur.keywords = append(cur.keywords, strings.ToLower(k))
				}
			}
		}
	}
	kept := rules[:0]
	for _, r := range rules {
		if r.regex != "" { // a rule on file paths only
			kept = append(kept, r)
		}
	}
	return kept
}

// compiled compiles the rule on first use, so a call runs only the regexes its keywords select.
func (r *gitleaksRule) compiled() *regexp.Regexp {
	r.once.Do(func() { r.re, _ = regexp.Compile(r.regex) })
	return r.re
}

// wanted is gitleaks's prefilter: a rule runs only when one of its keywords is in the text.
func (r *gitleaksRule) wanted(lower string) bool {
	if len(r.keywords) == 0 {
		return true
	}
	for _, k := range r.keywords {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// redactGitleaks masks what the gitleaks rules find (see secretSpan), only when it reaches the rule's entropy.
func redactGitleaks(s string) string {
	lower := strings.ToLower(s)
	for _, r := range gitleaksRules() {
		if !r.wanted(lower) {
			continue
		}
		re := r.compiled()
		// A rule whose match takes the delimiter on both sides misses the second of two secrets one space apart:
		// the first match used up that space. Run it again until it masks nothing more.
		for pass := 0; re != nil && pass < 8; pass++ {
			masked := r.mask(re, s, matchView(s))
			if masked == s {
				break
			}
			s = masked
		}
	}
	return s
}

// matchView is s with each URL query separator (& and ?) as a space, the same length, so a rule that wants a delimiter
// after its token also finds one before the next query parameter. Matches index into s unchanged.
func matchView(s string) string {
	b := []byte(s) // bytes, not runes: strings.Map would turn an invalid byte into a 3-byte U+FFFD
	for i, c := range b {
		if c == '&' || c == '?' {
			b[i] = ' '
		}
	}
	return string(b)
}

func (r *gitleaksRule) mask(re *regexp.Regexp, s, view string) string {
	ms := re.FindAllStringSubmatchIndex(view, -1)
	if ms == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, m := range ms {
		lo, hi := secretSpan(view, m, r.secretGroup)
		if hi == m[1] {
			hi = tokenEnd(s, hi) // a rule that matches only a fixed prefix of the token (bedrock-api-key-...)
		}
		if lo < last || lo == hi || s[lo:hi] == "***" || (r.entropy > 0 && shannonEntropy(s[lo:hi]) <= r.entropy) {
			continue
		}
		b.WriteString(s[last:lo])
		b.WriteString("***")
		last = hi
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// secretTail is what may follow a rule's secret to the end of its match: the quote, space or other delimiter that
// ends a value.
var secretTail = regexp.MustCompile(`^(?:[\x60'"\s;,)<\\]|\\[nr])*$`)

// secretSpan picks the secret out of one match's submatch indexes: the rule's secretGroup; else its first non-empty
// group when only a delimiter follows that group (the "name = (secret)" rules); else the whole match. A group that
// ends inside the match is only part of the secret (a UUID segment of a Teams webhook, a JWT header prefix), so
// masking it alone would leave the rest exposed.
func secretSpan(s string, m []int, group int) (int, int) {
	if group > 0 && 2*group+1 < len(m) && m[2*group] >= 0 {
		return m[2*group], m[2*group+1]
	}
	if group == 0 {
		for i := 2; i+1 < len(m); i += 2 {
			if m[i] >= 0 && m[i+1] > m[i] {
				if secretTail.MatchString(s[m[i+1]:m[1]]) {
					return m[i], m[i+1]
				}
				break
			}
		}
	}
	return m[0], m[1]
}

// tokenEnd extends a secret that ends where its match ends over the token characters right after it. A rule can stop
// partway through a token, and a fixed public prefix masked alone would leave the secret part in the command.
func tokenEnd(s string, hi int) int {
	for hi < len(s) {
		c := s[hi]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("+/=_.-", c) >= 0 {
			hi++
			continue
		}
		break
	}
	return hi
}

// shannonEntropy is gitleaks's: bits per character over the characters of s.
func shannonEntropy(s string) float64 {
	counts := map[rune]int{}
	for _, c := range s {
		counts[c]++
	}
	e := 0.0
	for _, n := range counts {
		f := float64(n) / float64(len(s))
		e -= f * math.Log2(f)
	}
	return e
}
