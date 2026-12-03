package gate

import (
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

func TestRedact(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantGone string // substring that must not survive
		wantKept string // substring that must survive (readability)
	}{
		{"password flag equals", `psql prod -c "select 1" --password=hunter2`, "hunter2", "--password="},
		{"password flag space", `mysql -u root --password hunter2`, "hunter2", "--password"},
		// bare "-p" is too ambiguous across tools (port, parallelism, print, ...) to redact
		// on sight — flagging it would bury real signal in false-positive noise elsewhere.
		{"bare -p is intentionally not covered", `curl -p s3cr3t https://api.example.com`, "", "s3cr3t"},
		{"env var assignment", `AWS_SECRET_ACCESS_KEY=abc123XYZ aws s3 ls`, "abc123XYZ", "AWS_SECRET_ACCESS_KEY="},
		{"connection string", `psql "postgres://prod-user:hunter2@prod-db.internal:5432/app"`, "hunter2", "prod-user"},
		{"stripe live key", `curl -H "Authorization: Bearer sk_live_51H8x9aBcDeFgHiJ"`, "sk_live_51H8x9aBcDeFgHiJ", "Bearer"},
		{"github token", `git remote set-url origin https://ghp_abcdef0123456789@github.com/org/repo.git`, "ghp_abcdef0123456789", "github.com"},
		{"aws access key id", `echo AKIAABCDEFGHIJKLMNOP`, "AKIAABCDEFGHIJKLMNOP", ""},
		{"authorization header", `curl -H "Authorization: Basic dXNlcjpwYXNz" https://x`, "dXNlcjpwYXNz", "Authorization: Basic "},
		{"authorization header, no scheme", `curl -H "Authorization: tok_abc123" -X POST https://x`, "tok_abc123", "-X POST"},
		{"bearer token", `curl -H "Authorization: Bearer abc.def-123" https://x`, "abc.def-123", "Bearer"},
		{"bearer outside a header", `http GET api.example.com bearer zzTopSecret99`, "zzTopSecret99", "bearer"},
		{"x-api-key header", `curl -H 'x-api-key: k-12345' https://x`, "k-12345", "x-api-key: "},
		{"anthropic key", `export KEY=x; echo sk-ant-api03-abcdefghijklmnop`, "sk-ant-api03-abcdefghijklmnop", "echo"},
		{"openai project key", `echo sk-proj-ABCDEFGHIJKLMNOPQR`, "sk-proj-ABCDEFGHIJKLMNOPQR", "echo"},
		{"github fine-grained pat", `gh auth login --with-token github_pat_11ABCDEF_xyz`, "github_pat_11ABCDEF_xyz", "gh auth login"},
		{"gitlab pat", `glab auth login -t glpat-abcdefghij0123456789`, "glpat-abcdefghij0123456789", "glab auth login"},
		{"bare jwt", `echo eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2lnbmF0dXJl | jq`, "eyJzdWIiOiIxIn0", "| jq"},
		{"mysql glued -p", `mysql -u root -phunter2 app`, "hunter2", "-u root -p"},
		{"mariadb-dump glued -p", `mariadb-dump -phunter2 app`, "hunter2", "app"},
		{"mysql bare -p prompts, unchanged", `mysql -u root -p app`, "", "-p app"},
		{"glued -p outside mysql is not covered", `rsync -pv src dst`, "", "-pv"},
		{"generic key=value", `./deploy.sh db_password=hunter2 api-key=abc123`, "hunter2", "db_password="},
		{"generic api_key", `./run api_key=abc123`, "abc123", "api_key="},
		{"no secret, unchanged", `git push origin main`, "", "git push origin main"},

		// Credentials in tool flags, headers, bodies and config text. Tokens are split so secret scanners don't flag this file.
		{"curl -u user:pass", `curl -u admin:hunter2 https://internal.example/api`, "hunter2", "-u admin:***"},
		{"curl --user=user:pass", `curl --user=admin:hunter2 https://x`, "hunter2", "--user=admin:"},
		{"docker login -p", `docker login -u ci -p S3cretPass registry.example`, "S3cretPass", "-u ci -p *** registry.example"},
		{"helm registry login -p", `helm registry login r.example -u ci -p S3cretPass`, "S3cretPass", "helm registry login"},
		{"sshpass -p", `sshpass -p pw ssh h`, " pw ", "ssh h"},
		{"az login -p", `az login -u me -p pw`, "-p pw", "az login -u me -p ***"},
		{"openssl -k", `openssl enc -aes-256-cbc -k passphrase -in a -out b`, "passphrase", "-in a -out b"},
		{"openssl -pass pass:", `openssl pkcs12 -export -passout pass:hunter2 -out c.p12`, "hunter2", "-passout pass:***"},
		{"docker run -p is a port", `docker run -p 8080:80 nginx`, "", "-p 8080:80 nginx"},
		{"aws configure set", `aws configure set aws_secret_access_key wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY`, "wJalrXUtnFEMI", "aws_secret_access_key ***"},
		{"quoted conninfo password", `psql "host=db password='my secret pw'"`, "secret pw", "host=db password="},
		{"quoted env value", `export GH_TOKEN="ghp_x y"`, "y\"", "GH_TOKEN=***"},
		{"quoted flag value", `./deploy --password "two words"`, "words", "--password ***"},
		{"x-auth-token header", `curl -H "X-Auth-Token: abc123def" https://x`, "abc123def", "X-Auth-Token: "},
		{"cookie header", `curl -H 'Cookie: session=abc123; csrftoken=zz9' https://x`, "abc123", "Cookie: "},
		{"apikey header", `curl --header "apikey: abc123def" https://x`, "abc123def", "apikey: "},
		{"unquoted header", `http -H X-Secret-Key:abc123def https://x`, "abc123def", "X-Secret-Key:"},
		{"header with scheme", `curl -H "Proxy-Authorization: Basic dXNlcjpwYXNz" https://x`, "dXNlcjpwYXNz", "Basic"},
		{"json body", `curl -d '{"password":"hunter2","token":"abc"}' https://x`, "hunter2", `"password":`},
		{"json body, second key", `curl -d '{"password":"hunter2","token":"abc"}' https://x`, `"abc"`, `"token":`},
		{"escaped json body", `curl -d "{\"password\": \"hunter2\"}" https://x`, "hunter2", `password`},
		{"yaml key", `printf 'password: hunter2\n' > c.yml`, "hunter2", "password: ***"},
		{"yaml key, single-quoted", `printf "password: 'my secret'\n" > c.yml`, "secret", "password: ***"},
		{"yaml key, double-quoted", `printf 'password: "my secret"\n' > c.yml`, "secret", "password: ***"},
		{"curl -u, quoted password with a space", `curl -u 'admin:first second' https://example.com`, "second", "curl -u "},
		{"curl -u, double-quoted password with a space", `curl -u "admin:first second" https://example.com`, "second", "curl -u "},
		{"json value, escaped quote inside", `curl -d '{"password":"first\"second"}' https://x`, "second", `"password":***`},
		{"flag value runs into a quoted part", `mysql --password=abc"def ghi" db`, "ghi", "--password=***"},
		{"env var runs into a quoted part", `export DB_TOKEN=pa'ss w0rd'`, "w0rd", "DB_TOKEN=***"},
		{"outer quote stays", `sh -c "export API_TOKEN=abc123"`, "abc123", `API_TOKEN=***"`},
		{"header value with the other quote inside", `curl -H "Cookie: session=abc'def" https://example.com`, "def", `-H "Cookie: ***"`},
		{"flag, two spaces before the value", "mysql --password  hunter2 db", "hunter2", "--password  ***"},
		{"flag, tab before the value", "mysql --password\thunter2 db", "hunter2", "--password"},
		{"google key before another query parameter", `curl 'https://example.com/?k=AIzaPtYgjmUhBel31iEl2hpChYgCfrL1spNxnyV&region=us'`, "AIzaPtYgjm", "&region=us"},
		{"npm token before a query separator", `curl "https://r.example/?t=npm_abcdefghijklmnopqrstuvwxyz0123456789&x=1"`, "npm_abcdefgh", "&x=1"},
		{"sh -c, escaped-quoted env value", `bash -c "export DB_PASSWORD=\"correct horse\""`, "horse", "DB_PASSWORD=***"},
		{"ssh, escaped-quoted flag value", `ssh host "mysql --password \"two words\""`, "words", "--password ***"},
		{"sh -c, escaped-quoted curl -u", `sh -c "curl -u \"admin:first second\" https://x"`, "second", "curl -u "},
		{"sh -c, escaped-quoted header", `sh -c "curl -H \"Cookie: session=abc def\" https://x"`, "def", `-H \"Cookie: ***\"`},
		{"curl -u, password runs into a quoted part", `curl -u admin:abc"def ghi" https://example.com`, "ghi", "-u admin:***"},
		{"curl -u, double-quoted password joined to a quoted part", `curl -u "admin:abc"'def ghi' https://x`, "ghi", "curl -u "},
		{"curl -u, single-quoted password joined to a quoted part", `curl -u 'admin:abc'"def ghi" https://x`, "ghi", "curl -u "},
		{"digitalocean token before another query parameter", "curl 'https://api.example/?t=dop_v1_" + strings.Repeat("a1b2c3d4", 8) + "&x=1'", "a1b2c3d4a1b2", "&x=1"},
		{"yaml key, doubled single quote inside", `printf "password: 'it''s a secret'\n" > c.yml`, "secret'", "password: ***"},
		{"curl -u, user quoted on its own", `curl -u 'admin':pw https://example.com`, ":pw", "curl -u "},
		{"yaml block scalar in a heredoc", "cat > c.yml <<EOF\npassword: |\n  hunter2-block\nother: 1\nEOF", "hunter2-block", "other: 1"},
		{"yaml block scalar in printf", `printf 'password: |\n  hunter2-block\nother: 1\n' > c.yml`, "hunter2-block", "other: 1"},
		{"yaml block scalar with a blank line inside", "cat > c.yml <<EOF\npassword: |\n  first-part\n\n  hunter2-after-blank\nother: 1\nEOF", "hunter2-after-blank", "other: 1"},
		{"yaml block scalar in printf with a blank line", `printf 'password: |\n  first-part\n\n  hunter2-after-blank\nother: 1\n' > c.yml`, "hunter2-after-blank", "other: 1"},
		{"yaml block scalar with a comment on the indicator", "cat > c.yml <<EOF\npassword: | # db\n  hunter2-commented\nother: 1\nEOF", "hunter2-commented", "other: 1"},
		{"yaml block scalar in printf with a comment", `printf 'password: >- # db\n  hunter2-commented\nother: 1\n' > c.yml`, "hunter2-commented", "other: 1"},
		{"yaml block scalar with a quoted key", "cat > c.yml <<EOF\n\"password\": |\n  hunter2-quoted-key\nother: 1\nEOF", "hunter2-quoted-key", "other: 1"},
		{"invalid utf-8 before a token in a query", "curl 'https://x/?a=\xff\xfe&t=dop_v1_" + strings.Repeat("a1b2c3d4", 8) + "&x=1' # api key", "a1b2c3d4a1b2", "&x=1"},
		{"value that starts with three asterisks", "DB_PASSWORD=***hunter2 ./run", "hunter2", "DB_PASSWORD=*** ./run"},
		{"quoted curl -u keeps its closing quote", `curl -u "admin:pw" https://x`, ":pw", "curl -u *** https://x"},
		{"yaml plain value with spaces", "cat > c.yml <<EOF\npassword: correct horse battery\nother: 1\nEOF", "horse battery", "other: 1"},
		{"yaml plain value with punctuation", "cat > c.yml <<EOF\npassword: correct, horse} \"battery'\nother: 1\nEOF", "battery", "other: 1"},
		{"yaml plain value with a backslash", "cat > c.yml <<EOF\npassword: abc\\def ghi\nother: 1\nEOF", "def ghi", "other: 1"},
		{"yaml block scalar in printf with quotes in the value", `printf 'password: |\n  ab"cd\x27ef ghi\nother: 1\n' > c.yml`, "ef ghi", "other: 1"},
		{"yaml plain value with a literal backslash-n in a heredoc", "cat > c.yml <<EOF\npassword: abc\\ndef ghi\nother: 1\nEOF", "def ghi", "other: 1"},
		{"quoted yaml key, doubled single quote inside", `printf "'password': 'it''s a secret'\n" > c.yml`, "secret'", "'password': ***"},
		{"curl -u, quoted user with a space", `curl -u 'a :correcthorsebattery' https://example.com`, "correcthorse", "curl -u "},
		{"curl -u, double-quoted user with a space", `curl -u "a b:correcthorsebattery" https://example.com`, "correcthorse", "curl -u "},
		{"curl -u, empty username", "curl -u :aaaaaaaa https://example.com", "aaaaaaaa", "curl -u "},
		{"curl -u, quoted empty username", `curl -u ':aaaaaaaa' https://example.com`, "aaaaaaaa", "curl -u "},
		{"curl -u, separately quoted user with a space", `curl -u 'ad min':correcthorsebattery https://example.com`, "correcthorse", "curl -u "},
		{"header joined to a quoted part", `curl -H "Cookie: session=abc"'secretvalue' https://x`, "secretvalue", `-H "Cookie: ***" https://x`},
		{"single-quoted header joined to a part", `curl -H 'Cookie: session=abc'"secretvalue" https://x`, "secretvalue", "-H 'Cookie: ***' https://x"},
		{"sh -c, escaped curl -u joined to a part", `sh -c "curl -u \"admin:abc\"'secret part' https://x"`, "secret part", "curl -u "},
		{"docker global options before login", "docker --config /tmp/docker login -u ci -p hunter2 registry.example", "hunter2", "-u ci -p ***"},
		{"helm registry login", "helm registry login reg.example -u ci -p hunter2", "hunter2", "-p ***"},
		{"env var, escaped quote inside", `export DB_PASSWORD="first\"second"`, "second", "DB_PASSWORD=***"},
		{"flag, escaped quote inside", `mysql --password="a\"b c" db`, "b c", "--password=***"},
		{"yaml key, escaped quotes", `printf "password: \"my secret\"\n" > c.yml`, "secret", "password: ***"},
		{"slack webhook", `curl -X POST https://hooks.slack` + `.com/services/T` + `fZ8UzDzV8/BfUkkibjL5/DZPjN0MEQ7wjJJibaZUPgHV7 -d '{}'`, "DZPjN0MEQ7wjJJibaZUPgHV7", "curl -X POST"},
		{"?key= query", `curl "https://maps.example/api?key=abc123&q=x"`, "abc123", "?key=***&q=x"},
		{"&token= query", `curl "https://x.example/a?q=1&token=abc123"`, "abc123", "&token="},
		{"google api key", `curl "https://x?k=AIza` + `PtYgjmUhBel31iEl2hpChYgCfrL1spNxnyV"`, "PtYgjmUhBel31iEl2hpChYgCfrL1spNxnyV", "curl"},
		{"npm token", `npm config set //registry.npmjs.org/:_authToken npm_` + `g9edn581u33xtplpft75v2seh60kvj50ce9u`, "g9edn581u33xtplpft75v2seh60kvj50ce9u", "npm config set"},
		{"hugging face token", `huggingface-cli login --token hf_` + `vSwMFLZDefrESQedUStPKRCsTyQwbDwkNh`, "vSwMFLZDefrESQedUStPKRCsTyQwbDwkNh", "huggingface-cli login"},
		{"stripe restricted key", `stripe listen --api-key rk_live_` + `FdnXsiVpzz63FfkCzJr4i0B3`, "FdnXsiVpzz63FfkCzJr4i0B3", "stripe listen"},
		{"aws temporary key id", `echo ASIA` + `R2WYOJFLJOOA7LQS`, "R2WYOJFLJOOA7LQS", "echo"},
		{"vault s. token", `vault login s.` + `ajAIxNKu8iS2G8NPRVdD53X8`, "ajAIxNKu8iS2G8NPRVdD53X8", "vault login"},
		{"vault hvs. token", `vault login hvs.` + `YYZYn9ZhyiA4uoRgnatmUdjAWtGSU8po_799NksnRH9ucAUsdMlHUvTCQCyEZDz-TddJ8HyS5SUkCnD8zRA9a9SkpXz9w3Q`, "YYZYn9ZhyiA4uoRgnatmUdjAWtGSU8po", "vault login"},
		{"private key block", "printf '-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAx\n-----END RSA PRIVATE KEY-----\n' > k", "MIIEowIBAAKCAQEAx", "-----END RSA PRIVATE KEY-----"},
		{"private key block, cut", "echo '-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA", "b3BlbnNzaC1rZXktdjEAAAAA", "-----BEGIN OPENSSH PRIVATE KEY-----"},
		{"credentials variable", `CREDENTIALS=abc123 ./run`, "abc123", "CREDENTIALS=***"},
		{"_PASS variable", `DB_PASS=abc123 ./run`, "abc123", "DB_PASS=***"},
		{"paws key flag", `unbound-paws login --key pk_` + `T3stOnlyNotARealKey0123456789`, "T3stOnlyNotARealKey", "unbound-paws login --key ***"},
		{"paws key flag equals", `unbound-paws login --key=pk_` + `T3stOnlyNotARealKey0123456789`, "T3stOnlyNotARealKey", "--key=***"},
		{"paws key prefix", `echo pk_` + `T3stOnlyNotARealKey0123456789 | unbound-paws login`, "T3stOnlyNotARealKey", "| unbound-paws login"},
		{"openai key in env", `export OPENAI_API_KEY=sk-` + `proj-ABCDEFGHIJKLMNOPQR`, "ABCDEFGHIJKLMNOPQR", "OPENAI_API_KEY=***"},
		{"generic high-entropy value (gitleaks)", `./run --config client_auth=iB3m03nbqnsGpWLuqIA1id6Vw5DQL05H`, "iB3m03nbqnsGpWLuqIA1id6Vw5DQL05H", "client_auth="},

		// Everyday commands stay readable.
		{"plain test run", `cd web && npm test -- --watch=false 2>&1 | tail -20`, "", "cd web && npm test -- --watch=false 2>&1 | tail -20"},
		{"git push -u", `git push -u origin feat/auth-token-refresh`, "", "git push -u origin feat/auth-token-refresh"},
		{"kubectl", `kubectl get secret app-tls -n prod -o yaml`, "", "kubectl get secret app-tls -n prod -o yaml"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := redact(c.in)
			if c.wantGone != "" && strings.Contains(got, c.wantGone) {
				t.Errorf("redact(%q) = %q, secret %q still present", c.in, got, c.wantGone)
			}
			if c.wantKept != "" && !strings.Contains(got, c.wantKept) {
				t.Errorf("redact(%q) = %q, expected %q to survive for readability", c.in, got, c.wantKept)
			}
		})
	}
}

func TestDescribeCall(t *testing.T) {
	cwd := t.TempDir()
	long := "echo " + strings.Repeat("é", 3000)
	cases := []struct {
		name string
		ev   Event
		want string
	}{
		{"bash is redacted", Event{Tool: "Bash", Target: `AWS_SECRET_ACCESS_KEY=abc123XYZ aws s3 ls`}, "AWS_SECRET_ACCESS_KEY="},
		{"file in the repo", Event{Tool: "Edit", Target: cwd + "/src/a.go", Cwd: cwd}, "Edit src/a.go"},
		{"file outside the repo has no path", Event{Tool: "Write", Target: "/etc/hosts", Cwd: cwd}, "Write"},
		{"mcp names server and tool", Event{Tool: "mcp__claude_ai_Gmail__create_draft"}, "MCP gmail create-draft"},
		{"other tool", Event{Tool: "WebFetch", Target: "https://x.test/?token=1"}, "WebFetch"},
	}
	for _, c := range cases {
		got := DescribeCall(c.ev)
		if !strings.HasPrefix(got, c.want) || strings.Contains(got, "abc123XYZ") || strings.Contains(got, "token") {
			t.Errorf("%s: %q, want prefix %q and no secret", c.name, got, c.want)
		}
	}
	if got := DescribeCall(Event{Tool: "Bash", Target: long}); len(got) > 4096 || !utf8.ValidString(got) {
		t.Errorf("long command: %d bytes, valid %v; want at most 4096 and valid UTF-8", len(got), utf8.ValidString(got))
	}
}

// TestGitleaksRulesCompile pins how many gitleaks rules load and compile in Go's RE2: an update of
// gitleaks/gitleaks.toml that adds, drops or breaks a rule changes these numbers.
func TestGitleaksRulesCompile(t *testing.T) {
	rules := gitleaksRules()
	compiled := 0
	for _, r := range rules {
		if r.compiled() != nil {
			compiled++
		} else {
			t.Logf("does not compile: %s", r.id)
		}
	}
	if len(rules) != 221 || compiled != 221 {
		t.Errorf("gitleaks rules: %d loaded, %d compile; want 221 and 221", len(rules), compiled)
	}
}

// TestRedactStable: redacting twice gives what redacting once does. Sync redacts an already-redacted command again,
// and outcome grading compares redacted targets.
func TestRedactStable(t *testing.T) {
	for _, in := range []string{
		`curl -H "Authorization: Bearer abc.def-123" -u admin:hunter2 https://x`,
		`psql "host=db password='my secret pw'"`,
		`curl -d '{"password":"hunter2","token":"abc"}' https://x`,
		`docker login -u ci -p S3cretPass registry.example`,
		`curl -u "admin:pw" https://x -d '{"k":1}'`,
		`curl -u 'admin:first second' https://x`,
		`sh -c "curl -u \"admin:a b\" https://x"`,
		"DB_PASSWORD=***hunter2 ./run",
		`curl -H "Cookie: session=abc"'secretvalue' https://x`,
		`curl -H 'Cookie: s=a'"b c" https://x`,
		`curl -u 'ad min':pw https://x -d '{"k":1}'`,
		`export GH_TOKEN="ghp_x y" && curl -H "Cookie: s=abc'def" https://x`,
	} {
		once := redact(in)
		if twice := redact(once); twice != once {
			t.Errorf("redact(%q) = %q, but redacting again gives %q", in, once, twice)
		}
	}
}

func BenchmarkRedact(b *testing.B) {
	for i := 0; i < b.N; i++ {
		redact(`cd web && npm test -- --watch=false 2>&1 | tail -20`)
	}
}

// TestGitleaksRules: the gitleaks rules alone mask the provider tokens the paws patterns don't cover.
func TestGitleaksRules(t *testing.T) {
	for _, secret := range []string{
		"AIza" + "PtYgjmUhBel31iEl2hpChYgCfrL1spNxnyV",
		"npm_" + "g9edn581u33xtplpft75v2seh60kvj50ce9u",
		"hf_" + "vSwMFLZDefrESQedUStPKRCsTyQwbDwkNh",
		"rk_live_" + "FdnXsiVpzz63FfkCzJr4i0B3",
		"ASIA" + "R2WYOJFLJOOA7LQS",
		"s." + "ajAIxNKu8iS2G8NPRVdD53X8",
		"hooks.slack" + ".com/services/T" + "fZ8UzDzV8/BfUkkibjL5/DZPjN0MEQ7wjJJibaZUPgHV7",
	} {
		in := "echo " + secret + " | ./use"
		if got := redactGitleaks(in); got != "echo *** | ./use" {
			t.Errorf("redactGitleaks(%q) = %q, want the token masked", in, got)
		}
	}
	// generic-api-key masks its value group only, and only above its entropy.
	if got := redactGitleaks(`./run app.client_auth = "iB3m03nbqnsGpWLuqIA1id6Vw5DQL05H"`); got != `./run app.client_auth = "***"` {
		t.Errorf("generic-api-key: got %q", got)
	}
	if got := redactGitleaks(`./run app.client_auth = "aaaaaaaaaaaa"`); strings.Contains(got, "***") {
		t.Errorf("generic-api-key masked a low-entropy value: %q", got)
	}
}

// TestParseGitleaks: the line scanner reads the same rules a full TOML decode does.
func TestParseGitleaks(t *testing.T) {
	var cfg struct {
		Rules []struct {
			ID          string
			Regex       string
			SecretGroup int
			Entropy     float64
			Keywords    []string
		}
	}
	if _, err := toml.Decode(gitleaksTOML, &cfg); err != nil {
		t.Fatal(err)
	}
	type rule struct {
		id, regex   string
		secretGroup int
		entropy     float64
		keywords    []string
	}
	var want, got []rule
	for _, r := range cfg.Rules {
		if r.Regex == "" {
			continue
		}
		var kws []string
		for _, k := range r.Keywords {
			kws = append(kws, strings.ToLower(k))
		}
		want = append(want, rule{r.ID, r.Regex, r.SecretGroup, r.Entropy, kws})
	}
	for _, r := range parseGitleaks(gitleaksTOML) {
		got = append(got, rule{r.id, r.regex, r.secretGroup, r.entropy, r.keywords})
	}
	for i := range min(len(got), len(want)) {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("rule %d: scanner read %+v, TOML decode %+v", i, got[i], want[i])
		}
	}
	if len(got) != len(want) {
		t.Fatalf("scanner read %d rules, TOML decode %d", len(got), len(want))
	}
}

// TestRedactBounded: a huge heredoc is cut before the patterns run, on a rune boundary.
func TestRedactBounded(t *testing.T) {
	got := redact("TOKEN=abc123 cat <<EOF\n" + strings.Repeat("é", 1<<20))
	if len(got) > maxRedact || !utf8.ValidString(got) || !strings.HasPrefix(got, "TOKEN=***") {
		t.Errorf("redact of a 2 MB command: %d bytes, valid %v, prefix %q", len(got), utf8.ValidString(got), got[:12])
	}
}

// TestGitleaksWholeSecret: where a rule's groups are only parts of its secret, the whole match is masked; where a
// rule's match takes the delimiters on both sides, two secrets one space apart are both masked.
func TestGitleaksWholeSecret(t *testing.T) {
	uuid := "3f2b9c1d-8e7a-4b6c-9d0e-1f2a3b4c5d6e"
	teams := "https://acme.webhook.office" + ".com/webhookb2/" + uuid + "@" + "7c6b5a49-3827-4d1e-8f0a-9b8c7d6e5f4a" +
		"/IncomingWebhook/" + "0a1b2c3d4e5f60718293a4b5c6d7e8f9" + "/" + "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	jwt64 := "ZXlK" + "aGJHY2lPaU" + "pTVXpJMU5pSjkuZXlKemRXSWlPaUl4TWpNME5UWTNPRGt3SW4wLmRCanRUOXo"
	azure1, azure2 := "abc8Q~"+"Xy7KpLm2Qr9Tz4Wv6Nb1Hc3Jd5Fg8Sa0Ek", "def3Q~"+"Mn4Bv7Cx1Zl9Kj2Hg5Fd8Sa6Qw3Er0Ty"
	for _, c := range []struct{ in, want string }{
		{"curl -X POST " + teams + " -d x", "curl -X POST *** -d x"},
		{"echo " + jwt64 + " | base64 -d", "echo *** | base64 -d"},
		{"echo " + azure1 + " " + azure2, "echo *** ***"},
		{"export AWS_BEARER_TOKEN_BEDROCK=" + "bedrock-api-key-" + "YmVkcm9jay5hbWF6b25hd3MuY29t" + "Lz9BY3Rpb249Q2FsbFdpdGhCZWFyZXJUb2tlbiZYLUFtei1EYXRlPTIw" + " && run", "export AWS_BEARER_TOKEN_BEDROCK=*** && run"},
	} {
		if got := redactGitleaks(c.in); got != c.want {
			t.Errorf("redactGitleaks(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
