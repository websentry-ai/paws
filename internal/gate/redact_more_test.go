package gate

import (
	"strings"
	"testing"
)

// Secrets the re-check of v0.5.1 found uploaded as typed: paws's own device token, and passwords given to commands
// in the shapes below. Each value must go; the readable part stays.
func TestRedactMoreSecrets(t *testing.T) {
	tok := "paws_" + "Zq3vN8xK1mP0aB7cD9eF2gH4iJ6kL5nO8pQ1rS3tU0w" // token_urlsafe(32): 43 characters
	for _, c := range []struct{ name, in, gone, kept string }{
		{"paws token echoed", "echo " + tok, tok[5:], "echo"},
		{"paws token exported", "export PAWS_DEVICE=" + tok + " && unbound-paws sync", tok[5:], "unbound-paws sync"},
		{"paws token in a comment", "unbound-paws sync # token " + tok, tok[5:], "# token"},
		{"redis-cli -a", "redis-cli -h cache -a S3cretRedis ping", "S3cretRedis", "redis-cli -h cache -a"},
		{"redis-cli --pass", "redis-cli --pass S3cretRedis ping", "S3cretRedis", "--pass"},
		{"sqlcmd -P", "sqlcmd -S db -U sa -P S3cretSql -Q 'select 1'", "S3cretSql", "-U sa -P"},
		{"ldapsearch -w", "ldapsearch -x -D cn=admin -w S3cretLdap -b dc=x", "S3cretLdap", "-D cn=admin -w"},
		{"zip -P", "zip -P S3cretZip out.zip notes.txt", "S3cretZip", "out.zip notes.txt"},
		{"unzip -P", "unzip -P S3cretZip out.zip", "S3cretZip", "out.zip"},
		{"smbclient -U user%pw", "smbclient //srv/share -U alice%S3cretSmb -c ls", "S3cretSmb", "-U alice%"},
		{"smbclient quoted user with a space", "smbclient //srv/share -U 'Alice Smith%S3cretSmb' -c ls", "S3cretSmb", "-U 'Alice Smith%"},
		{"smbclient double-quoted, escaped quote in the password", `smbclient //srv/share -U "Alice Smith%p\"q S3cretSmb" -c ls`, "S3cretSmb", "-c ls"},
		{"smbclient quoted, a fragment joined after", "smbclient //srv/share -U 'Alice Smith%pw'S3cretSmb -c ls", "S3cretSmb", "-c ls"},
		{"smbclient double-quoted user", `smbclient //srv/share -U "Alice Smith%S3cretSmb" -c ls`, "S3cretSmb", `-U "Alice Smith%`},
		{"htpasswd -b", "htpasswd -b .htpasswd alice S3cretHt", "S3cretHt", "htpasswd -b .htpasswd alice"},
		{"htpasswd -nb", "htpasswd -nbB alice S3cretHt && echo done", "S3cretHt", "&& echo done"},
		{"curl --cookie", `curl --cookie "sessionid=S3cretCookie" https://x`, "S3cretCookie", "https://x"},
		{"curl -b", "curl -b sessionid=S3cretCookie https://x", "S3cretCookie", "https://x"},
		{"curl -b, quoted cookie name", "curl -b 'session'=S3cretCookie https://x", "S3cretCookie", "https://x"},
		{"curl -b, joined quoted parts", "curl -b session=abc'S3cretPart' https://x", "S3cretPart", "https://x"},
		{"ini password, spaces", "printf '[client]\\npassword = S3cretIni\\n' > ~/.my.cnf", "S3cretIni", "[client]"},
		{"ini password in a heredoc", "cat > .pgpass.ini <<EOF\n[db]\npassword = S3cretIni\nEOF", "S3cretIni", "[db]"},
		{"ini password, quoted", `echo "db_password = S3cretIni" >> app.ini`, "S3cretIni", ">> app.ini"},
		{"export PASS", "export PASS=S3cretPass && ./deploy.sh", "S3cretPass", "./deploy.sh"},
		{"export DB_PASSWORD", "export DB_PASSWORD=S3cretPass", "S3cretPass", "DB_PASSWORD="},
		{"echo into --password-stdin", "echo S3cretDocker | docker login -u bot --password-stdin ghcr.io", "S3cretDocker", "--password-stdin ghcr.io"},
		{"printf %s\\n into --password-stdin", `printf '%s\n' 'S3cretDocker' | docker login --password-stdin -u bot ghcr.io`, "S3cretDocker", "ghcr.io"},
		{"printf into --password-stdin", "printf '%s' 'S3cretDocker' | podman login --password-stdin -u bot quay.io", "S3cretDocker", "quay.io"},
		{"url password with @", "curl https://admin:p@ssw0rd123@host.example/api", "ssw0rd123", "@host.example/api"},
		{"url password with /", "git clone https://oauth2:abc/def+ghi@gitlab.com/x.git", "def+ghi", "@gitlab.com/x.git"},
		{"url password before a scoped IPv6 host", "curl https://alice:S3cretV6@[fe80::1%25en0]:8443/", "S3cretV6", "@[fe80::1%25en0]:8443/"},
		{"url password before an underscore host", "curl https://alice:S3cretUs@my_host.internal/x", "S3cretUs", "@my_host.internal/x"},
		{"url password before an IPv6 host", "curl https://alice:S3cretV6@[::1]:8443/", "S3cretV6", "@[::1]:8443/"},
		{"url password, @ in the path", "curl https://u:S3cretUrl@host.example/a@b", "S3cretUrl", "@b"},
		{"url password with @ and :", "curl https://alice:abc@def:S3cretUrl@host.example/", "S3cretUrl", "@host.example/"},
		{"ini password, single-quoted with a backslash in a printf", `printf "[client]\npassword = 'S3cret\Ini'\n" > my.cnf`, "S3cret", "> my.cnf"},
		{"ini password, single-quoted in a printf", `printf "[client]\npassword = 'S3cretIni'\n" > my.cnf`, "S3cretIni", "> my.cnf"},
		{"ini password, space after = only", `echo "password= S3cretIni" >> app.ini`, "S3cretIni", ">> app.ini"},
		{"ini password, double-quoted in single quotes", `echo 'password = "S3cretIni"' >> app.ini`, "S3cretIni", ">> app.ini"},
		{"ini password, escaped quotes in double quotes", `echo "password = \"S3cretIni\"" >> app.ini`, "S3cretIni", ">> app.ini"},
		{"htpasswd -nb, then a comment", "htpasswd -nb alice S3cretHt # make the user", "S3cretHt", "# make the user"},
		{"htpasswd -nb, escaped space", `htpasswd -nb alice S3cretHt\ two > .htpasswd`, "S3cretHt", "> .htpasswd"},
		{"htpasswd -nb, joined quoted parts", "htpasswd -nb alice ab'S3cretHt' > .htpasswd", "S3cretHt", "> .htpasswd"},
		{"htpasswd -nb into a file", "htpasswd -nb alice S3cretHt > .htpasswd", "S3cretHt", "> .htpasswd"},
		{"htpasswd -b, stderr redirected", "htpasswd -b .htpasswd alice S3cretHt 2>/dev/null", "S3cretHt", "2>/dev/null"},
		{"ini password, double-quoted in a printf", `printf '[client]\npassword = "S3cretIni"\n' > my.cnf`, "S3cretIni", "> my.cnf"},
		{"ini password, single-quoted in echo", `echo "password = 'S3cretIni'" >> app.ini`, "S3cretIni", ">> app.ini"},
	} {
		got := redact(c.in)
		if strings.Contains(got, c.gone) {
			t.Errorf("%s: %q survived in %q", c.name, c.gone, got)
		}
		if c.kept != "" && !strings.Contains(got, c.kept) {
			t.Errorf("%s: %q should stay readable in %q", c.name, c.kept, got)
		}
	}
}

// Normal commands near those shapes stay as typed.
func TestRedactKeepsNormalCommands(t *testing.T) {
	for _, in := range []string{
		"redis-cli -h cache ping", "zip -r out.zip src", "unzip out.zip -d build", "sqlcmd -S db -Q 'select 1'",
		"ldapsearch -x -b dc=example", "smbclient -L //srv -N", "htpasswd -v .htpasswd alice",
		"curl -b cookies.txt https://x", "psql -d paws_portal_checks_test", "createdb paws_prodcopy_old_20261201",
		"echo hello | grep h", "export PATH=$PATH:/opt/bin", "git log --author=alice@example.com",
		"curl https://example.com/a@b", "ssh git@github.com", "if [ $a == $b ]; then echo eq; fi",
	} {
		if got := redact(in); got != in {
			t.Errorf("%q changed to %q", in, got)
		}
	}
}
