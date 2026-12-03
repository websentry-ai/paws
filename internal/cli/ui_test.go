package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestUIHandler(t *testing.T) {
	t.Setenv("PAWS_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	auth := newUIAuth()
	h := uiHandler("127.0.0.1:4242", auth)
	session := &http.Cookie{Name: "paws_ui_4242", Value: auth.session}
	do := func(method, path, host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		req.Host = host
		req.AddCookie(session)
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

// The JSON needs the run's session cookie, and only the one-time link in the URL ui prints hands it out.
func TestUIHandlerNeedsSession(t *testing.T) {
	t.Setenv("PAWS_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	auth := newUIAuth()
	link := auth.link
	h := uiHandler("127.0.0.1:4242", auth)
	do := func(path string, c *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "127.0.0.1:4242"
		if c != nil {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for _, p := range []string{"/api/stats", "/api/portal", "/api/installed"} {
		if rec := do(p, nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a cookie: %d", p, rec.Code)
		}
		if rec := do(p, &http.Cookie{Name: "paws_ui_4242", Value: link}); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with the link token as cookie: %d", p, rec.Code)
		}
	}
	// The page is the public build; it loads without a cookie and shows the API's 401 itself.
	if rec := do("/", nil); rec.Code != 200 {
		t.Errorf("page without a cookie: %d", rec.Code)
	}

	if rec := do("/?t=wrong", nil); rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
		t.Errorf("wrong link: %d, cookies %v", rec.Code, rec.Result().Cookies())
	}
	rec := do("/?t="+link, nil)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("link should redirect to /: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	cs := rec.Result().Cookies()
	if len(cs) != 1 || cs[0].Name != "paws_ui_4242" || cs[0].Value == link || !cs[0].HttpOnly || cs[0].SameSite != http.SameSiteStrictMode || cs[0].Path != "/" {
		t.Fatalf("link should set an HttpOnly SameSite=Strict session cookie: %+v", cs)
	}
	if rec := do("/api/stats", cs[0]); rec.Code != 200 || !json.Valid(rec.Body.Bytes()) {
		t.Errorf("stats with the session: %d %s", rec.Code, rec.Body)
	}
	// The link works once: a second browser, or whoever read it from the process list, gets nothing.
	if rec := do("/?t="+link, nil); rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
		t.Errorf("used link: %d, cookies %v", rec.Code, rec.Result().Cookies())
	}
	// The browser that has the session can open the link again (a reload before the redirect).
	if rec := do("/?t="+link, cs[0]); rec.Code != http.StatusSeeOther {
		t.Errorf("used link with the session: %d", rec.Code)
	}
	if rec := do("/api/stats", &http.Cookie{Name: "paws_ui_4242", Value: "x" + cs[0].Value[1:]}); rec.Code != http.StatusUnauthorized {
		t.Errorf("wrong session cookie: %d", rec.Code)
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
