package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestUIHandler(t *testing.T) {
	t.Setenv("PAWS_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	auth := newUIAuth()
	h := uiHandler("127.0.0.1:4242", auth)
	do := func(method, path, host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Host = host
		req.Header.Set("X-Paws-Session", auth.session)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := do("GET", "/", "127.0.0.1:4242")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<title>paws</title>") {
		t.Errorf("page: %d", rec.Code)
	}
	// The page loads its bundle from the embedded build, never from another origin.
	script := regexp.MustCompile(`src="\./(assets/[^"]+\.js)"`).FindStringSubmatch(rec.Body.String())
	if script == nil {
		t.Fatalf("page should load its bundle from ./assets: %s", rec.Body)
	}
	if rec := do("GET", "/"+script[1], "127.0.0.1:4242"); rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "javascript") {
		t.Errorf("bundle %s: %d %q", script[1], rec.Code, rec.Header().Get("Content-Type"))
	}
	// The catalog is browsed on the website; this page serves none.
	if rec := do("GET", "/api/catalog", "localhost:4242"); rec.Code == 200 && json.Valid(rec.Body.Bytes()) {
		t.Errorf("catalog: %d %s", rec.Code, rec.Body)
	}
	// Fresh install: no audit log yet. Lists must be [] so the page renders its empty states.
	if rec := do("GET", "/api/stats", "127.0.0.1:4242"); !strings.Contains(rec.Body.String(), `"rules":[]`) || !strings.Contains(rec.Body.String(), `"dormant":[]`) {
		t.Errorf("empty stats should serialise lists as []: %s", rec.Body)
	}
	if rec := do("GET", "/favicon.svg", "127.0.0.1:4242"); rec.Code != 200 {
		t.Errorf("favicon: %d", rec.Code)
	}
	if rec := do("GET", "/api/portal", "127.0.0.1:4242"); !strings.Contains(rec.Body.String(), `"logged_in":false`) || !strings.Contains(rec.Body.String(), `"skills":[]`) {
		t.Errorf("logged-out portal view: %s", rec.Body)
	}
	for _, p := range []string{"/api/installed", "/api/stats"} {
		if rec := do("GET", p, "127.0.0.1:4242"); rec.Code != 200 || !json.Valid(rec.Body.Bytes()) {
			t.Errorf("%s: %d %s", p, rec.Code, rec.Body)
		}
	}
	// DNS rebinding: a request for another host name is refused.
	if rec := do("GET", "/api/stats", "evil.example:4242"); rec.Code != http.StatusForbidden {
		t.Errorf("foreign Host should be refused, got %d", rec.Code)
	}
	if rec := do("POST", "/api/installed", "127.0.0.1:4242"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("writes should be refused, got %d", rec.Code)
	}
}

// The JSON needs the run's session in a header, and only the one-time link in the URL ui prints hands
// it out. It is never a cookie: a browser would send that to every port on 127.0.0.1.
func TestUIHandlerNeedsSession(t *testing.T) {
	t.Setenv("PAWS_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	auth := newUIAuth()
	link := auth.link
	h := uiHandler("127.0.0.1:4242", auth)
	do := func(path string, header ...string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "127.0.0.1:4242"
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, p := range []string{"/api/stats", "/api/portal", "/api/installed"} {
		if rec := do(p); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d", p, rec.Code)
		}
		if rec := do(p, "X-Paws-Session", link); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with the link as session: %d", p, rec.Code)
		}
		if rec := do(p, "Cookie", "paws_ui_4242="+auth.session); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with the session as a cookie: %d", p, rec.Code)
		}
	}
	// The page is the public build; it loads without a session and shows the API's 401 itself.
	if rec := do("/"); rec.Code != 200 {
		t.Errorf("page without a session: %d", rec.Code)
	}

	if rec := do("/api/session"); rec.Code != http.StatusUnauthorized {
		t.Errorf("session without a link: %d", rec.Code)
	}
	if rec := do("/api/session", "X-Paws-Link", "wrong"); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), auth.session) {
		t.Errorf("wrong link: %d %s", rec.Code, rec.Body)
	}
	// The link in a query string or a cookie is not accepted; only the header is.
	if rec := do("/api/session?t="+link, "Cookie", "t="+link); rec.Code != http.StatusUnauthorized {
		t.Errorf("link outside the header: %d", rec.Code)
	}
	rec := do("/api/session", "X-Paws-Link", link)
	var got struct{ Session string }
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || got.Session != auth.session || got.Session == link {
		t.Fatalf("link should give the session: %d %s", rec.Code, rec.Body)
	}
	if c := rec.Result().Cookies(); len(c) != 0 {
		t.Errorf("no cookie may carry the session: %v", c)
	}
	if rec := do("/api/stats", "X-Paws-Session", got.Session); rec.Code != 200 || !json.Valid(rec.Body.Bytes()) {
		t.Errorf("stats with the session: %d %s", rec.Code, rec.Body)
	}
	// The link works once: a second browser, or whoever read it from the process list, gets nothing.
	if rec := do("/api/session", "X-Paws-Link", link); rec.Code != http.StatusUnauthorized || strings.Contains(rec.Body.String(), auth.session) {
		t.Errorf("used link: %d %s", rec.Code, rec.Body)
	}
	if rec := do("/api/stats", "X-Paws-Session", "x"+got.Session[1:]); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong session: %d", rec.Code)
	}
}

// ui opens a private file that redirects to the link, so the link never shows in the browser's
// arguments; the file goes once the link is used.
func TestUIRedirectFile(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	auth := newUIAuth()
	url := "http://127.0.0.1:4242/#t=" + auth.link
	f, err := writeRedirectFile(url)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(f)
	if !strings.Contains(string(data), `content="0;url=`+url+`"`) {
		t.Errorf("redirect file: %s", data)
	}
	if fi, err := os.Stat(f); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("redirect file should be 0600: %v %v", fi.Mode(), err)
	}
	auth.redirectFile = f
	if auth.redeem("wrong"); !fileExists(f) {
		t.Error("a wrong link must not remove the file")
	}
	if !auth.redeem(auth.link) || fileExists(f) {
		t.Error("using the link should remove the file")
	}
}

func TestUIPortalView(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PAWS_HOME", home)
	os.WriteFile(filepath.Join(home, "credentials.json"), []byte(`{"api":"https://paws-api.getunbound.ai","token":"t","account_email":"a@example.com"}`), 0o600)
	os.MkdirAll(filepath.Join(home, "portal"), 0o700)
	os.WriteFile(filepath.Join(home, "portal", "state.json"), []byte(`{"skills":["humanizer","humanizer--x"]}`), 0o600)
	// Skill humanizer--x's file also starts with "humanizer--"; it must not count for humanizer.
	os.WriteFile(filepath.Join(home, "portal", "humanizer--x--3.md"), []byte("---\nname: humanizer--x--3\nevent: pre-tool\nmatcher:\n  tool: Bash\naction:\n  type: require-skill\n  skill: humanizer--x\n---\n"), 0o600)
	os.WriteFile(filepath.Join(home, "portal", "humanizer--7.md"), []byte("---\nname: humanizer--7\nevent: pre-tool\nmatcher:\n  tool: Bash\naction:\n  type: require-skill\n  skill: humanizer\n---\n"), 0o600)
	v := portalView()
	if !v.LoggedIn || v.Account != "a@example.com" || v.SyncMinutes != 5 || v.ConfigMinutes != 5 {
		t.Errorf("login state: %+v", v)
	}
	if len(v.Skills) != 2 || v.Skills[0].Name != "humanizer" || len(v.Skills[0].Bindings) != 1 || v.Skills[0].Bindings[0].Name != "humanizer--7" ||
		len(v.Skills[1].Bindings) != 1 || v.Skills[1].Bindings[0].Name != "humanizer--x--3" {
		t.Errorf("portal skills: %+v", v.Skills)
	}
}

func TestListenUIDefaultPortFallsBack(t *testing.T) {
	first, err := listenUI(-1)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if !strings.HasSuffix(first.Addr().String(), ":4747") {
		t.Skipf("default port already taken by something else: %s", first.Addr())
	}
	second, err := listenUI(-1)
	if err != nil {
		t.Fatalf("with the default port taken, ui should use another: %v", err)
	}
	defer second.Close()
	if strings.HasSuffix(second.Addr().String(), ":4747") {
		t.Errorf("second listener got the taken port: %s", second.Addr())
	}
	if _, err := listenUI(4747); err == nil {
		t.Error("an explicit --port that's taken should fail, not move")
	}
}

// In $HOME outside a repo the project and user targets are both ~/.paws: list each pack once.
func TestInstalledViewListsHomePacksOnce(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	t.Setenv("PAWS_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Chdir(home)
	os.MkdirAll(filepath.Join(home, ".paws"), 0o755)
	os.WriteFile(filepath.Join(home, ".paws", "installed.yaml"), []byte("packs:\n  writing:\n    at: \"2026-11-05T00:00:00Z\"\n"), 0o644)
	if got := installedView(); len(got) != 1 || got[0].Scope != "user" {
		t.Fatalf("want writing once, as user; got %+v", got)
	}
}

// On Windows paws ui opens its redirect file with the browser registered for http links: Windows may hand a .html
// file to an editor, or ask, once Visual Studio Code or Cursor has registered for .html.
func TestBrowserCommandLine(t *testing.T) {
	file := `C:\Users\Alice Smith\AppData\Local\Temp\paws-ui-1.html`
	u := "file:///C:/Users/Alice%20Smith/AppData/Local/Temp/paws-ui-1.html"
	for _, c := range []struct{ command, exe, line string }{
		{`"C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe" --single-argument %1`,
			`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
			`"C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe" --single-argument ` + u},
		{`"C:\Program Files\Mozilla Firefox\firefox.exe" -osint -url "%1"`,
			`C:\Program Files\Mozilla Firefox\firefox.exe`,
			`"C:\Program Files\Mozilla Firefox\firefox.exe" -osint -url "` + u + `"`},
		{`C:\browser.exe`, `C:\browser.exe`, `"C:\browser.exe" ` + u},
	} {
		exe, line, ok := browserCommandLine(c.command, file)
		if !ok || exe != c.exe || line != c.line {
			t.Errorf("browserCommandLine(%s) =\n %q, %q, %v; want\n %q, %q", c.command, exe, line, ok, c.exe, c.line)
		}
	}
	for _, bad := range []string{`"C:\unclosed.exe %1`, ``} {
		if _, _, ok := browserCommandLine(bad, file); ok {
			t.Errorf("browserCommandLine(%q) should fail", bad)
		}
	}
}

// macOS: the app LaunchServices opens http links with, which is the web browser even when an editor has taken .html.
func TestHTTPHandler(t *testing.T) {
	for in, want := range map[string]string{
		`{"LSHandlers":[{"LSHandlerContentType":"public.html","LSHandlerRoleAll":"com.microsoft.vscode"},` +
			`{"LSHandlerURLScheme":"https","LSHandlerRoleAll":"org.mozilla.firefox"},` +
			`{"LSHandlerURLScheme":"http","LSHandlerRoleAll":"org.mozilla.firefox"}]}`: "org.mozilla.firefox",
		`{"LSHandlers":[{"LSHandlerURLScheme":"http","LSHandlerRoleAll":"-"}]}`:                "",
		`{"LSHandlers":[{"LSHandlerURLScheme":"mailto","LSHandlerRoleAll":"com.apple.mail"}]}`: "",
		`not json`: "",
	} {
		if got := httpHandler([]byte(in)); got != want {
			t.Errorf("httpHandler(%s) = %q, want %q", in, got, want)
		}
	}
}

// Linux: the default web browser's .desktop file, the user's folder first.
func TestDesktopFile(t *testing.T) {
	user, system := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(system, "firefox.desktop"), nil, 0o644)
	os.WriteFile(filepath.Join(user, "firefox.desktop"), nil, 0o644)
	os.WriteFile(filepath.Join(system, "chromium.desktop"), nil, 0o644)
	os.MkdirAll(filepath.Join(system, "kde4"), 0o755)
	os.WriteFile(filepath.Join(system, "kde4", "konqbrowser.desktop"), nil, 0o644)
	dirs := []string{user, system}
	for name, want := range map[string]string{
		"firefox.desktop":          filepath.Join(user, "firefox.desktop"),
		"chromium.desktop":         filepath.Join(system, "chromium.desktop"),
		"kde4-konqbrowser.desktop": filepath.Join(system, "kde4", "konqbrowser.desktop"), // a desktop ID from a subfolder
		"missing.desktop":          "",
		"../firefox.desktop":       "",
		"firefox":                  "",
	} {
		if got := desktopFile(name, dirs); got != want {
			t.Errorf("desktopFile(%q) = %q, want %q", name, got, want)
		}
	}
}
