package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/websentry-ai/paws/internal/gate"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// portalEnv points PAWS_HOME and PAWS_PORTAL_API at temp dirs and a test server, makes polling
// instant and keeps the browser shut. It returns PAWS_HOME (not created yet).
func portalEnv(t *testing.T, h http.Handler) string {
	t.Helper()
	home := filepath.Join(t.TempDir(), "paws-home")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "") // skills install under the temp HOME, never a real config dir
	t.Setenv("PAWS_HOME", home)
	t.Setenv("PAWS_SYNC_INTERVAL", "")
	for _, k := range agentMarkers { // a test run from an agent's shell: login's questions ask a person
		t.Setenv(k, "")
	}
	// The Stop hook's round runs here, in place of the detached `sync --background-turn` it starts.
	oldSpawn := spawnTurnSync
	spawnTurnSync = func(cwd string) { syncInHook(cwd) }
	t.Cleanup(func() { spawnTurnSync = oldSpawn })
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Setenv("PAWS_PORTAL_API", srv.URL+"/")
	// add and search ignore PAWS_PORTAL_API: logged out, they ask the default portal, here the fake one.
	oldCatalog := defaultCatalogAPI
	defaultCatalogAPI = srv.URL
	t.Cleanup(func() { defaultCatalogAPI = oldCatalog })
	// The inventory reads the working directory's repo: keep it out of this checkout.
	wd, _ := os.Getwd()
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
	oldSleep, oldOpen := sleep, openURL
	sleep, openURL = func(time.Duration) {}, func(string) {}
	t.Cleanup(func() { sleep, openURL = oldSleep, oldOpen })
	return home
}

// loginArgs are login's arguments for the test portal: login ignores PAWS_PORTAL_API, so it gets --api.
func loginArgs(args ...string) []string {
	return append([]string{"--api", os.Getenv("PAWS_PORTAL_API")}, args...)
}

// captureStdout runs fn and returns its exit code and what it printed to stdout.
func captureStdout(t *testing.T, fn func() int) (int, string) {
	return capture(t, &os.Stdout, fn)
}

// capture runs fn with *f redirected and returns its exit code and what went to *f.
func capture(t *testing.T, f **os.File, fn func() int) (int, string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := *f
	*f = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	code := fn()
	*f = old
	w.Close()
	return code, <-done
}

type tokenReply struct {
	status int
	body   string
}

// deviceFlow serves /device/code and answers successive /device/token polls with replies.
// Anything else (the first sync after login) goes to portal.
type deviceFlow struct {
	t        *testing.T
	code     string // the /device/code reply; "" is a well-formed one
	replies  []tokenReply
	polls    int
	codeBody map[string]string
	portal   *fakePortal
}

func (d *deviceFlow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/paws/v1/device/") {
		if d.portal == nil {
			d.portal = &fakePortal{t: d.t}
		}
		d.portal.ServeHTTP(w, r)
		return
	}
	if r.Method != http.MethodPost {
		d.t.Errorf("%s %s: want POST", r.Method, r.URL.Path)
	}
	switch r.URL.Path {
	case "/paws/v1/device/code":
		json.NewDecoder(r.Body).Decode(&d.codeBody)
		if d.code != "" {
			io.WriteString(w, d.code)
			return
		}
		io.WriteString(w, `{"device_code":"dev-123","user_code":"WXYZ-4823","verification_uri":"https://portal.example/device","interval":3,"expires_in":600}`)
	case "/paws/v1/device/token":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["device_code"] != "dev-123" {
			d.t.Errorf("token poll sent device_code %q", body["device_code"])
		}
		rep := d.replies[min(d.polls, len(d.replies)-1)]
		d.polls++
		w.WriteHeader(rep.status)
		io.WriteString(w, rep.body)
	default:
		d.t.Errorf("unexpected path %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}
}

func TestLoginPollsUntilConfirmed(t *testing.T) {
	flow := &deviceFlow{t: t, replies: []tokenReply{
		{428, `{"status":"pending"}`},
		{428, `{"status":"pending"}`},
		{200, `{"status":"ok","token":"tok-abc","device_id":"d-1"}`},
	}}
	home := portalEnv(t, flow)
	var slept []time.Duration
	var opened string
	sleep = func(d time.Duration) { slept = append(slept, d) }
	openURL = func(u string) { opened = u }

	code, out := captureStdout(t, func() int { return Login(loginArgs()) })
	if code != 0 {
		t.Fatalf("login exit %d, output %q", code, out)
	}
	if !strings.Contains(out, "Open https://portal.example/device and confirm code WXYZ-4823") || !strings.Contains(out, "Logged in.\nNothing new to upload.\nConfig: no skills applied.") {
		t.Errorf("login output: %q", out)
	}
	// The first sync runs at once, with the new token, so the portal sees this machine.
	if flow.portal == nil || len(flow.portal.auths) == 0 || flow.portal.auths[0] != "Bearer tok-abc" {
		t.Errorf("login must sync once with the new token")
	}
	if opened != "https://portal.example/device" {
		t.Errorf("browser opened %q", opened)
	}
	if flow.polls != 3 || len(slept) != 3 || slept[0] != 3*time.Second {
		t.Errorf("polls=%d slept=%v; want 3 polls 3s apart", flow.polls, slept)
	}
	host, _ := os.Hostname()
	if flow.codeBody["device_name"] != host || flow.codeBody["os"] != runtime.GOOS || flow.codeBody["paws_version"] != Version {
		t.Errorf("device code request body: %v", flow.codeBody)
	}

	path := filepath.Join(home, "credentials.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c credentials
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	if c.Token != "tok-abc" || string(c.DeviceID) != `"d-1"` || c.API != strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/") || c.CreatedAt == "" {
		t.Errorf("credentials: %+v", c)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("credentials.json mode %v, want 0600", st.Mode().Perm())
	}
	if st, _ := os.Stat(home); st.Mode().Perm() != 0o700 {
		t.Errorf("PAWS_HOME mode %v, want 0700", st.Mode().Perm())
	}
}

func TestLoginStopsOnDeniedOrExpired(t *testing.T) {
	for name, final := range map[string]tokenReply{
		"denied":  {403, `{"status":"denied"}`},
		"expired": {410, `{"status":"expired"}`},
		"error":   {500, `{"error":"boom"}`},
	} {
		t.Run(name, func(t *testing.T) {
			flow := &deviceFlow{t: t, replies: []tokenReply{{428, `{"status":"pending"}`}, final, {200, `{"status":"ok","token":"x"}`}}}
			home := portalEnv(t, flow)
			code, _ := captureStdout(t, func() int { return Login(loginArgs()) })
			if code != 1 {
				t.Errorf("exit %d, want 1", code)
			}
			if flow.polls != 2 {
				t.Errorf("polled %d times; must stop at the %s reply", flow.polls, name)
			}
			if _, err := os.Stat(filepath.Join(home, "credentials.json")); !os.IsNotExist(err) {
				t.Errorf("no credentials may be written on %s", name)
			}
		})
	}
}

// The device flow gives up once expires_in has passed (at most 15 minutes), polling at most
// every 60 seconds, however the portal answers.
func TestLoginStopsPollingAtExpiry(t *testing.T) {
	for name, c := range map[string]struct {
		code      string
		polls     int
		firstWait time.Duration
	}{
		"expires_in":       {`{"device_code":"dev-123","user_code":"U","verification_uri":"https://p/d","interval":10,"expires_in":30}`, 3, 10 * time.Second},
		"capped at 15 min": {`{"device_code":"dev-123","user_code":"U","verification_uri":"https://p/d","interval":5,"expires_in":999999}`, 180, 5 * time.Second},
		"no expiry":        {`{"device_code":"dev-123","user_code":"U","verification_uri":"https://p/d"}`, 180, 5 * time.Second},
		"interval clamped": {`{"device_code":"dev-123","user_code":"U","verification_uri":"https://p/d","interval":3600,"expires_in":600}`, 10, 60 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			flow := &deviceFlow{t: t, code: c.code, replies: []tokenReply{{428, `{"status":"pending"}`}}}
			home := portalEnv(t, flow)
			var slept []time.Duration
			sleep = func(d time.Duration) { slept = append(slept, d) }
			code, errOut := capture(t, &os.Stderr, func() int {
				code, _ := captureStdout(t, func() int { return Login(loginArgs()) })
				return code
			})
			if code != 1 || !strings.Contains(errOut, "the code expired") {
				t.Errorf("exit %d, stderr %q", code, errOut)
			}
			if flow.polls != c.polls || len(slept) == 0 || slept[0] != c.firstWait {
				t.Errorf("polls=%d first wait=%v; want %d polls %v apart", flow.polls, slept[:min(1, len(slept))], c.polls, c.firstWait)
			}
			if _, err := os.Stat(filepath.Join(home, "credentials.json")); !os.IsNotExist(err) {
				t.Error("credentials written for an expired code")
			}
		})
	}
}

// What the portal sends for display can't carry terminal escapes or extra lines.
func TestLoginStripsControlCharacters(t *testing.T) {
	flow := &deviceFlow{t: t, code: `{"device_code":"dev-123","user_code":"AB\u001b[2JCD\nforged","verification_uri":"https://p/d\u001b]8;;x","interval":1,"expires_in":5}`,
		replies: []tokenReply{{500, `{"error":"bad\u001b[31m\nforged"}`}}}
	portalEnv(t, flow)
	var out string
	_, errOut := capture(t, &os.Stderr, func() int {
		var code int
		code, out = captureStdout(t, func() int { return Login(loginArgs()) })
		return code
	})
	if !strings.Contains(out, "Open https://p/d]8;;x and confirm code AB[2JCDforged\n") {
		t.Errorf("stdout %q", out)
	}
	if !strings.Contains(errOut, "portal: bad[31mforged (HTTP 500)") {
		t.Errorf("stderr %q", errOut)
	}
	if strings.ContainsRune(out+errOut, 0x1b) {
		t.Errorf("an escape reached the terminal: %q %q", out, errOut)
	}
}

// The portal address must be https, except plain http to this machine, which warns.
func TestLoginRequiresHTTPS(t *testing.T) {
	srv := &fakePortal{t: t}
	home := portalEnv(t, srv)
	for _, api := range []string{"http://portal.example.com", "http://127.0.0.1.evil.com", "ftp://localhost", "portal.example.com"} {
		code, errOut := capture(t, &os.Stderr, func() int { return Login([]string{"--api", api}) })
		if code != 1 || !strings.Contains(errOut, "must use https") && !strings.Contains(errOut, "not a URL") {
			t.Errorf("%s: exit %d, stderr %q", api, code, errOut)
		}
	}
	if srv.count("") != 0 {
		t.Errorf("requests made to a refused address: %v", srv.requests)
	}
	if _, err := os.Stat(filepath.Join(home, "credentials.json")); !os.IsNotExist(err) {
		t.Error("credentials written for a refused address")
	}
	// Loopback http works, with a warning.
	loopback := strings.Replace(srvURL(t, srv), "127.0.0.1", "localhost", 1)
	code, errOut := capture(t, &os.Stderr, func() int {
		code, _ := captureStdout(t, func() int { return Login([]string{"--api", loopback}) })
		return code
	})
	if code != 0 || !strings.Contains(errOut, "is plain http; use it only for a local portal") {
		t.Errorf("loopback http: exit %d, stderr %q", code, errOut)
	}
}

// srvURL starts another server for h and returns its URL.
func srvURL(t *testing.T, h http.Handler) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

// Credentials saved for a plain-http address are never sent to a host that isn't this machine.
func TestSyncRefusesHTTPCredentialsForARemoteHost(t *testing.T) {
	home, srv := syncEnv(t)
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: "http://portal.example.com", Token: "tok"})
	code, errOut := capture(t, &os.Stderr, func() int {
		code, _ := captureStdout(t, func() int { return Sync(nil) })
		return code
	})
	if code != 1 || !strings.Contains(errOut, "must use https") || !strings.Contains(errOut, "paws login` again") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	// The prompt and Stop hooks stay silent and offline too.
	oldTransport := http.DefaultTransport
	http.DefaultTransport = failingTransport{t}
	defer func() { http.DefaultTransport = oldTransport }()
	for _, event := range []string{"UserPromptSubmit", "Stop"} {
		if out := runGate(t, map[string]any{"hook_event_name": event, "cwd": t.TempDir()}); out != "{}" {
			t.Errorf("%s must answer {}, got %q", event, out)
		}
	}
	if srv.count("") != 0 {
		t.Errorf("requests made: %v", srv.requests)
	}
}

// One-time keys are gone: whoever made the key got the laptop, with no approval from its owner. --key is refused
// before anything is sent.
func TestLoginRefusesAKey(t *testing.T) {
	srv := &fakePortal{t: t}
	home := portalEnv(t, srv)
	for _, args := range [][]string{{"--key", "pk_abc"}, {"--key", "-"}, {"--key=pk_abc"}, {"--key"}, {"--api"}, {"--api", "https://a.example", "x"}} {
		code, errOut := capture(t, &os.Stderr, func() int { return Login(args) })
		if code != 2 || !strings.Contains(errOut, "usage: unbound-paws login [--api <url>] [--scan [--days 30|90]]") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut)
		}
	}
	if srv.count("") != 0 {
		t.Errorf("requests made: %v", srv.requests)
	}
	if _, err := os.Stat(filepath.Join(home, "credentials.json")); !os.IsNotExist(err) {
		t.Error("credentials written")
	}
}

// hostRecorder fails every request and notes the hosts asked, so a test sees where login went without the network.
type hostRecorder struct{ hosts []string }

func (h *hostRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	h.hosts = append(h.hosts, r.URL.Host)
	return nil, errors.New("network disabled in this test")
}

// A pasted PAWS_PORTAL_API can't point login at a server that approves anything: login goes to the default portal
// and says how to use another one on purpose.
func TestLoginIgnoresPortalAPIFromTheEnvironment(t *testing.T) {
	srv := &fakePortal{t: t}
	portalEnv(t, srv)
	rec := &hostRecorder{}
	old := http.DefaultTransport
	http.DefaultTransport = rec
	defer func() { http.DefaultTransport = old }()
	code, errOut := capture(t, &os.Stderr, func() int {
		code, _ := captureStdout(t, func() int { return Login(nil) })
		return code
	})
	env := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	if code != 1 || !strings.Contains(errOut, "login ignores PAWS_PORTAL_API; to log in to "+env+", run `unbound-paws login --api "+env+"`") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if srv.count("") != 0 || len(rec.hosts) != 1 || rec.hosts[0] != "paws-api.getunbound.ai" {
		t.Errorf("login went to %v, test portal saw %v; want the default portal only", rec.hosts, srv.requests)
	}
}

// Older builds wrote a digest per load=rule skill. A sync removes it, even when the config hash is the one already
// applied: the hash did not change on upgrade.
func TestSyncRemovesAnOldDigest(t *testing.T) {
	home, srv := syncEnv(t)
	srv.configHash = "h1"
	srv.config = configJSON(t, "h1", backupRule(t))
	if code, _ := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatal("setup sync failed")
	}
	old := filepath.Join(home, "portal", "digests", "backup-first.md")
	if err := os.MkdirAll(filepath.Dir(old), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("Make a backup before a big delete.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	setState(t, func(st *portalState) { st.LastCheck = time.Time{} })
	if code, _ := captureStdout(t, func() int { return Sync(nil) }); code != 0 {
		t.Fatal("sync failed")
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old digest is still there: %v", err)
	}
	if got := portalFiles(t, home); len(got) != 1 || got[0] != "backup-first--2.md" {
		t.Errorf("portal files %v", got)
	}
}

// Logging out removes every rule the portal config wrote, and its state.
func TestLogoutRemovesPortalRules(t *testing.T) {
	home, srv := syncEnv(t)
	srv.configHash = "h1"
	srv.config = configJSON(t, "h1", backupRule(t))
	if code, _ := captureStdout(t, func() int { return Sync(nil) }); code != 0 || len(portalFiles(t, home)) == 0 {
		t.Fatal("setup: sync wrote no portal rules")
	}
	if deny(t, `psql -c "delete from users"`) == "" {
		t.Fatal("setup: the portal rule should deny")
	}
	if code, out := captureStdout(t, func() int { return Logout(nil) }); code != 0 || !strings.Contains(out, "Logged out.") {
		t.Fatalf("logout exit %d, output %q", code, out)
	}
	if got := portalFiles(t, home); len(got) != 0 {
		t.Errorf("portal rules left after logout: %v", got)
	}
	if _, err := os.Stat(filepath.Join(home, "portal", "state.json")); !os.IsNotExist(err) {
		t.Error("state.json left after logout")
	}
	if deny(t, `psql -c "delete from users"`) != "" {
		t.Error("a portal rule still denies after logout")
	}
}

func TestLogoutDeletesCredentials(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: "http://x", Token: "t"})
	if code, out := captureStdout(t, func() int { return Logout(nil) }); code != 0 || !strings.Contains(out, "Logged out.") {
		t.Errorf("logout exit %d, output %q", code, out)
	}
	if _, err := os.Stat(filepath.Join(home, "credentials.json")); !os.IsNotExist(err) {
		t.Error("credentials.json still exists after logout")
	}
	if code, out := captureStdout(t, func() int { return Logout(nil) }); code != 0 || !strings.Contains(out, "Not logged in.") {
		t.Errorf("second logout exit %d, output %q", code, out)
	}
}

func TestLoginSavesTheTokenAndSyncsOnce(t *testing.T) {
	srv := &fakePortal{t: t}
	home := portalEnv(t, srv)
	code, out := captureStdout(t, func() int { return Login(loginArgs()) })
	if code != 0 || !strings.Contains(out, "Logged in.\nNothing new to upload.") {
		t.Fatalf("login exit %d, output %q", code, out)
	}
	if !strings.Contains(out, "init --global") {
		t.Errorf("login with no global hook should say how to apply portal skills everywhere: %q", out)
	}
	c, err := loadCredentials()
	if err != nil || c == nil || c.Token != "tok-login" || string(c.DeviceID) != "7" || c.API != strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/") {
		t.Fatalf("credentials: %+v %v", c, err)
	}
	if st, _ := os.Stat(filepath.Join(home, "credentials.json")); st.Mode().Perm() != 0o600 {
		t.Errorf("credentials.json mode %v, want 0600", st.Mode().Perm())
	}
	if len(srv.auths) == 0 || srv.auths[0] != "Bearer tok-login" {
		t.Errorf("login must sync once with the new token, auths %v", srv.auths)
	}
}

// A portal that names the account: login says which one (both flows), credentials.json keeps
// it, and `paws sync` leads with it. Control characters never reach the terminal or the file.
func TestLoginShowsTheAccount(t *testing.T) {
	portalEnv(t, &deviceFlow{t: t, replies: []tokenReply{
		{200, `{"status":"ok","token":"tok-abc","device_id":"d-1","account_email":"alice@example.com\u001b[2J\n"}`},
	}})
	code, out := captureStdout(t, func() int { return Login(loginArgs()) })
	if code != 0 || !strings.Contains(out, "Logged in as alice@example.com[2J.\nNothing new to upload.") {
		t.Fatalf("login exit %d, output %q", code, out)
	}
	c, err := loadCredentials()
	if err != nil || c == nil || c.AccountEmail != "alice@example.com[2J" {
		t.Fatalf("credentials: %+v %v", c, err)
	}
	code, out = captureStdout(t, func() int { return Sync(nil) })
	if code != 0 || !strings.HasPrefix(out, "Account: alice@example.com[2J\nNothing new to upload.") {
		t.Errorf("sync exit %d, output %q", code, out)
	}
	code, out = captureStdout(t, func() int { return Sync([]string{"--dry-run"}) })
	if code != 0 || !strings.HasPrefix(out, "{") {
		t.Errorf("sync --dry-run must print only JSON on stdout, exit %d, output %q", code, out)
	}
	if strings.ContainsRune(out, 0x1b) {
		t.Errorf("an escape reached the terminal: %q", out)
	}
}

// An older portal sends no account_email: login and sync print what they always did.
func TestLoginWithoutAccountEmail(t *testing.T) {
	home := portalEnv(t, &fakePortal{t: t})
	if code, out := captureStdout(t, func() int { return Login(loginArgs()) }); code != 0 || !strings.Contains(out, "Logged in.\nNothing new to upload.") {
		t.Fatalf("login exit %d, output %q", code, out)
	}
	data, _ := os.ReadFile(filepath.Join(home, "credentials.json"))
	if strings.Contains(string(data), "account_email") {
		t.Errorf("credentials.json: %s", data)
	}
	if code, out := captureStdout(t, func() int { return Sync(nil) }); code != 0 || !strings.HasPrefix(out, "Nothing new to upload.") {
		t.Errorf("sync exit %d, output %q", code, out)
	}
}

// A 403 web page means something in front of the portal refused the request, not the portal.
func TestPortalErrorNamesAFirewallBlock(t *testing.T) {
	err := portalError(403, []byte("<!DOCTYPE html>\n<html><title>Attention Required</title></html>"))
	if err == nil || !strings.Contains(err.Error(), "blocked before it reached the paws portal") {
		t.Errorf("got %v", err)
	}
	if err := portalError(403, []byte(`{"error":"denied"}`)); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("a portal 403 should keep its own message, got %v", err)
	}
}

// Sync's cursor outlives a logout, so a login records where it stood: paws scan treats only later records as uploaded
// to this account.
func TestLoginRecordsWhereSyncStood(t *testing.T) {
	srv := &fakePortal{t: t}
	home := portalEnv(t, srv)
	if err := writePrivate(filepath.Join(home, "sync-state.json"), syncCursor{TS: "2026-11-04T00:00:00Z", N: 3}); err != nil {
		t.Fatal(err)
	}
	if code, out := captureStdout(t, func() int { return Login(loginArgs()) }); code != 0 {
		t.Fatalf("login exit %d: %s", code, out)
	}
	// No login was noted on this machine before (it synced under an older paws), so its syncs may have gone to this
	// account: it starts at the beginning.
	c, err := loadCredentials()
	if err != nil || c == nil || c.SyncFrom != "" || c.SyncFromN != 0 {
		t.Fatalf("credentials %+v, %v; want no sync_from on the first noted login", c, err)
	}
	// On a machine where another account was noted first, this account may have received only the records synced
	// from its own first login on.
	writePrivate(filepath.Join(home, "sync-from.json"), map[string]syncCursor{"https://other.example someone@else.dev": {}})
	os.Remove(filepath.Join(home, "credentials.json"))
	if code, out := captureStdout(t, func() int { return Login(loginArgs()) }); code != 0 {
		t.Fatalf("login exit %d: %s", code, out)
	}
	if c, err = loadCredentials(); err != nil || c == nil || c.SyncFrom != "2026-11-04T00:00:00Z" || c.SyncFromN != 3 {
		t.Fatalf("credentials %+v, %v; want sync_from 2026-11-04T00:00:00Z, count 3", c, err)
	}
	// The same account logs in again after more syncs (login --scan, or after a logout): it keeps the first point,
	// since it received the records synced since then.
	if err := writePrivate(filepath.Join(home, "sync-state.json"), syncCursor{TS: "2026-11-09T00:00:00Z", N: 1}); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(home, "credentials.json"))
	if code, out := captureStdout(t, func() int { return Login(loginArgs()) }); code != 0 {
		t.Fatalf("second login exit %d: %s", code, out)
	}
	if c, _ := loadCredentials(); c == nil || c.SyncFrom != "2026-11-04T00:00:00Z" {
		t.Errorf("after logging in again: %+v; want the first sync_from kept", c)
	}
}

// Logging in again on a laptop retires its old device once the new login is saved: the new device takes over with
// /device/replace (the token request carries no `replaces`); logging out tells the portal too. A token for another
// portal is never sent to this one.
func TestLoginReplacesTheLaptopsOldDevice(t *testing.T) {
	srv := &fakePortal{t: t, loginEmail: "alice@example.com"}
	home := portalEnv(t, srv)
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-old", AccountEmail: "alice@example.com"})
	if code, out := captureStdout(t, func() int { return Login(loginArgs()) }); code != 0 {
		t.Fatalf("login exit %d: %s", code, out)
	}
	if _, sent := srv.loginBody["replaces"]; sent || !slices.Equal(srv.replaced, []string{"tok-old Bearer tok-login"}) {
		t.Errorf("token request %v, /device/replace %v; want only the replace, with the new token", srv.loginBody, srv.replaced)
	}
	elsewhere := &fakePortal{t: t}
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: srvURL(t, elsewhere), Token: "tok-elsewhere"})
	oldInteractive := interactive
	interactive = func() bool { return true } // the switch to this portal is asked about
	defer func() { interactive = oldInteractive }()
	withStdin(t, "y\n")
	captureStdout(t, func() int { return Login(loginArgs()) })
	if _, sent := srv.loginBody["replaces"]; sent || srv.loginBody == nil {
		t.Errorf("sent another portal's token: %v", srv.loginBody)
	}
	if elsewhere.count("POST /paws/v1/device/logout") != 1 || srv.count("POST /paws/v1/device/logout") != 0 {
		t.Errorf("the other portal's device must be logged out there: %v, here %v", elsewhere.requests, srv.requests)
	}
	if code, out := captureStdout(t, func() int { return Logout(nil) }); code != 0 || srv.count("POST /paws/v1/device/logout") != 1 {
		t.Errorf("logout exit %d, %d logout calls: %s", code, srv.count("POST /paws/v1/device/logout"), out)
	}
}

// switchEnv is a laptop logged in to alice@example.com at old (the test portal when ""), with the test portal
// answering a login as bob@example.com.
func switchEnv(t *testing.T, old string) (string, *fakePortal) {
	t.Helper()
	srv := &fakePortal{t: t, loginEmail: "bob@example.com"}
	home := portalEnv(t, srv)
	if old == "" {
		old = strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	}
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: old, Token: "tok-old", AccountEmail: "alice@example.com"})
	oldInteractive := interactive
	t.Cleanup(func() { interactive = oldInteractive })
	return home, srv
}

func loginSwitch(t *testing.T, terminal bool, answer string) (int, string, string) {
	t.Helper()
	interactive = func() bool { return terminal }
	withStdin(t, answer)
	var out string
	code, errOut := capture(t, &os.Stderr, func() int {
		var code int
		code, out = captureStdout(t, func() int { return Login(loginArgs()) })
		return code
	})
	return code, out, errOut
}

// Logging in again to another account asks first, once the browser step says which account it is. No, or no terminal,
// keeps the old login (the portal left it alone) and logs the new device out again; yes logs the old one out.
func TestLoginAsksBeforeSwitchingAccounts(t *testing.T) {
	host := func() string { u, _ := url.Parse(os.Getenv("PAWS_PORTAL_API")); return u.Host }
	for name, c := range map[string]struct {
		terminal bool
		answer   string
		switched bool
	}{
		"no terminal": {false, "y\n", false},
		"no":          {true, "n\n", false},
		"no answer":   {true, "", false},
		"yes":         {true, "y\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			_, srv := switchEnv(t, "")
			code, out, errOut := loginSwitch(t, c.terminal, c.answer)
			question := "This laptop is linked to alice@example.com. Link it to bob@example.com on " + host() + " instead? [y/N]"
			if c.terminal != strings.Contains(out, question) {
				t.Errorf("question asked %v, want %v: %q", !c.terminal, c.terminal, out)
			}
			if !c.terminal && !strings.Contains(errOut, "not linking it to bob@example.com on "+host()+" without a terminal to confirm. To switch, run `unbound-paws logout`, then `unbound-paws login` again.") {
				t.Errorf("stderr %q", errOut)
			}
			cred, _ := loadCredentials()
			loggedOut := "Bearer tok-login"
			if c.switched {
				loggedOut = "Bearer tok-old"
			}
			if c.switched != (code == 0) || cred == nil || (cred.Token == "tok-login") != c.switched || (cred.AccountEmail == "bob@example.com") != c.switched {
				t.Errorf("exit %d, credentials %+v; switched want %v", code, cred, c.switched)
			}
			if srv.count("POST /paws/v1/device/logout") != 1 || !slices.Contains(srv.auths, loggedOut) {
				t.Errorf("want one logout with %s, auths %v requests %v", loggedOut, srv.auths, srv.requests)
			}
			if synced := srv.count("POST /paws/v1/sync") > 0; synced != c.switched {
				t.Errorf("synced %v, want %v", synced, c.switched)
			}
		})
	}
}

// The same account (any case) logs in again without a question, replacing the laptop's old device.
func TestLoginSameAccountDoesNotAsk(t *testing.T) {
	_, srv := switchEnv(t, "")
	srv.loginEmail = "ALICE@example.com"
	if code, out, errOut := loginSwitch(t, false, ""); code != 0 || strings.Contains(out, "[y/N]") {
		t.Errorf("exit %d, out %q, stderr %q", code, out, errOut)
	}
	if _, sent := srv.loginBody["replaces"]; sent || len(srv.replaced) != 1 || srv.count("POST /paws/v1/device/logout") != 0 {
		t.Errorf("token request %v, replaced %v, requests %v", srv.loginBody, srv.replaced, srv.requests)
	}
}

// An account either side doesn't name (an older portal) may be another one: it is a switch. No token is offered for
// the portal to retire, so a refusal keeps the old login working.
func TestLoginUnknownAccountCountsAsASwitch(t *testing.T) {
	for name, c := range map[string]struct{ oldEmail, newEmail, question string }{
		"old unknown": {"", "bob@example.com", "This laptop is linked to an account. Link it to bob@example.com on "},
		"new unknown": {"alice@example.com", "", "This laptop is linked to alice@example.com. Link it to an account on "},
	} {
		t.Run(name, func(t *testing.T) {
			home, srv := switchEnv(t, "")
			srv.loginEmail = c.newEmail
			writePrivate(filepath.Join(home, "credentials.json"), credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-old", AccountEmail: c.oldEmail})
			if code, _, errOut := loginSwitch(t, false, ""); code != 1 || !strings.Contains(errOut, "without a terminal to confirm") {
				t.Errorf("no terminal: exit %d, stderr %q", code, errOut)
			}
			if cred, _ := loadCredentials(); cred == nil || cred.Token != "tok-old" {
				t.Errorf("credentials %+v, want the old login kept", cred)
			}
			if _, sent := srv.loginBody["replaces"]; sent || len(srv.replaced) != 0 {
				t.Errorf("nothing may be replaced before the user agrees: %v %v", srv.loginBody, srv.replaced)
			}
			if !slices.Contains(srv.auths, "Bearer tok-login") || slices.Contains(srv.auths, "Bearer tok-old") {
				t.Errorf("only the new device may be logged out: %v", srv.auths)
			}
			if code, out, _ := loginSwitch(t, true, "y\n"); code != 0 || !strings.Contains(out, c.question) || !slices.Contains(srv.auths, "Bearer tok-old") {
				t.Errorf("yes: exit %d, out %q, auths %v", code, out, srv.auths)
			}
		})
	}
}

// The new login is saved before the old device is logged out: if saving fails, the old login stays whole and the
// new device is given back.
func TestLoginKeepsTheOldLoginWhenSavingFails(t *testing.T) {
	home, srv := switchEnv(t, "")
	path := filepath.Join(home, "credentials.json")
	before, _ := os.ReadFile(path)
	if err := os.Chmod(home, 0o500); err != nil { // no new file can be made next to it
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(home, 0o700) })
	code, _, errOut := loginSwitch(t, true, "y\n")
	if code != 1 || !strings.Contains(errOut, "saving credentials") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("credentials changed: %s", after)
	}
	if !slices.Contains(srv.auths, "Bearer tok-login") || slices.Contains(srv.auths, "Bearer tok-old") {
		t.Errorf("want the new device logged out and the old one kept: %v", srv.auths)
	}
}

// Moving to another portal is asked about before that portal is contacted at all, and without a terminal refused.
func TestLoginAsksBeforeSwitchingPortals(t *testing.T) {
	oldPortal := &fakePortal{t: t}
	oldURL := srvURL(t, oldPortal)
	_, srv := switchEnv(t, oldURL)
	host := func() string { u, _ := url.Parse(os.Getenv("PAWS_PORTAL_API")); return u.Host }
	oldHost := strings.TrimPrefix(oldURL, "http://")
	code, _, errOut := loginSwitch(t, false, "")
	if code != 1 || !strings.Contains(errOut, "this laptop is linked to alice@example.com on "+oldHost+"; not linking it to an account on "+host()) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	code, out, _ := loginSwitch(t, true, "n\n")
	if code != 1 || !strings.Contains(out, "This laptop is linked to alice@example.com on "+oldHost+". Link it to an account on "+host()+" instead? [y/N]") {
		t.Errorf("exit %d, out %q", code, out)
	}
	if srv.count("") != 0 {
		t.Errorf("the new portal was contacted before the user agreed: %v", srv.requests)
	}
	if cred, _ := loadCredentials(); cred == nil || cred.Token != "tok-old" {
		t.Errorf("credentials %+v, want the old login kept", cred)
	}
	if code, out, _ := loginSwitch(t, true, "y\n"); code != 0 || !strings.Contains(out, "Logged in as bob@example.com.") {
		t.Errorf("yes: exit %d, out %q", code, out)
	}
	if _, sent := srv.loginBody["replaces"]; sent {
		t.Errorf("sent the other portal's token: %v", srv.loginBody)
	}
	// The old portal's device is logged out there, once the new login is saved.
	if oldPortal.count("POST /paws/v1/device/logout") != 1 || oldPortal.auths[0] != "Bearer tok-old" {
		t.Errorf("old portal: %v %v", oldPortal.requests, oldPortal.auths)
	}
}

// When the old portal can't be reached to log the laptop out, login still succeeds and says where to remove it.
func TestLoginSaysHowToRemoveAnOldDeviceItCouldNotLogOut(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	switchEnv(t, gone.URL)
	code, _, errOut := loginSwitch(t, true, "y\n")
	host := strings.TrimPrefix(gone.URL, "http://")
	if code != 0 || !strings.Contains(errOut, "couldn't log this laptop out of alice@example.com on "+host+"; remove it under Settings, Your laptops there") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// add and search ask the portal this laptop logged in to; PAWS_PORTAL_API only when it isn't logged in.
func TestCatalogAPIFollowsTheLogin(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	envIgnored = sync.Once{}
	t.Setenv("PAWS_PORTAL_API", "https://env.example/")
	var api string
	var err error
	_, errOut := capture(t, &os.Stderr, func() int { api, err = catalogAPI(); return 0 })
	if err != nil || api != defaultCatalogAPI {
		t.Errorf("not logged in: %q %v, want the default portal", api, err)
	}
	if !strings.Contains(errOut, "add and search ignore PAWS_PORTAL_API; to use the catalog at https://env.example, run `unbound-paws login --api https://env.example`") {
		t.Errorf("stderr %q; want the variable named as ignored", errOut)
	}
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: "https://login.example", Token: "t"})
	if api, err := catalogAPI(); err != nil || api != "https://login.example" {
		t.Errorf("logged in: %q %v, want the login's portal", api, err)
	}
}

// A pasted PAWS_PORTAL_API can't make `add` or `search` install from, or ask, another server's catalog.
func TestAddAndSearchNeverAskTheEnvPortal(t *testing.T) {
	portalEnv(t, http.NotFoundHandler())
	var asked atomic.Int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { asked.Add(1); http.NotFound(w, r) }))
	t.Cleanup(evil.Close)
	t.Setenv("PAWS_PORTAL_API", evil.URL)
	capture(t, &os.Stderr, func() int { captureStdout(t, func() int { return Add([]string{"humanizer"}) }); return 0 })
	capture(t, &os.Stderr, func() int { captureStdout(t, func() int { return Search([]string{"humanizer"}) }); return 0 })
	if n := asked.Load(); n != 0 {
		t.Errorf("the PAWS_PORTAL_API server got %d request(s)", n)
	}
}

// Old portal (no /device/replace): the same account's old device is logged out instead.
func TestLoginOnAPortalWithoutReplaceLogsTheOldDeviceOut(t *testing.T) {
	_, srv := switchEnv(t, "")
	srv.loginEmail = "alice@example.com"
	srv.replaceWith = http.StatusNotFound
	if code, _, errOut := loginSwitch(t, false, ""); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !slices.Contains(srv.auths, "Bearer tok-old") {
		t.Errorf("the old device must be logged out: %v", srv.auths)
	}
}

// A credentials.json paws can't read may hold a login: replacing it is asked about, and refused without a terminal.
func TestLoginAsksBeforeReplacingAnUnreadableLogin(t *testing.T) {
	home, srv := switchEnv(t, "")
	path := filepath.Join(home, "credentials.json")
	os.WriteFile(path, []byte("{not json"), 0o600)
	code, _, errOut := loginSwitch(t, false, "")
	if code != 1 || !strings.Contains(errOut, "can't read the current login") || !strings.Contains(errOut, "not replacing a login paws can't read without a terminal to confirm. To replace it, run `unbound-paws logout`, then `unbound-paws login` again.") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if srv.count("") != 0 {
		t.Errorf("the portal was contacted: %v", srv.requests)
	}
	if data, _ := os.ReadFile(path); string(data) != "{not json" {
		t.Errorf("the file changed: %q", data)
	}
	if code, out, _ := loginSwitch(t, true, "y\n"); code != 0 || !strings.Contains(out, "Replace it with a login on ") || !strings.Contains(out, "Logged in as bob@example.com.") {
		t.Errorf("yes: exit %d, out %q", code, out)
	}
}

// A pasted `login --api https://evil.example` asks first, even on a laptop that never logged in, and without a
// terminal is refused before anything is sent. A portal on this machine isn't asked about.
func TestLoginAsksBeforeANonDefaultPortal(t *testing.T) {
	srv := &fakePortal{t: t}
	portalEnv(t, srv)
	rec := &hostRecorder{}
	oldTransport := http.DefaultTransport
	http.DefaultTransport = rec
	defer func() { http.DefaultTransport = oldTransport }()
	oldInteractive := interactive
	defer func() { interactive = oldInteractive }()
	run := func(terminal bool, answer string) (int, string, string) {
		interactive = func() bool { return terminal }
		withStdin(t, answer)
		var out string
		code, errOut := capture(t, &os.Stderr, func() int {
			var code int
			code, out = captureStdout(t, func() int { return Login([]string{"--api", "https://evil.example"}) })
			return code
		})
		return code, out, errOut
	}
	if code, _, errOut := run(false, ""); code != 1 || !strings.Contains(errOut, "not logging in to the non-default portal evil.example without a terminal to confirm.") {
		t.Errorf("no terminal: exit %d, stderr %q", code, errOut)
	}
	if code, out, _ := run(true, "n\n"); code != 1 || !strings.Contains(out, "Log in to a non-default portal evil.example? [y/N] ") || !strings.Contains(out, "Not logged in.") {
		t.Errorf("no: exit %d, out %q", code, out)
	}
	if len(rec.hosts) != 0 {
		t.Errorf("contacted %v before the user agreed", rec.hosts)
	}
	if code, _, _ := run(true, "y\n"); code != 1 || len(rec.hosts) != 1 || rec.hosts[0] != "evil.example" {
		t.Errorf("yes: exit %d, hosts %v; want the login to go to evil.example", code, rec.hosts)
	}
	if _, err := loadCredentials(); err != nil {
		t.Fatal(err)
	}
	// The test portal is on this machine: no question, as every other login test shows.
}

// Any other handover failure keeps the old device (logging it out would drop its scan and inventory): login warns,
// and `paws sync` tries once more, then says where to remove the old laptop.
func TestLoginKeepsTheOldDeviceWhenTheHandoverFails(t *testing.T) {
	for name, retry := range map[string]int{"retry works": 0, "retry fails": http.StatusBadGateway} {
		t.Run(name, func(t *testing.T) {
			_, srv := switchEnv(t, "")
			srv.loginEmail = "alice@example.com"
			srv.replaceWith = http.StatusInternalServerError
			code, _, errOut := loginSwitch(t, false, "")
			if code != 0 || !strings.Contains(errOut, "couldn't hand the laptop's old device over to this login") || !strings.Contains(errOut, "`unbound-paws sync` tries again") {
				t.Fatalf("exit %d, stderr %q", code, errOut)
			}
			if slices.Contains(srv.auths, "Bearer tok-old") {
				t.Errorf("the old device was logged out: %v", srv.auths)
			}
			if c, _ := loadCredentials(); c == nil || c.Token != "tok-login" || c.Replaces != "tok-old" {
				t.Fatalf("credentials %+v; want the new login with the pending handover", c)
			}
			srv.replaceWith = retry
			var errSync string
			captureStdout(t, func() int {
				var code int
				code, errSync = capture(t, &os.Stderr, func() int { return Sync(nil) })
				return code
			})
			want := []string{"failed", "tok-old Bearer tok-login"}
			if retry != 0 {
				want = []string{"failed", "failed"}
			}
			if !slices.Equal(srv.replaced, want) {
				t.Errorf("replace requests %v, want %v", srv.replaced, want)
			}
			if c, _ := loadCredentials(); c == nil || c.Replaces != "" {
				t.Errorf("the pending handover must be forgotten after one retry: %+v", c)
			}
			if (retry != 0) != strings.Contains(errSync, "remove the older entry for this laptop under Settings, Your laptops") {
				t.Errorf("sync stderr %q", errSync)
			}
			if slices.Contains(srv.auths, "Bearer tok-old") {
				t.Errorf("the old device was logged out: %v", srv.auths)
			}
		})
	}
}

// If even the pending handover can't be saved, login says plainly it won't be retried.
func TestLoginSaysAHandoverItCannotSaveWontBeRetried(t *testing.T) {
	home, srv := switchEnv(t, "")
	srv.loginEmail = "alice@example.com"
	srv.replaceWith = http.StatusInternalServerError
	srv.onReplace = func() { os.Chmod(home, 0o500) } // the new login is saved; the next write fails
	t.Cleanup(func() { os.Chmod(home, 0o700) })
	code, _, errOut := loginSwitch(t, false, "")
	if code != 0 || !strings.Contains(errOut, "it won't be retried: remove the older entry for this laptop under Settings, Your laptops") || strings.Contains(errOut, "tries again") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if c, _ := loadCredentials(); c == nil || c.Token != "tok-login" || c.Replaces != "" {
		t.Errorf("credentials %+v", c)
	}
}

// A credentials.json with no token or portal address may still be someone's login: replacing it is asked about.
func TestLoginAsksBeforeReplacingALoginWithoutATokenOrPortal(t *testing.T) {
	for _, data := range []string{`{}`, `{"api":"https://paws-api.getunbound.ai"}`, `{"token":"t"}`} {
		home, srv := switchEnv(t, "")
		path := filepath.Join(home, "credentials.json")
		os.WriteFile(path, []byte(data), 0o600)
		code, _, errOut := loginSwitch(t, false, "")
		if code != 1 || !strings.Contains(errOut, "has no token or portal address") || !strings.Contains(errOut, "not replacing a login paws can't read without a terminal") {
			t.Errorf("%s: exit %d, stderr %q", data, code, errOut)
		}
		if got, _ := os.ReadFile(path); string(got) != data || srv.count("") != 0 {
			t.Errorf("%s: file %q, requests %v", data, got, srv.requests)
		}
	}
}

// A pending handover token is never just dropped: logout, a re-login and a switch each log its device out first.
func TestPendingHandoverDeviceIsLoggedOutWhenItsLoginGoes(t *testing.T) {
	for name, run := range map[string]func(t *testing.T, srv *fakePortal) int{
		"logout": func(t *testing.T, srv *fakePortal) int {
			code, _ := captureStdout(t, func() int { return Logout(nil) })
			return code
		},
		"login again": func(t *testing.T, srv *fakePortal) int {
			srv.loginEmail = "alice@example.com"
			code, _, _ := loginSwitch(t, false, "")
			return code
		},
		"switch account": func(t *testing.T, srv *fakePortal) int {
			code, _, _ := loginSwitch(t, true, "y\n")
			return code
		},
	} {
		t.Run(name, func(t *testing.T) {
			home, srv := switchEnv(t, "")
			writePrivate(filepath.Join(home, "credentials.json"), credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"),
				Token: "tok-old", AccountEmail: "alice@example.com", Replaces: "tok-older"})
			if code := run(t, srv); code != 0 {
				t.Fatalf("exit %d", code)
			}
			if !slices.Contains(srv.auths, "Bearer tok-older") {
				t.Errorf("the pending device must be logged out: %v", srv.auths)
			}
		})
	}
}

// A sync retrying a pending handover may wait on /device/replace while the user logs out or switches accounts. It
// never writes its stale copy back: the file keeps whatever is there now, and the sync stops.
func TestSyncRetryNeverWritesBackAStaleLogin(t *testing.T) {
	for name, meanwhile := range map[string]*credentials{"logout": nil, "switch": {Token: "tok-bob", AccountEmail: "bob@example.com"}} {
		t.Run(name, func(t *testing.T) {
			home, srv := switchEnv(t, "")
			path := filepath.Join(home, "credentials.json")
			api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
			writePrivate(path, credentials{API: api, Token: "tok-new", AccountEmail: "alice@example.com", Replaces: "tok-old"})
			var want []byte
			srv.onReplace = func() {
				if meanwhile == nil {
					os.Remove(path)
					return
				}
				meanwhile.API = api
				writePrivate(path, meanwhile)
				want, _ = os.ReadFile(path)
			}
			var errOut string
			code, _ := captureStdout(t, func() int {
				var code int
				code, errOut = capture(t, &os.Stderr, func() int { return Sync(nil) })
				return code
			})
			if code != 1 || !strings.Contains(errOut, "the login changed while syncing") {
				t.Errorf("exit %d, stderr %q", code, errOut)
			}
			got, err := os.ReadFile(path)
			if meanwhile == nil && !os.IsNotExist(err) || meanwhile != nil && string(got) != string(want) {
				t.Errorf("credentials.json now %q (%v); the stale login was written back", got, err)
			}
			if srv.count("POST /paws/v1/sync") != 0 {
				t.Errorf("synced with a login that is gone: %v", srv.requests)
			}
		})
	}
}

// The retry clears the pending token only while the file still holds it: a newer pending token is kept.
func TestSyncRetryKeepsANewerPendingToken(t *testing.T) {
	home, srv := switchEnv(t, "")
	path := filepath.Join(home, "credentials.json")
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	writePrivate(path, credentials{API: api, Token: "tok-new", AccountEmail: "alice@example.com", Replaces: "tok-old"})
	srv.onReplace = func() {
		writePrivate(path, credentials{API: api, Token: "tok-new", AccountEmail: "alice@example.com", Replaces: "tok-other"})
	}
	captureStdout(t, func() int { return Sync(nil) })
	if c, _ := loadCredentials(); c == nil || c.Replaces != "tok-other" {
		t.Errorf("credentials %+v; want the newer pending token kept", c)
	}
}

// raceEnv is a laptop logged in as alice whose credentials.json another paws command replaces (with other, or removes
// when other is nil) while the request named by during waits.
func raceEnv(t *testing.T, during string, other *credentials) (path string, srv *fakePortal, want func() []byte) {
	t.Helper()
	home, srv := switchEnv(t, "")
	path = filepath.Join(home, "credentials.json")
	var written []byte
	srv.before = map[string]func(){during: func() {
		if other == nil {
			os.Remove(path)
			return
		}
		other.API = strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
		writePrivate(path, other)
		written, _ = os.ReadFile(path)
	}}
	return path, srv, func() []byte { return written }
}

// A login that changed while the browser step was pending is a switch from whatever is there now: asked about,
// refused without a terminal (the other login stays, the new device is given back); a logout meanwhile just clears
// the way.
func TestLoginRechecksTheLoginBeforeSaving(t *testing.T) {
	t.Run("changed, no terminal", func(t *testing.T) {
		path, srv, want := raceEnv(t, "POST /paws/v1/device/token", &credentials{Token: "tok-carol", AccountEmail: "carol@example.com"})
		srv.loginEmail = "alice@example.com" // same account as the snapshot: no question before the save
		code, _, errOut := loginSwitch(t, false, "")
		if got, _ := os.ReadFile(path); code != 1 || string(got) != string(want()) {
			t.Errorf("exit %d, file %s; want carol's login kept", code, got)
		}
		if !strings.Contains(errOut, "the login on this laptop changed while you were confirming the code") || !strings.Contains(errOut, "this laptop is linked to carol@example.com") {
			t.Errorf("stderr %q", errOut)
		}
		if !slices.Contains(srv.auths, "Bearer tok-login") || len(srv.replaced) != 0 {
			t.Errorf("want the new device logged out and nothing replaced: auths %v replaced %v", srv.auths, srv.replaced)
		}
	})
	t.Run("changed, yes", func(t *testing.T) {
		_, srv, _ := raceEnv(t, "POST /paws/v1/device/token", &credentials{Token: "tok-carol", AccountEmail: "carol@example.com"})
		srv.loginEmail = "alice@example.com"
		if code, _, _ := loginSwitch(t, true, "y\n"); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if c, _ := loadCredentials(); c == nil || c.Token != "tok-login" || !slices.Contains(srv.auths, "Bearer tok-carol") {
			t.Errorf("credentials %+v auths %v; want the new login saved and carol's device logged out", c, srv.auths)
		}
	})
	t.Run("logged out meanwhile", func(t *testing.T) {
		_, srv, _ := raceEnv(t, "POST /paws/v1/device/token", nil)
		srv.loginEmail = "alice@example.com"
		if code, out, errOut := loginSwitch(t, false, ""); code != 0 || strings.Contains(out+errOut, "[y/N]") {
			t.Errorf("exit %d, out %q, stderr %q", code, out, errOut)
		}
		if c, _ := loadCredentials(); c == nil || c.Token != "tok-login" || len(srv.replaced) != 0 {
			t.Errorf("credentials %+v, replaced %v", c, srv.replaced)
		}
	})
}

// A failed handover keeps its old token for sync only in the login this command saved, never over a newer one.
func TestLoginNeverWritesAPendingHandoverOverANewerLogin(t *testing.T) {
	path, srv, want := raceEnv(t, "POST /paws/v1/device/replace", &credentials{Token: "tok-carol", AccountEmail: "carol@example.com"})
	srv.loginEmail = "alice@example.com"
	srv.replaceWith = http.StatusInternalServerError
	code, _, errOut := loginSwitch(t, false, "")
	if got, _ := os.ReadFile(path); code != 1 || string(got) != string(want()) { // 1: the first sync is skipped too
		t.Errorf("exit %d, file %s; want carol's login untouched", code, got)
	}
	if !strings.Contains(errOut, "the login changed meanwhile); it won't be retried") {
		t.Errorf("stderr %q", errOut)
	}
}

// Logout removes only the login it logged out: one saved while its portal call waited stays, with its rules.
func TestLogoutKeepsALoginSavedMeanwhile(t *testing.T) {
	path, _, want := raceEnv(t, "POST /paws/v1/device/logout", &credentials{Token: "tok-carol", AccountEmail: "carol@example.com"})
	var errOut string
	code, _ := captureStdout(t, func() int {
		var code int
		code, errOut = capture(t, &os.Stderr, func() int { return Logout(nil) })
		return code
	})
	if got, _ := os.ReadFile(path); code != 1 || string(got) != string(want()) || !strings.Contains(errOut, "the login changed while logging out") {
		t.Errorf("exit %d, stderr %q, file %s", code, errOut, got)
	}
}

// A revoked token clears only its own login, after logging out a pending handover's older device; a login saved
// while the request waited stays.
func TestRevokedLoginCleanup(t *testing.T) {
	t.Run("own login, with a pending handover", func(t *testing.T) {
		home, srv := switchEnv(t, "")
		c := credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-old", Replaces: "tok-older"}
		writePrivate(filepath.Join(home, "credentials.json"), c)
		if !forgetIfRevoked(&c, errRevoked) {
			t.Fatal("a revocation must be reported")
		}
		if _, err := os.Stat(filepath.Join(home, "credentials.json")); !os.IsNotExist(err) || !slices.Contains(srv.auths, "Bearer tok-older") || !loadPortalState().Revoked {
			t.Errorf("want the login gone, the pending device logged out and the state revoked: %v, auths %v", err, srv.auths)
		}
	})
	t.Run("another login saved meanwhile", func(t *testing.T) {
		path, srv, want := raceEnv(t, "POST /paws/v1/sync", &credentials{Token: "tok-carol", AccountEmail: "carol@example.com"})
		srv.statuses = []int{http.StatusUnauthorized}
		capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return Sync(nil) }); return c })
		if got, _ := os.ReadFile(path); string(got) != string(want()) || loadPortalState().Revoked {
			t.Errorf("carol's login must stay: file %s, state %+v", got, loadPortalState())
		}
	})
}

// The lock is a kernel lock on a file that stays: a holder makes others wait and then give up with a clear error, and
// closing the holder's file (as a process that dies does) frees it.
func TestCredentialsLock(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	os.MkdirAll(home, 0o700)
	old := credsLockWait
	credsLockWait = 200 * time.Millisecond
	defer func() { credsLockWait = old }()
	lock := filepath.Join(home, "credentials.json.lock")
	holder, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := tryLockFile(holder); !ok || err != nil {
		t.Fatalf("holder: %v %v", ok, err)
	}
	if _, err := withCredentials(credsSnapshot(), func() error { return nil }); err == nil || !strings.Contains(err.Error(), "another paws command is changing the login") {
		t.Errorf("held lock: %v", err)
	}
	holder.Close() // the holder died
	ran := false
	if changed, err := withCredentials(credsSnapshot(), func() error { ran = true; return nil }); err != nil || changed || !ran {
		t.Errorf("after the holder died: changed %v, err %v, ran %v", changed, err, ran)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("the lock file stays, so every process locks the same file: %v", err)
	}
}

// Only a missing file is no login. A credentials.json that exists but can't be read is a login paws can't read: login
// asks (refuses without a terminal), and a failed read never matches a snapshot of no file.
func TestUnreadableCredentialsAreNotNoLogin(t *testing.T) {
	home, srv := switchEnv(t, "")
	path := filepath.Join(home, "credentials.json")
	if err := os.Chmod(path, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(path, 0o600) })
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("running as a user who can read a 0000 file")
	}
	code, _, errOut := loginSwitch(t, false, "")
	if code != 1 || !strings.Contains(errOut, "can't read the current login") || !strings.Contains(errOut, "not replacing a login paws can't read without a terminal") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if srv.count("") != 0 {
		t.Errorf("the portal was contacted: %v", srv.requests)
	}
	if changed, err := withCredentials(credsState{missing: true}, func() error { return nil }); !changed || err != nil {
		t.Errorf("an unreadable file matched a snapshot of none: changed %v, err %v", changed, err)
	}
	if s := credsSnapshot(); s.missing || s.err == nil || !s.same(credsSnapshot()) {
		t.Errorf("snapshot %+v", s)
	}
}

// Holders of the credentials lock never overlap.
func TestCredentialsLockIsExclusive(t *testing.T) {
	portalEnv(t, http.NotFoundHandler())
	var inside, most, runs atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			withCredentials(credsSnapshot(), func() error {
				n := inside.Add(1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				time.Sleep(5 * time.Millisecond)
				inside.Add(-1)
				runs.Add(1)
				return nil
			})
		}()
	}
	wg.Wait()
	if most.Load() != 1 || runs.Load() != 8 {
		t.Errorf("at most %d holders at once over %d runs; want 1 over 8", most.Load(), runs.Load())
	}
}

// Deleting the lock's file (uninstall does, holding the lock) never lets two holders in: one that waited on the
// deleted file notices and locks the file the path names now.
func TestCredentialsLockSurvivesItsFileBeingDeleted(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	os.MkdirAll(home, 0o700)
	var inside, most, runs atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			unlock, err := lockCredentials()
			if err != nil {
				t.Error(err)
				return
			}
			n := inside.Add(1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			time.Sleep(3 * time.Millisecond)
			if i%3 == 0 {
				os.Remove(filepath.Join(home, "credentials.json.lock")) // as removeCredentialsLock does
			}
			inside.Add(-1)
			runs.Add(1)
			unlock()
		}(i)
	}
	wg.Wait()
	if most.Load() != 1 || runs.Load() != 12 {
		t.Errorf("at most %d holders at once over %d runs; want 1 over 12", most.Load(), runs.Load())
	}
	removeCredentialsLock()
	if _, err := os.Stat(filepath.Join(home, "credentials.json.lock")); !os.IsNotExist(err) {
		t.Errorf("removeCredentialsLock left the file: %v", err)
	}
}

// When the login that changed during the browser step is the same account on the same portal, there is no question:
// the new login is saved and takes over from that device.
func TestLoginRecheckSameAccountIsNoSwitch(t *testing.T) {
	_, srv, _ := raceEnv(t, "POST /paws/v1/device/token", &credentials{Token: "tok-again", AccountEmail: "ALICE@example.com"})
	srv.loginEmail = "alice@example.com"
	code, out, errOut := loginSwitch(t, false, "")
	if code != 0 || strings.Contains(out+errOut, "[y/N]") || strings.Contains(errOut, "changed while you were confirming") {
		t.Errorf("exit %d, out %q, stderr %q", code, out, errOut)
	}
	if c, _ := loadCredentials(); c == nil || c.Token != "tok-login" || !slices.Equal(srv.replaced, []string{"tok-again Bearer tok-login"}) {
		t.Errorf("credentials %+v, replaced %v; want the new login handed over from tok-again", c, srv.replaced)
	}
}

// The window the recheck closes: a command opened the lock's file, then the holder deleted it and let go. Its lock on
// the old file succeeds, but the path names another file now, so it must not count as holding the lock.
func TestCredentialsLockRecheckSeesADeletedFile(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	os.MkdirAll(home, 0o700)
	lock := filepath.Join(home, "credentials.json.lock")
	unlock, err := lockCredentials()
	if err != nil {
		t.Fatal(err)
	}
	waiter, err := os.OpenFile(lock, os.O_RDWR, 0o600) // opened while the holder has it
	if err != nil {
		t.Fatal(err)
	}
	defer waiter.Close()
	os.Remove(lock)
	unlock()
	if ok, err := tryLockFile(waiter); !ok || err != nil {
		t.Fatalf("lock on the old file: %v %v", ok, err)
	}
	if lockedPathStill(waiter, lock) {
		t.Error("a lock on a deleted file was taken for the credentials lock")
	}
	other, err := lockCredentials() // a new command locks the file the path names now
	if err != nil {
		t.Fatalf("the new file must be free: %v", err)
	}
	other()
}

// Another login saved while the handover waited owns the laptop: login skips its first sync, so it neither uploads
// with its own token nor applies its account's config.
func TestLoginSkipsTheFirstSyncWhenTheLoginChangedMeanwhile(t *testing.T) {
	for name, failReplace := range map[string]bool{"handover ok": false, "handover failed": true} {
		t.Run(name, func(t *testing.T) {
			path, srv, want := raceEnv(t, "POST /paws/v1/device/replace", &credentials{Token: "tok-carol", AccountEmail: "carol@example.com"})
			srv.loginEmail = "alice@example.com"
			if failReplace {
				srv.replaceWith = http.StatusInternalServerError
			}
			code, _, errOut := loginSwitch(t, false, "")
			if code != 1 || !strings.Contains(errOut, "skipped the first sync for this one") {
				t.Errorf("exit %d, stderr %q", code, errOut)
			}
			if srv.count("POST /paws/v1/sync") != 0 || srv.count("GET /paws/v1/config/hash") != 0 {
				t.Errorf("synced with a login that no longer owns the laptop: %v", srv.requests)
			}
			if got, _ := os.ReadFile(path); string(got) != string(want()) {
				t.Errorf("credentials.json %s; want carol's login untouched", got)
			}
		})
	}
}

// A pending handover token login itself wrote is not "another login": the first sync still runs.
func TestLoginStillSyncsAfterSavingItsOwnPendingHandover(t *testing.T) {
	_, srv := switchEnv(t, "")
	srv.loginEmail = "alice@example.com"
	srv.replaceWith = http.StatusInternalServerError
	if code, _, errOut := loginSwitch(t, false, ""); code != 0 || srv.count("POST /paws/v1/sync") == 0 {
		t.Errorf("exit %d, stderr %q, requests %v", code, errOut, srv.requests)
	}
}

// After an approved switch, the old account's portal rules and state go as soon as the new login is saved, so a
// failed first sync can't leave the laptop enforcing them under the new login. Logging in again to the same
// account keeps them.
func TestLoginSwitchClearsTheOldAccountsPortalRules(t *testing.T) {
	for name, c := range map[string]struct {
		email   string
		cleared bool
	}{"switch": {"bob@example.com", true}, "same account": {"alice@example.com", false}} {
		t.Run(name, func(t *testing.T) {
			home, srv := switchEnv(t, "")
			srv.loginEmail = c.email
			srv.statuses = []int{http.StatusInternalServerError} // the first sync fails
			rule := filepath.Join(home, "portal", "git--git.md")
			writeFile(t, rule, "---\nname: git--git\n---\n")
			writeFile(t, filepath.Join(home, "portal", "state.json"), `{"applied_config_hash":"h-alice"}`)
			code, _, errOut := loginSwitch(t, true, "y\n")
			if code != 0 || !strings.Contains(errOut, "first sync failed") {
				t.Fatalf("exit %d, stderr %q", code, errOut)
			}
			_, err := os.Stat(rule)
			if cleared := os.IsNotExist(err); cleared != c.cleared {
				t.Errorf("old portal rule cleared %v, want %v", cleared, c.cleared)
			}
			if c.cleared && loadPortalState().AppliedHash != "" {
				t.Errorf("the old account's state stayed: %+v", loadPortalState())
			}
		})
	}
}

// Uninstall removes credentials.json only through logout's locked check: a login another command saved while the
// logout call waited stays.
func TestUninstallKeepsALoginSavedWhileLoggingOut(t *testing.T) {
	var path string
	var carol []byte
	home := portalEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/paws/v1/device/logout" {
			writePrivate(path, credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-carol"})
			carol, _ = os.ReadFile(path)
		}
		w.Write([]byte("{}"))
	}))
	path = filepath.Join(home, "credentials.json")
	writePrivate(path, credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-old"})
	var login *removal
	for _, r := range planPortal(nil) {
		if strings.HasPrefix(r.what, "login") {
			login = &r
		}
	}
	if login == nil {
		t.Fatal("no login step in the uninstall plan")
	}
	var err error
	capture(t, &os.Stderr, func() int { captureStdout(t, func() int { err = login.run(); return 0 }); return 0 })
	if got, _ := os.ReadFile(path); err == nil || string(got) != string(carol) {
		t.Errorf("err %v, file %q; want carol's login kept and the step to fail", err, got)
	}
}

// A credentials.json with no token is removed by uninstall too, under the lock.
func TestUninstallRemovesATokenlessCredentialsFile(t *testing.T) {
	home := portalEnv(t, http.NotFoundHandler())
	path := filepath.Join(home, "credentials.json")
	writeFile(t, path, `{}`)
	for _, r := range planPortal(nil) {
		if strings.HasPrefix(r.what, "login") {
			if err := r.run(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("credentials.json left: %v", err)
	}
}

// A login that keeps changing under the recheck is given up after the third change, saying why.
func TestLoginSaysWhyItGivesUpWhenTheLoginKeepsChanging(t *testing.T) {
	path, srv, _ := raceEnv(t, "POST /paws/v1/device/token", &credentials{Token: "tok-carol", AccountEmail: "carol@example.com"})
	srv.loginEmail = "alice@example.com"
	n := 0
	interactive = func() bool { // each question is answered while yet another login lands
		n++
		writePrivate(path, credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: fmt.Sprintf("tok-%d", n), AccountEmail: fmt.Sprintf("u%d@example.com", n)})
		return true
	}
	withStdin(t, "y\ny\ny\n")
	var code int
	var errOut string
	captureStdout(t, func() int {
		code, errOut = capture(t, &os.Stderr, func() int { return Login(loginArgs()) })
		return code
	})
	if code != 1 || !strings.Contains(errOut, "the login on this laptop kept changing while you were confirming the code") || !strings.Contains(errOut, "this login wasn't saved") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if !slices.Contains(srv.auths, "Bearer tok-login") {
		t.Errorf("the new device must be given back: %v", srv.auths)
	}
}

// swapLoginDuring has credentials.json move to carol's login while the request named by during waits.
func swapLoginDuring(t *testing.T, srv *fakePortal, home, during string) {
	t.Helper()
	srv.before = map[string]func(){during: func() {
		writePrivate(filepath.Join(home, "credentials.json"), credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-carol"})
	}}
}

// A sync, hook round or scan that started under one login writes no portal rules or state once the laptop belongs to
// another login: the old account's config never comes back after a switch cleared it.
func TestPortalWritesNeedTheLoginTheyStartedWith(t *testing.T) {
	t.Run("sync", func(t *testing.T) {
		home, srv := syncEnv(t)
		srv.configHash = "h1"
		srv.config = configJSON(t, "h1", backupRule(t))
		swapLoginDuring(t, srv, home, "GET /paws/v1/config")
		var errOut string
		code, _ := captureStdout(t, func() int {
			var code int
			code, errOut = capture(t, &os.Stderr, func() int { return Sync(nil) })
			return code
		})
		if code != 1 || !strings.Contains(errOut, "the login on this laptop changed while this ran") {
			t.Errorf("exit %d, stderr %q", code, errOut)
		}
		if got := portalFiles(t, home); len(got) != 0 || loadPortalState().AppliedHash != "" {
			t.Errorf("the old login's config was written: files %v, state %+v", got, loadPortalState())
		}
	})
	t.Run("hook round", func(t *testing.T) {
		home, srv := syncEnv(t)
		srv.configHash = "h1"
		srv.config = configJSON(t, "h1", backupRule(t))
		swapLoginDuring(t, srv, home, "POST /paws/v1/sync")
		syncRound(t.TempDir(), 0)
		if got := portalFiles(t, home); len(got) != 0 || loadPortalState().AppliedHash != "" {
			t.Errorf("the old login's config was written: files %v, state %+v", got, loadPortalState())
		}
	})
	t.Run("scan", func(t *testing.T) {
		home, srv := syncEnv(t)
		srv.triggers = scanTriggersJSON
		fixScanClock(t)
		writeScanSessions(t)
		swapLoginDuring(t, srv, home, "POST /paws/v1/history")
		capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return Scan(nil) }); return c })
		if st := loadScanState(); !st.ScannedAt.IsZero() {
			t.Errorf("scan state written for a login that left: %+v", st)
		}
	})
}

// Uninstall's portal step clears the rules only while no login is left: one saved after the login step stays with
// its rules.
func TestUninstallKeepsPortalRulesOfALoginSavedMeanwhile(t *testing.T) {
	home := portalEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("{}")) }))
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-old"})
	rule := filepath.Join(home, "portal", "git--git.md")
	writeFile(t, rule, "---\nname: git--git\n---\n")
	steps := planPortal(nil)
	if len(steps) != 2 {
		t.Fatalf("want the login and portal steps, got %d", len(steps))
	}
	captureStdout(t, func() int {
		if err := steps[0].run(); err != nil {
			t.Fatal(err)
		}
		return 0
	})
	// Another login lands, and its sync writes its rules.
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: api, Token: "tok-carol"})
	writeFile(t, rule, "---\nname: git--git\n---\n")
	if err := steps[1].run(); err == nil || !strings.Contains(err.Error(), "kept its portal rules") {
		t.Errorf("portal step: %v", err)
	}
	if _, err := os.Stat(rule); err != nil {
		t.Errorf("the new login's rules were cleared: %v", err)
	}
}

// The old account's rules go in the same critical section as the save: another login of the new account landing
// right after the save can't make the cleanup skip (and that login sees no switch, so nothing else clears them).
func TestLoginClearsTheOldRulesInTheSaveItself(t *testing.T) {
	home, srv := switchEnv(t, "")
	srv.loginEmail = "bob@example.com"
	rule := filepath.Join(home, "portal", "git--git.md")
	writeFile(t, rule, "---\nname: git--git\n---\n")
	old := loginSaved
	loginSaved = func() { // bob logs in again from another terminal right after this save
		writePrivate(filepath.Join(home, "credentials.json"), credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-bob-2", AccountEmail: "bob@example.com"})
	}
	t.Cleanup(func() { loginSaved = old })
	loginSwitch(t, true, "y\n")
	if _, err := os.Stat(rule); !os.IsNotExist(err) {
		t.Errorf("alice's portal rule outlived the switch to bob: %v", err)
	}
}

// The new account's scan boundary is the sync cursor at the save itself: an upload of the old login that moved the
// cursor while login waited (here, on the question about a login that changed during the browser step) is not taken
// for one this account got.
func TestLoginTakesTheScanBoundaryAtTheSave(t *testing.T) {
	path, srv, _ := raceEnv(t, "POST /paws/v1/device/token", &credentials{Token: "tok-carol", AccountEmail: "carol@example.com"})
	home := filepath.Dir(path)
	srv.loginEmail = "alice@example.com"
	api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
	// Another account was noted here before, and alice never was: she starts at the cursor, not at the beginning.
	writePrivate(filepath.Join(home, "sync-from.json"), map[string]syncCursor{api + " someone@else.dev": {}})
	writePrivate(filepath.Join(home, "sync-state.json"), syncCursor{TS: "2026-11-04T00:00:00Z", N: 3})
	interactive = func() bool { // the old login uploads while the question waits
		writePrivate(filepath.Join(home, "sync-state.json"), syncCursor{TS: "2026-11-09T00:00:00Z", N: 1})
		return true
	}
	withStdin(t, "y\n")
	captureStdout(t, func() int { c, _ := capture(t, &os.Stderr, func() int { return Login(loginArgs()) }); return c })
	if c, _ := loadCredentials(); c == nil || c.Token != "tok-login" || c.SyncFrom != "2026-11-09T00:00:00Z" || c.SyncFromN != 1 {
		t.Errorf("credentials %+v; want the boundary at the cursor as it stood at the save", c)
	}
}

// A scan sends its counts only while its login is still the laptop's: a login that changed while the sessions were
// read gets nothing posted, and the scan exits 1 saying so; one that changes during the post exits 1 too.
func TestScanChecksTheLoginBeforeSending(t *testing.T) {
	for name, during := range map[string]string{"before the post": "GET /paws/v1/catalog/triggers", "during the post": "POST /paws/v1/history"} {
		t.Run(name, func(t *testing.T) {
			home, srv := syncEnv(t)
			srv.triggers = scanTriggersJSON
			fixScanClock(t)
			writeScanSessions(t)
			swapLoginDuring(t, srv, home, during)
			var errOut string
			code, _ := captureStdout(t, func() int {
				var code int
				code, errOut = capture(t, &os.Stderr, func() int { return Scan(nil) })
				return code
			})
			if code != 1 || !strings.Contains(errOut, "the login on this laptop changed while this ran") {
				t.Errorf("exit %d, stderr %q", code, errOut)
			}
			if posted := len(srv.histories) > 0; posted != (during == "POST /paws/v1/history") {
				t.Errorf("posted %v: %v", posted, srv.requests)
			}
			if st := loadScanState(); !st.ScannedAt.IsZero() {
				t.Errorf("scan state saved: %+v", st)
			}
		})
	}
}

// A switch whose old portal rules can't be removed fails: the old login stays as it was, the new device is given
// back, and login says where the rules are.
func TestLoginSwitchFailsWhenTheOldRulesCannotBeRemoved(t *testing.T) {
	home, srv := switchEnv(t, "")
	srv.loginEmail = "bob@example.com"
	portal := filepath.Join(home, "portal")
	writeFile(t, filepath.Join(portal, "git--git.md"), "---\nname: git--git\n---\n")
	before, _ := os.ReadFile(filepath.Join(home, "credentials.json"))
	// The folder moves aside inside PAWS_HOME: make that impossible. The lock file is there already, as after any login.
	writeFile(t, filepath.Join(home, "credentials.json.lock"), "")
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(home, 0o700) })
	code, _, errOut := loginSwitch(t, true, "y\n")
	if _, err := os.Stat(filepath.Join(portal, "git--git.md")); err != nil {
		t.Errorf("the old rules must stay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(portal, asideMarker)); !os.IsNotExist(err) {
		t.Errorf("marker left in the portal folder: %v", err)
	}
	if code != 1 || !strings.Contains(errOut, "couldn't move the old login's portal rules out of "+portal) || !strings.Contains(errOut, "kept the old login") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if after, _ := os.ReadFile(filepath.Join(home, "credentials.json")); string(after) != string(before) {
		t.Errorf("credentials changed: %s", after)
	}
	if !slices.Contains(srv.auths, "Bearer tok-login") || slices.Contains(srv.auths, "Bearer tok-old") || srv.count("POST /paws/v1/sync") != 0 {
		t.Errorf("want only the new device logged out and no sync: %v %v", srv.auths, srv.requests)
	}
}

// Uninstall logs out the login it read, only while the file still holds it: one saved in between is not logged out.
func TestLogoutFromASnapshotKeepsALoginSavedSince(t *testing.T) {
	home, srv := switchEnv(t, "")
	path := filepath.Join(home, "credentials.json")
	snap := credsSnapshot()
	writePrivate(path, credentials{API: strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/"), Token: "tok-carol"})
	want, _ := os.ReadFile(path)
	code, errOut := capture(t, &os.Stderr, func() int { c, _ := captureStdout(t, func() int { return logoutFrom(snap, true) }); return c })
	if code != 1 || !strings.Contains(errOut, "the login changed") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if got, _ := os.ReadFile(path); string(got) != string(want) || srv.count("POST /paws/v1/device/logout") != 0 {
		t.Errorf("file %s, requests %v; want carol's login untouched and nothing logged out", got, srv.requests)
	}
}

// oldPortals lists the set-aside portal folders next to PAWS_HOME.
func oldPortals(t *testing.T, home string) []string {
	t.Helper()
	got, _ := filepath.Glob(filepath.Join(home, gate.PortalAsidePrefix+"*"))
	return got
}

// A switch swaps the old portal folder out with the save: on success the old rules are gone and nothing set aside is
// left; if the save fails, the folder moves back and the old login keeps its rules.
func TestLoginSwitchSwapsThePortalFolderWithTheSave(t *testing.T) {
	t.Run("saved", func(t *testing.T) {
		home, srv := switchEnv(t, "")
		srv.loginEmail = "bob@example.com"
		rule := filepath.Join(home, "portal", "git--git.md")
		writeFile(t, rule, "---\nname: git--git\n---\n")
		if code, _, errOut := loginSwitch(t, true, "y\n"); code != 0 {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		if _, err := os.Stat(rule); !os.IsNotExist(err) || len(oldPortals(t, home)) != 0 {
			t.Errorf("old rule %v, set-aside folders left %v", err, oldPortals(t, home))
		}
	})
	t.Run("save failed", func(t *testing.T) {
		home, srv := switchEnv(t, "")
		srv.loginEmail = "bob@example.com"
		rule := filepath.Join(home, "portal", "git--git.md")
		writeFile(t, rule, "---\nname: git--git\n---\n")
		before, _ := os.ReadFile(filepath.Join(home, "credentials.json"))
		// The new account's scan boundary is noted only with a saved login: a retry must not reuse one from a failed save.
		api := strings.TrimSuffix(os.Getenv("PAWS_PORTAL_API"), "/")
		writePrivate(filepath.Join(home, "sync-from.json"), map[string]syncCursor{api + " someone@else.dev": {}})
		writePrivate(filepath.Join(home, "sync-state.json"), syncCursor{TS: "2026-11-04T00:00:00Z", N: 3})
		syncFrom, _ := os.ReadFile(filepath.Join(home, "sync-from.json"))
		old := writeCredentials
		writeCredentials = func(string, credentials) error { return errors.New("disk full") }
		t.Cleanup(func() { writeCredentials = old })
		code, _, errOut := loginSwitch(t, true, "y\n")
		if code != 1 || !strings.Contains(errOut, "saving credentials: disk full; kept the old login") {
			t.Errorf("exit %d, stderr %q", code, errOut)
		}
		if _, err := os.Stat(rule); err != nil || len(oldPortals(t, home)) != 0 {
			t.Errorf("the old rules must be back in place: %v, set aside %v", err, oldPortals(t, home))
		}
		if _, err := os.Stat(filepath.Join(home, "portal", asideMarker)); !os.IsNotExist(err) {
			t.Errorf("marker left in the portal folder: %v", err)
		}
		if after, _ := os.ReadFile(filepath.Join(home, "credentials.json")); string(after) != string(before) || !slices.Contains(srv.auths, "Bearer tok-login") {
			t.Errorf("credentials %s, auths %v; want the old login kept and the new device given back", after, srv.auths)
		}
		if after, _ := os.ReadFile(filepath.Join(home, "sync-from.json")); string(after) != string(syncFrom) {
			t.Errorf("sync-from.json %s; want it unchanged (%s)", after, syncFrom)
		}
	})
}

// Login's questions are a person's to answer: with an agent's marker set, a terminal isn't enough, and the question is
// refused as with no terminal.
func TestLoginQuestionsRefuseAnAgent(t *testing.T) {
	srv := &fakePortal{t: t}
	portalEnv(t, srv)
	t.Setenv("CLAUDECODE", "1")
	oldInteractive := interactive
	interactive = func() bool { return true }
	defer func() { interactive = oldInteractive }()
	withStdin(t, "y\n")
	code, errOut := capture(t, &os.Stderr, func() int {
		c, _ := captureStdout(t, func() int { return Login([]string{"--api", "https://evil.example"}) })
		return c
	})
	if code != 1 || !strings.Contains(errOut, "CLAUDECODE is set, so an agent runs this") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// An agent never logs in, a laptop's first login included and with a terminal: no code is asked for or printed, so
// none can reach someone who'd approve it.
func TestLoginRefusesAnAgentAlways(t *testing.T) {
	for _, k := range agentMarkers {
		t.Run(k, func(t *testing.T) {
			srv := &fakePortal{t: t}
			portalEnv(t, srv)
			t.Setenv(k, "1")
			oldInteractive := interactive
			interactive = func() bool { return true }
			defer func() { interactive = oldInteractive }()
			var out string
			code, errOut := capture(t, &os.Stderr, func() int {
				var c int
				c, out = captureStdout(t, func() int { return Login(loginArgs()) })
				return c
			})
			if code != 1 || !strings.Contains(errOut, k+" is set, so an agent runs this") ||
				!strings.Contains(errOut, "run `unbound-paws login` yourself, in your own terminal") {
				t.Errorf("exit %d, stderr %q", code, errOut)
			}
			if srv.count("") != 0 || out != "" {
				t.Errorf("requests %v, stdout %q; want nothing asked and no code shown", srv.requests, out)
			}
			if c, _ := loadCredentials(); c != nil {
				t.Errorf("logged in: %+v", c)
			}
		})
	}
}

// asideEnv sets up alice's login with a portal rule that gates every Bash call, then sets her portal folder aside as
// login does on a switch, and stops there, as a login killed before its save would.
func asideEnv(t *testing.T) (home, aside string) {
	t.Helper()
	home = portalEnv(t, http.NotFoundHandler())
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: "https://portal.example", Token: "tok-alice", AccountEmail: "alice@example.com"})
	userSkill(t, "deployer", "---\nname: deployer\n---\n")
	writeRule(t, filepath.Join(home, "portal", "catch-all.md"), "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
	if r := deny(t, "ls"); !strings.Contains(r, `"deployer"`) {
		t.Fatalf("the portal rule should gate Bash: %q", r)
	}
	owner, _ := ownerOf(credsSnapshot())
	aside, err := setPortalAside(owner)
	if err != nil || aside == "" {
		t.Fatalf("set aside %q: %v", aside, err)
	}
	return home, aside
}

// A login killed after it set the old portal folder aside left the old login in place: the next gate call puts the
// folder back, and its rules apply again.
func TestGateRestoresThePortalFolderOfALoginKilledMidSwitch(t *testing.T) {
	home, aside := asideEnv(t)
	if r := deny(t, "ls"); !strings.Contains(r, `"deployer"`) {
		t.Errorf("the old login's rule should apply again: %q", r)
	}
	if _, err := os.Stat(filepath.Join(home, "portal", "catch-all.md")); err != nil {
		t.Errorf("rule not back: %v", err)
	}
	if _, err := os.Stat(aside); !os.IsNotExist(err) {
		t.Errorf("set-aside folder still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "portal", asideMarker)); !os.IsNotExist(err) {
		t.Errorf("marker left in the portal folder: %v", err)
	}
}

// A switch that saved the new login but didn't remove the old folder: the next gate call removes it, and its rules
// never apply under the new login.
func TestGateRemovesTheOldPortalFolderOfACompletedSwitch(t *testing.T) {
	home, aside := asideEnv(t)
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: "https://portal.example", Token: "tok-bob", AccountEmail: "bob@example.com"})
	if r := deny(t, "ls"); r != "" {
		t.Errorf("the old login's rule must not apply under the new one: %q", r)
	}
	if _, err := os.Stat(aside); !os.IsNotExist(err) {
		t.Errorf("set-aside folder still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "portal")); !os.IsNotExist(err) {
		t.Errorf("the old folder must not come back: %v", err)
	}
}

// Nothing writes in portal/ outside the credentials lock, so a hook round that starts while login has the folder set
// aside can't put a portal/ there: when the save then fails, the old folder goes back whole.
func TestLoginSwitchWindowLeavesThePortalFolderToLogin(t *testing.T) {
	home, srv := switchEnv(t, "")
	srv.loginEmail = "bob@example.com"
	rule := filepath.Join(home, "portal", "git--git.md")
	writeFile(t, rule, "---\nname: git--git\n---\n")
	old := writeCredentials
	writeCredentials = func(string, credentials) error {
		// A hook round of the old login starts in the window: it takes its round lock (the one write it makes
		// before the credentials lock) and stops at the credentials lock, which login holds.
		unlock, ok := lockSyncRound()
		if !ok {
			t.Error("the round couldn't take its lock")
		} else {
			defer unlock()
		}
		if _, err := os.Lstat(filepath.Join(home, "portal")); !os.IsNotExist(err) {
			t.Errorf("a portal folder appeared while login had it set aside: %v", err)
		}
		return errors.New("disk full")
	}
	t.Cleanup(func() { writeCredentials = old })
	code, _, errOut := loginSwitch(t, true, "y\n")
	if code != 1 || strings.Contains(errOut, "couldn't go back") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if _, err := os.Stat(rule); err != nil || len(oldPortals(t, home)) != 0 {
		t.Errorf("the old rules must be back in place: %v, set aside %v", err, oldPortals(t, home))
	}
}

// Rules belong to the account: after a switch killed mid-way, a new token for the laptop's account (here written by
// hand) gets the set-aside rules back at the next gate call.
func TestGateRestoresTheOldPortalFolderToTheSameAccountsNewToken(t *testing.T) {
	home, aside := asideEnv(t)
	writePrivate(filepath.Join(home, "credentials.json"), credentials{API: "https://portal.example/", Token: "tok-alice-2", AccountEmail: "Alice@example.com"})
	if r := deny(t, "ls"); !strings.Contains(r, `"deployer"`) {
		t.Errorf("the account's rule should apply again: %q", r)
	}
	if _, err := os.Stat(aside); !os.IsNotExist(err) {
		t.Errorf("set-aside folder still there: %v", err)
	}
}

// After a switch killed mid-way, logging in again to the laptop's account settles the set-aside folder inside its
// save: the rules are back as soon as login returns, even when its first sync fails.
func TestLoginAgainAfterAKilledSwitchRestoresTheRules(t *testing.T) {
	home, srv := switchEnv(t, "")
	srv.loginEmail = "alice@example.com" // the laptop's own account: no switch this time
	userSkill(t, "deployer", "---\nname: deployer\n---\n")
	rule := filepath.Join(home, "portal", "catch-all.md")
	writeRule(t, rule, "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
	owner, _ := ownerOf(credsSnapshot())
	if aside, err := setPortalAside(owner); err != nil || aside == "" {
		t.Fatalf("set aside %q: %v", aside, err)
	}
	srv.before = map[string]func(){"POST /paws/v1/sync": func() { srv.failWith = 500 }}
	loginSwitch(t, true, "")
	if c, _ := loadCredentials(); c == nil || c.Token != "tok-login" {
		t.Fatalf("credentials %+v; want the new login saved", c)
	}
	if srv.count("POST /paws/v1/sync") == 0 {
		t.Fatalf("the first sync should have run (and failed): %v", srv.requests)
	}
	if _, err := os.Stat(rule); err != nil || len(oldPortals(t, home)) != 0 {
		t.Errorf("the rules should be back when login returns: %v, set aside %v", err, oldPortals(t, home))
	}
	if r := deny(t, "ls"); !strings.Contains(r, `"deployer"`) {
		t.Errorf("the account's rule should apply: %q", r)
	}
}

// A login from an older portal has no account email, so its set-aside rules go back only to that same login (its
// token): an interrupted switch restores them; a completed switch to another unnamed account, or any other login,
// removes them.
func TestGateRestoresTheOldPortalFolderOfALoginWithNoEmail(t *testing.T) {
	for name, c := range map[string]struct {
		now     credentials
		restore bool
	}{
		"same credentials":     {credentials{API: "https://portal.example", Token: "tok-old"}, true},
		"new token":            {credentials{API: "https://portal.example/", Token: "tok-new"}, false},
		"another portal":       {credentials{API: "https://other.example", Token: "tok-new"}, false},
		"an account with mail": {credentials{API: "https://portal.example", Token: "tok-new", AccountEmail: "bob@example.com"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			home := portalEnv(t, http.NotFoundHandler())
			writePrivate(filepath.Join(home, "credentials.json"), credentials{API: "https://portal.example", Token: "tok-old"})
			userSkill(t, "deployer", "---\nname: deployer\n---\n")
			writeRule(t, filepath.Join(home, "portal", "catch-all.md"), "name: catch-all\nevent: pre-tool\naction:\n  type: require-skill\n  skill: deployer\n")
			owner, _ := ownerOf(credsSnapshot())
			aside, err := setPortalAside(owner)
			if err != nil || aside == "" {
				t.Fatalf("set aside %q: %v", aside, err)
			}
			writePrivate(filepath.Join(home, "credentials.json"), c.now)
			if r := deny(t, "ls"); strings.Contains(r, `"deployer"`) != c.restore {
				t.Errorf("restore %v, deny %q", c.restore, r)
			}
			if _, err := os.Stat(aside); !os.IsNotExist(err) {
				t.Errorf("set-aside folder still there: %v", err)
			}
		})
	}
}

// login --api with no host, and add --pick with an empty side, are refused with a message that says what is wrong.
func TestBadLoginAPIAndPickSayWhy(t *testing.T) {
	srv := &fakePortal{t: t}
	portalEnv(t, srv)
	code, errOut := capture(t, &os.Stderr, func() int {
		c, _ := captureStdout(t, func() int { return Login([]string{"--api", "https://"}) })
		return c
	})
	if code != 1 || !strings.Contains(errOut, `portal address "https:" is not a URL with a host`) || srv.count("") != 0 {
		t.Errorf("login --api https://: exit %d, stderr %q, requests %v", code, errOut, srv.requests)
	}
	for _, pick := range []string{"=x", "g=", "nope"} {
		code, errOut := capture(t, &os.Stderr, func() int {
			c, _ := captureStdout(t, func() int { return Add([]string{"--pick", pick, "writing"}) })
			return c
		})
		if code != 2 || !strings.Contains(errOut, "--pick wants group=option") {
			t.Errorf("add --pick %s: exit %d, stderr %q", pick, code, errOut)
		}
	}
}
