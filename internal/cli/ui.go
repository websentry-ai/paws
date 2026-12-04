package cli

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io/fs"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/websentry-ai/paws"
	"github.com/websentry-ai/paws/internal/pack"
	"github.com/websentry-ai/paws/internal/rule"
)

// UI serves the local page: `paws ui [--port N] [--no-open]`. Read-only by design: it shows
// what is installed and what fired, and links to the catalog on the website. It binds
// to 127.0.0.1 and answers only requests addressed to that host, so another site can't read
// it through DNS rebinding. Its JSON needs the run's session, which only the printed link hands
// out, so other local processes and OS users can't read it either.
func UI(args []string) int {
	port, open := -1, true
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--no-open":
			open = false
		case "--port":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "paws: --port needs a value")
				return 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil {
				fmt.Fprintf(os.Stderr, "paws: bad port %q\n", args[i+1])
				return 2
			}
			port = n
			i++
		default:
			fmt.Fprintf(os.Stderr, "paws: unknown flag %q\nusage: unbound-paws ui [--port N] [--no-open]\n", args[i])
			return 2
		}
	}
	ln, err := listenUI(port)
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	auth := newUIAuth()
	addr := ln.Addr().String()
	url := "http://" + addr + "/#t=" + auth.link
	fmt.Printf("paws ui on %s (Ctrl-C to stop)\nThe link works once; run unbound-paws ui again to open the page in another browser.\n", url)
	if open {
		// Open a private file that redirects to the link, never the link itself: a browser's arguments
		// show in the process list, where another OS user could read the link and use it first.
		if f, err := writeRedirectFile(url); err != nil {
			fmt.Fprintf(os.Stderr, "paws: open the link yourself: %v\n", err)
		} else {
			auth.redirectFile = f
			openBrowser(f)
		}
	}
	if err := http.Serve(ln, uiHandler(addr, auth)); err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	return 0
}

// defaultUIPort keeps the page at one bookmarkable address; another free port is used if it's taken.
const defaultUIPort = 4747

// listenUI binds 127.0.0.1:port, or with port -1 (no --port) the default port, else any free one.
func listenUI(port int) (net.Listener, error) {
	if port >= 0 {
		return net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	}
	if ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(defaultUIPort))); err == nil {
		return ln, nil
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

// uiAuth guards the JSON endpoints for one run of paws ui. link is the one-time token in the URL
// fragment that ui prints and opens. The page sends it once to /api/session for session, keeps
// that in sessionStorage and sends it in the X-Paws-Session header. The link then stops working:
// the URL can leak through the process list (the browser's arguments) or the terminal. The session
// is never a cookie, because browsers send cookies for 127.0.0.1 to every port, so another local
// server could collect it. The page itself is the public embedded build and holds no data.
type uiAuth struct {
	mu           sync.Mutex
	link         string
	session      string
	redirectFile string // the file ui opened, if any; it holds the link, so it goes once the link is used
}

func newUIAuth() *uiAuth {
	return &uiAuth{link: randomToken(), session: randomToken()}
}

// randomToken is 128 random bits in hex.
func randomToken() string {
	b := make([]byte, 16)
	rand.Read(b) // since Go 1.24 it never returns an error
	return hex.EncodeToString(b)
}

// redeem uses up the link token: it reports whether t is the link, and only once.
func (a *uiAuth) redeem(t string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.link == "" || subtle.ConstantTimeCompare([]byte(t), []byte(a.link)) != 1 {
		return false
	}
	a.link = ""
	if a.redirectFile != "" {
		os.Remove(a.redirectFile)
	}
	return true
}

// writeRedirectFile writes an HTML file, readable only by this user, that sends the browser to url.
func writeRedirectFile(url string) (string, error) {
	f, err := os.CreateTemp("", "paws-ui-*.html") // mode 0600
	if err != nil {
		return "", err
	}
	u := html.EscapeString(url)
	_, err = fmt.Fprintf(f, "<!doctype html><meta charset=\"utf-8\"><meta http-equiv=\"refresh\" content=\"0;url=%s\"><title>paws</title><a href=\"%s\">Open paws ui</a>\n", u, u)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (a *uiAuth) hasSession(r *http.Request) bool {
	return subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Paws-Session")), []byte(a.session)) == 1
}

// uiHandler serves the embedded page and its JSON endpoints for a server listening on addr.
func uiHandler(addr string, auth *uiAuth) http.Handler {
	_, port, _ := net.SplitHostPort(addr)
	allowed := map[string]bool{"127.0.0.1:" + port: true, "localhost:" + port: true}
	page, _ := fs.Sub(paws.Web, "web/dist")
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.FS(page)))
	mux.HandleFunc("/api/installed", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, installedView())
	})
	mux.HandleFunc("/api/portal", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, portalView())
	})
	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		st, log := localStats()
		writeJSON(w, map[string]any{"stats": st, "log": log})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowed[r.Host] {
			http.Error(w, "paws ui answers only on its own address", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "read-only", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if r.URL.Path == "/api/session" {
			// A custom header: another origin can't send it without a CORS preflight, which this server never allows.
			if !auth.redeem(r.Header.Get("X-Paws-Link")) {
				http.Error(w, "this paws ui link was already used or is wrong: run unbound-paws ui again for a new one", http.StatusUnauthorized)
				return
			}
			writeJSON(w, map[string]string{"session": auth.session})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && !auth.hasSession(r) {
			http.Error(w, "open the link unbound-paws ui printed", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type installedBinding struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	Fires int    `json:"fires"`
}

type installedPack struct {
	Name     string             `json:"name"`
	Scope    string             `json:"scope"`
	At       string             `json:"at"`
	Picks    map[string]string  `json:"picks,omitempty"`
	Skills   []string           `json:"skills,omitempty"`
	Bindings []installedBinding `json:"bindings"`
}

// installedView lists user and project installs with each binding's local fire count.
func installedView() []installedPack {
	st, _ := localStats()
	fires := map[string]int{}
	for _, r := range st.Rules {
		fires[r.Rule] = r.Fires
	}
	out := []installedPack{}
	for _, project := range packScopes() {
		t := target(project)
		state, err := pack.LoadState(t.StateFile)
		if err != nil {
			continue
		}
		scope := "user"
		if project {
			scope = "project"
		}
		for _, n := range sortedKeys(state.Packs) {
			inst := state.Packs[n]
			ip := installedPack{Name: n, Scope: scope, At: inst.At, Picks: inst.Picks, Skills: inst.Skills, Bindings: []installedBinding{}}
			for _, rel := range inst.Bindings {
				name := ruleName(filepath.Join(pack.InstallDir(t, n), filepath.FromSlash(rel)))
				ip.Bindings = append(ip.Bindings, installedBinding{Path: rel, Name: name, Fires: fires[name]})
			}
			out = append(out, ip)
		}
	}
	return out
}

type portalSkillView struct {
	Name     string             `json:"name"`
	Bindings []installedBinding `json:"bindings"`
}

type portalStatus struct {
	LoggedIn      bool              `json:"logged_in"`
	Account       string            `json:"account,omitempty"`
	API           string            `json:"api,omitempty"`
	SyncMinutes   int               `json:"sync_minutes"`
	ConfigMinutes int               `json:"config_minutes"` // how often portal changes are checked
	Run           string            `json:"run"`            // how to run paws in a shell, for the page's hints
	Skills        []portalSkillView `json:"skills"`
}

// portalView is the portal link as the CLI sees it: credentials.json, and the skills the applied
// config turned on with their rule files under $PAWS_HOME/portal and local fire counts.
func portalView() portalStatus {
	v := portalStatus{SyncMinutes: int(defaultSyncInterval.Minutes()), ConfigMinutes: int(defaultSyncInterval.Minutes()),
		Run: cliName, Skills: []portalSkillView{}}
	if c, err := loadCredentials(); err == nil && c != nil {
		v.LoggedIn, v.Account, v.API = true, c.AccountEmail, c.API
	}
	dir := portalDir()
	if dir == "" {
		return v
	}
	st, _ := localStats()
	fires := map[string]int{}
	for _, r := range st.Rules {
		fires[r.Rule] = r.Fires
	}
	for _, name := range loadPortalState().Skills {
		sv := portalSkillView{Name: name, Bindings: []installedBinding{}}
		files, _ := filepath.Glob(filepath.Join(dir, name+"--*.md"))
		for _, f := range files {
			// The prefix also matches skill foo--bar's files for skill foo; the rule names its skill.
			data, err := os.ReadFile(f)
			r, perr := rule.Parse(data, f)
			if err != nil || perr != nil || r.Action.Skill != name {
				continue
			}
			sv.Bindings = append(sv.Bindings, installedBinding{Path: filepath.Base(f), Name: r.Name, Fires: fires[r.Name]})
		}
		v.Skills = append(v.Skills, sv)
	}
	return v
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(v)
}

func openBrowser(url string) {
	// A local file (paws ui's redirect page) goes to the browser the user set for web links, never to the app that
	// handles .html (an editor, once one registers). A web address (login's) opens as before, and so does the file
	// when that browser isn't found or won't start.
	if !strings.Contains(url, "://") {
		if cmd := browserFor(url); cmd != nil && launched(cmd) {
			return
		}
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil && !strings.Contains(err.Error(), "not found") {
		fmt.Fprintf(os.Stderr, "paws: open the page yourself: %v\n", err)
	}
}

// launched runs a browserFor command. macOS's open and Linux's gio exit once the browser has the file, non-zero when
// it can't be opened, so they are waited for. On Windows the command is the browser itself, which keeps running.
func launched(cmd *exec.Cmd) bool {
	if runtime.GOOS == "windows" {
		return cmd.Start() == nil
	}
	return cmd.Run() == nil
}

// httpHandler is the bundle id of the app macOS opens http links with, from LaunchServices' handler list (its plist
// as JSON), or "".
func httpHandler(plistJSON []byte) string {
	var ls struct {
		LSHandlers []struct {
			Scheme string `json:"LSHandlerURLScheme"`
			All    string `json:"LSHandlerRoleAll"`
		}
	}
	if json.Unmarshal(plistJSON, &ls) != nil {
		return ""
	}
	for _, h := range ls.LSHandlers {
		if strings.EqualFold(h.Scheme, "http") && h.All != "" && h.All != "-" {
			return h.All
		}
	}
	return ""
}

// desktopFile is the path of the .desktop file whose desktop ID is name, in the first of dirs that has it, or "". The
// ID of applications/kde4/konqbrowser.desktop is kde4-konqbrowser.desktop. A name with a path separator is refused:
// xdg-settings prints an ID.
func desktopFile(name string, dirs []string) string {
	if !strings.HasSuffix(name, ".desktop") || strings.ContainsAny(name, `/\`) {
		return ""
	}
	for _, d := range dirs {
		found := ""
		filepath.WalkDir(d, func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return nil
			}
			if rel, err := filepath.Rel(d, p); err == nil && strings.ReplaceAll(filepath.ToSlash(rel), "/", "-") == name {
				found = p
				return fs.SkipAll
			}
			return nil
		})
		if found != "" {
			return found
		}
	}
	return ""
}

// browserCommandLine fills a browser's registered open command (`"C:\...\msedge.exe" --single-argument %1`) with
// file as a file:// URL, which has no space or quote to escape: Chromium takes the rest of the line after
// --single-argument as it stands, quotes and all. It returns the program to run and its whole command line; ok is
// false for a command paws can't read.
func browserCommandLine(command, file string) (exe, line string, ok bool) {
	command = strings.TrimSpace(command)
	var rest string
	if strings.HasPrefix(command, `"`) {
		end := strings.Index(command[1:], `"`)
		if end < 0 {
			return "", "", false
		}
		exe, rest = command[1:end+1], command[end+2:]
	} else {
		exe, rest, _ = strings.Cut(command, " ")
	}
	if exe == "" {
		return "", "", false
	}
	u := (&neturl.URL{Scheme: "file", Path: "/" + strings.ReplaceAll(file, `\`, "/")}).String()
	if strings.Contains(rest, "%1") {
		rest = strings.Replace(rest, "%1", u, 1)
	} else {
		rest += " " + u
	}
	return exe, `"` + exe + `" ` + strings.TrimSpace(rest), true
}
