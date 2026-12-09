package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/websentry-ai/paws/internal/gate"
)

// The portal is opt-in. Only `paws login`, `paws sync` and, once logged in, the async
// UserPromptSubmit and Stop hooks and the session-start sync talk to it. The PreToolUse gate never does.

// defaultPortalAPI is a placeholder until the hosted portal's address is final.
const defaultPortalAPI = "https://paws-api.getunbound.ai"

// defaultSiteURL is the paws website, where the catalog is browsed.
const defaultSiteURL = "https://paws.getunbound.ai"

// Test seams: tests replace these so polling doesn't wait and no browser opens; loginSaved runs right after login's
// save, where another paws command could log in next; writeCredentials is login's save.
var (
	sleep            = time.Sleep
	openURL          = openBrowser
	loginSaved       = func() {}
	writeCredentials = func(path string, c credentials) error { return writePrivate(path, c) }
)

// portalClient and portalCtx carry every portal request; a hook round swaps in a shorter
// per-request timeout and an overall deadline (portalCtx also bounds skill downloads).
var (
	portalClient = &http.Client{Timeout: 30 * time.Second}
	portalCtx    = context.Background()
)

// checkPortalAPI allows https, and plain http only to this machine: the token and every
// upload ride on it. loopback reports the http case, which login warns about.
func checkPortalAPI(api string) (loopback bool, err error) {
	u, err := url.Parse(api)
	if err != nil || u.Host == "" {
		return false, fmt.Errorf("portal address %q is not a URL with a host, like https://paws-api.example.com", api)
	}
	switch host := u.Hostname(); {
	case u.Scheme == "https":
		return false, nil
	case u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1"):
		return true, nil
	}
	return false, fmt.Errorf("portal address %q must use https (plain http is allowed for localhost only)", api)
}

// credentials is $PAWS_HOME/credentials.json, written by `paws login`.
type credentials struct {
	API       string          `json:"api"`
	Token     string          `json:"token"`
	DeviceID  json.RawMessage `json:"device_id,omitempty"` // kept as the portal sent it
	CreatedAt string          `json:"created_at"`
	// AccountEmail is the account this machine joined; empty when the portal predates it.
	AccountEmail string `json:"account_email,omitempty"`
	// SyncFrom is sync's cursor when this login began: this login's syncs upload only the audit records after it.
	// Empty when nothing had been synced, or for a login from before scan.
	SyncFrom  string `json:"sync_from,omitempty"`
	SyncFromN int    `json:"sync_from_count,omitempty"` // with SyncFrom, sync's cursor: records at that second up to here
	SyncFromV int    `json:"sync_from_v,omitempty"`     // with SyncFrom, the cursor's V (see syncCursor)
	// Replaces is the token of this laptop's old device of the same account when handing it over to this login
	// (POST /device/replace) failed: `paws sync` tries once more.
	Replaces string `json:"replaces,omitempty"`
}

func credentialsPath() string {
	dir := gate.UserDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "credentials.json")
}

// loadCredentials returns nil, nil when the user never logged in.
func loadCredentials() (*credentials, error) {
	path := credentialsPath()
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return credentialsFrom(path, data)
}

// credentialsFrom parses credentials.json's bytes as loadCredentials does.
func credentialsFrom(path string, data []byte) (*credentials, error) {
	var c credentials
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s is unreadable (%v); run `%s login` again", path, err, cliName)
	}
	if c.Token == "" || c.API == "" {
		return nil, nil
	}
	if _, err := checkPortalAPI(c.API); err != nil {
		return nil, fmt.Errorf("%s: %v; run `%s login` again", path, err, cliName)
	}
	return &c, nil
}

// writePrivate writes a 0600 file in a 0700 directory (the token is a secret), atomically: a failed write leaves the
// old file whole.
func writePrivate(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, append(data, '\n'), 0o600)
}

// postJSON posts body to url and returns the status and response body.
func postJSON(url, token string, body any) (int, []byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return portalDo(req, token)
}

// getJSON fetches url and returns the status and response body.
func getJSON(url, token string) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	return portalDo(req, token)
}

func portalDo(req *http.Request, token string) (int, []byte, error) {
	req = req.WithContext(portalCtx)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := portalClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxPortalResponse))
	return resp.StatusCode, out, err
}

// maxPortalResponse bounds what paws reads from the portal; a config with many rule texts fits.
const maxPortalResponse = 8 << 20

// portalError turns an unexpected response into an error, using the portal's {"error": "..."}.
func portalError(status int, body []byte) error {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return fmt.Errorf("portal: %s (HTTP %d)", printable(e.Error), status)
	}
	if status == http.StatusForbidden && bytes.Contains(bytes.ToLower(body[:min(len(body), 512)]), []byte("<html")) {
		// A web page, not the portal's JSON: a firewall or proxy in front of it refused the request.
		return fmt.Errorf("portal: the request was blocked before it reached the paws portal (HTTP 403 from a firewall or proxy); try again later, and report it if it keeps happening")
	}
	return fmt.Errorf("portal: unexpected HTTP %d", status)
}

type deviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	Interval        int    `json:"interval"`
	ExpiresIn       int    `json:"expires_in"`
}

type deviceToken struct {
	Status       string          `json:"status"`
	Token        string          `json:"token"`
	DeviceID     json.RawMessage `json:"device_id"`
	AccountEmail string          `json:"account_email"`
}

// printable drops control characters (escape sequences, newlines), format characters (bidi overrides and isolates,
// zero-width characters) and line or paragraph separators from text the portal or a repo's rules sent, so it can't
// rewrite the terminal, forge extra output lines, or show text in another order than it reads.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return -1
		}
		return r
	}, s)
}

// Login links this machine to a portal account: `paws login` shows a code that the user confirms on the paws site,
// signed in to their own account. Then it syncs once, so the portal sees this machine's skills right away.
// The portal is the default one unless --api names another: PAWS_PORTAL_API is ignored here, so a pasted variable
// can't send the login to a server that approves anything. Logging in to a portal other than the default (a pasted
// `--api`), or moving a logged-in laptop to another account or portal, asks first on the terminal, and without one it
// is refused.
func Login(args []string) int {
	args, scan, days, ok := loginScanFlags(args)
	api, apiOK := loginAPI(args)
	if !ok || !apiOK {
		fmt.Fprintln(os.Stderr, "usage: unbound-paws login [--api <url>] [--scan [--days 30|90]]")
		return 2
	}
	// An agent never logs in, first login included: the code it would print can be approved by anyone who gets it,
	// and then this laptop syncs to their account and enforces their rules.
	if k := agentEnv(); k != "" {
		fmt.Fprintf(os.Stderr, "paws: %s is set, so an agent runs this. Logging in links this laptop to an account: run `%s login` yourself, in your own terminal.\n", k, cliName)
		return 1
	}
	path := credentialsPath()
	if path == "" {
		fmt.Fprintln(os.Stderr, "paws: no home directory for credentials.json; set PAWS_HOME")
		return 1
	}
	if v := strings.TrimRight(os.Getenv("PAWS_PORTAL_API"), "/"); v != "" && v != api {
		fmt.Fprintf(os.Stderr, "paws: login ignores PAWS_PORTAL_API; to log in to %s, run `%s login --api %s`\n", printable(v), cliName, printable(v))
	}
	loopback, err := checkPortalAPI(api)
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	if loopback {
		fmt.Fprintf(os.Stderr, "paws: warning: %s is plain http; use it only for a local portal\n", api)
	}
	// Questions come before the portal is contacted where they can: a portal other than the default, and a login this
	// laptop already holds elsewhere or can't read. A loopback portal is this machine, so it isn't asked about.
	in := bufio.NewReader(os.Stdin)
	// The login is checked against this snapshot, and the new one is saved only over it (see withCredentials).
	snap := credsSnapshot()
	old, oldErr := currentLogin(path, snap)
	host := portalHost(api)
	if api != defaultPortalAPI && !loopbackHost(api) && (old == nil || strings.TrimSuffix(old.API, "/") != api) &&
		!ask(in, fmt.Sprintf("Log in to a non-default portal %s?", host),
			fmt.Sprintf("not logging in to the non-default portal %s without a terminal to confirm.", host), "Not logged in.") {
		return 1
	}
	switched := false
	switch {
	case oldErr != nil:
		if !confirmReplaceUnreadable(in, oldErr, host) {
			return 1
		}
	case old != nil && strings.TrimSuffix(old.API, "/") != api:
		if !confirmSwitch(in, old, "", api) {
			return 1
		}
		switched = true
	}
	// No token to replace goes with the login: the old device is retired only once the new login is saved, so a
	// refused switch or a failed save never leaves the laptop with neither.
	tok, err := deviceLogin(api)
	if errors.Is(err, errAccountDeleted) {
		fmt.Fprintln(os.Stderr, accountDeletedMessage)
		return 1
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	}
	c := credentials{API: api, Token: tok.Token, DeviceID: tok.DeviceID, CreatedAt: time.Now().UTC().Format(time.RFC3339),
		AccountEmail: strings.TrimSpace(printable(tok.AccountEmail))}
	// The account is known only once the code is confirmed; an unknown one on either side counts as another. A "no"
	// keeps the old login and gives the new device back.
	if old != nil && !switched && !sameAccount(old, c.AccountEmail, api) {
		if !confirmSwitch(in, old, c.AccountEmail, api) {
			logoutDevice(api, c.Token)
			return 1
		}
		switched = true
	}
	// Save over the login that was checked. If another paws command changed it while the browser step was pending,
	// whatever is there now is a login this one would replace: asked about like any switch.
	var saved credsState
	var asideErr error // the old portal folder couldn't be moved aside
	var aside string   // where it went, to delete once the new login is saved
	for tries := 0; ; tries++ {
		// One critical section: on a switch (or over a login paws couldn't read) the old login's portal folder (rules
		// and state) is swapped out with the save. It moves aside first; if the save then fails it moves back, so the
		// old login keeps its rules; if the folder can't move, the switch fails. Another login can't land in between,
		// and the laptop never enforces the old account's rules under the new login.
		var restoreErr error
		changed, err := withCredentials(snap, func() error {
			// A switch killed before this left the laptop login's folder aside: settle it against the credentials on
			// disk first, so it is set aside again below on a switch, or kept when this login is to the same account.
			recoverPortalAsideLocked(snap)
			if switched || oldErr != nil {
				owner, _ := ownerOf(snap)
				a, err := setPortalAside(owner)
				if err != nil {
					asideErr = err
					return err
				}
				aside = a
			}
			// Scan needs to know which audit records this account received through sync: the cursor as it stands at
			// the save. Taken here, under the lock the old login's uploads move the cursor under, so none lands
			// between the two (say while login waited on a question).
			cur, record := accountSyncFrom(api, c.AccountEmail)
			c.SyncFrom, c.SyncFromN, c.SyncFromV = cur.TS, cur.N, cur.V
			if err := writeCredentials(path, c); err != nil {
				if aside != "" {
					restoreErr = putPortalBack(aside)
				}
				return err
			}
			record()
			saved = credsSnapshot()
			return nil
		})
		if asideErr != nil {
			logoutDevice(api, c.Token)
			fmt.Fprintf(os.Stderr, "paws: couldn't move the old login's portal rules out of %s (%v); kept the old login. Remove that folder's rule files, then run `%s login` again\n", portalDir(), asideErr, cliName)
			return 1
		}
		if err != nil {
			// The old credentials stay (the write is atomic); give the new device back so it doesn't linger.
			logoutDevice(api, c.Token)
			fmt.Fprintf(os.Stderr, "paws: saving credentials: %v; kept the old login\n", err)
			if restoreErr != nil {
				fmt.Fprintf(os.Stderr, "paws: the old login's portal rules are in %s and couldn't go back (%v); move that folder to %s\n", aside, restoreErr, portalDir())
			}
			return 1
		}
		if !changed {
			break
		}
		snap = credsSnapshot()
		old, oldErr = currentLogin(path, snap)
		// The same checks as before the browser step: the same account on the same portal is no switch.
		switched = old != nil && !sameAccount(old, c.AccountEmail, api)
		ok := tries < 2
		if !ok {
			fmt.Fprintf(os.Stderr, "paws: the login on this laptop kept changing while you were confirming the code (another paws command is logging in or out); this login wasn't saved. Run `%s login` again once that command is done\n", cliName)
		}
		if ok && (oldErr != nil || switched) {
			fmt.Fprintln(os.Stderr, "paws: the login on this laptop changed while you were confirming the code")
			if oldErr != nil {
				ok = confirmReplaceUnreadable(in, oldErr, host)
			} else {
				ok = confirmSwitch(in, old, c.AccountEmail, api)
			}
		}
		if !ok {
			logoutDevice(api, c.Token)
			return 1
		}
	}
	loginSaved()
	if aside != "" {
		if err := os.RemoveAll(aside); err != nil {
			fmt.Fprintf(os.Stderr, "paws: the old login's portal rules are set aside in %s and couldn't be removed (%v); delete that folder\n", aside, err)
		}
	}
	saved = handOver(path, &c, old, switched, saved)
	// A handover an earlier login left pending is dropped with the login it belonged to: its device is logged out.
	if old != nil {
		logoutPending(old)
	}
	whileLoggedIn(&c, func() error {
		if st := loadPortalState(); st.Revoked {
			st.Revoked, st.AccountDeleted = false, false
			return savePortalState(st)
		}
		return nil
	})
	if c.AccountEmail != "" {
		fmt.Printf("Logged in as %s.\n", c.AccountEmail)
	} else {
		fmt.Println("Logged in.")
	}
	return firstSync(&c, saved, scan, days)
}

// handOver runs once login c is saved over old (saved is credentials.json as login wrote it): another account's or
// portal's device is logged out where it lives, as `paws logout` does; the same account's hands its scan and
// inventory over to the new device. It returns credentials.json as this login last wrote it.
func handOver(path string, c, old *credentials, switched bool, saved credsState) credsState {
	switch {
	case switched:
		retireOld(old)
	case old != nil:
		if err := replaceOld(c, old); err != nil {
			// Keep the old token for `paws sync` to try again, only in the login this command saved.
			pending := *c
			pending.Replaces = old.Token
			changed, werr := withCredentials(saved, func() error {
				if err := writePrivate(path, pending); err != nil {
					return err
				}
				saved = credsSnapshot()
				return nil
			})
			switch {
			case werr != nil || changed:
				why := "the login changed meanwhile"
				if werr != nil {
					why = werr.Error()
				}
				fmt.Fprintf(os.Stderr, "paws: couldn't hand the laptop's old device over to this login (%v), and couldn't save it to try again (%s); it won't be retried: remove the older entry for this laptop under Settings, Your laptops\n", err, why)
			default:
				c.Replaces = old.Token
				fmt.Fprintf(os.Stderr, "paws: couldn't hand the laptop's old device over to this login (%v); `%s sync` tries again\n", err, cliName)
			}
		}
	}
	return saved
}

// firstSync is login's first sync, and the scan --scan asked for. It uploads with this login's token and applies its
// account's config only while credentials.json still holds this login (saved): another login saved meanwhile (the
// handover waits on the network) owns the laptop now.
func firstSync(c *credentials, saved credsState, scan bool, days int) int {
	if changed, err := withCredentials(saved, func() error { return nil }); changed || err != nil {
		fmt.Fprintf(os.Stderr, "paws: another paws command changed the login on this laptop meanwhile; skipped the first sync for this one\n")
		return 1
	}
	cwd, _ := os.Getwd()
	rep, err := syncNow(c, cwd)
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: first sync failed: %v (run `%s sync` to retry)\n", err, cliName)
		if scan {
			fmt.Fprintf(os.Stderr, "paws: skipped the scan; run `%s scan` once sync works\n", cliName)
		}
		return 0
	}
	printSyncReport(rep)
	if !globallyHooked() {
		fmt.Printf("Skills you turn on in the portal apply only where paws is registered. To use them in every project: %s init --global\n", cliName)
	}
	if scan && runScan(c, days, false) != 0 {
		fmt.Fprintf(os.Stderr, "paws: logged in, but the scan didn't go through (run `%s scan` to retry)\n", cliName)
	}
	return 0
}

// loginAPI reads `--api URL`; with no arguments, login uses the default portal.
func loginAPI(args []string) (string, bool) {
	switch {
	case len(args) == 0:
		return defaultPortalAPI, true
	case len(args) == 2 && args[0] == "--api" && args[1] != "":
		return strings.TrimRight(args[1], "/"), true
	}
	return "", false
}

// confirmSwitch asks before this laptop leaves the login in old for another account (newEmail) or another portal
// (newEmail is "" when only the portal changed, since the account is known only after the browser step). Without a
// terminal it refuses and says how to switch on purpose.
func confirmSwitch(in *bufio.Reader, old *credentials, newEmail, api string) bool {
	from, to := "an account", "an account"
	if old.AccountEmail != "" {
		from = old.AccountEmail
	}
	if newEmail != "" {
		to = newEmail
	}
	host := portalHost(api)
	if oldHost := portalHost(old.API); oldHost != host {
		from += " on " + oldHost
	}
	return ask(in, fmt.Sprintf("This laptop is linked to %s. Link it to %s on %s instead?", from, to, host),
		fmt.Sprintf("this laptop is linked to %s; not linking it to %s on %s without a terminal to confirm. To switch, run `%s logout`, then `%s login` again.", from, to, host, cliName, cliName),
		"Kept the current login.")
}

// sameAccount reports whether old is a login to account email on portal api; an account either side doesn't name
// counts as another.
func sameAccount(old *credentials, email, api string) bool {
	return strings.TrimSuffix(old.API, "/") == api && old.AccountEmail != "" && strings.EqualFold(old.AccountEmail, email)
}

// currentLogin is the login in snap. A file paws can't read, or one with no token or portal address, may still be
// someone's login: it is reported as one paws can't read, so it is replaced only when asked.
func currentLogin(path string, snap credsState) (*credentials, error) {
	old, err := snap.login(path)
	if old == nil && err == nil && !snap.missing {
		err = fmt.Errorf("%s has no token or portal address", path)
	}
	return old, err
}

// confirmReplaceUnreadable asks before a login replaces one paws can't read.
func confirmReplaceUnreadable(in *bufio.Reader, readErr error, host string) bool {
	fmt.Fprintf(os.Stderr, "paws: can't read the current login: %v\n", readErr)
	return ask(in, fmt.Sprintf("Replace it with a login on %s?", host),
		fmt.Sprintf("not replacing a login paws can't read without a terminal to confirm. To replace it, run `%s logout`, then `%s login` again.", cliName, cliName),
		"Kept the current login.")
}

// ask puts a yes/no question to the person at the terminal (no is the default). Without a terminal it prints refusal
// and answers no: an agent or a pasted script can't say yes.
func ask(in *bufio.Reader, question, refusal, no string) bool {
	if !byPerson() { // a terminal, and no agent's marker: an agent never answers these
		if k := agentEnv(); k != "" {
			fmt.Fprintf(os.Stderr, "paws: %s is set, so an agent runs this; run it yourself, in your terminal.\n", k)
		}
		fmt.Fprintln(os.Stderr, "paws: "+refusal)
		return false
	}
	fmt.Print(question + " [y/N] ")
	line, err := in.ReadString('\n')
	if err != nil {
		fmt.Println()
	}
	if a := strings.ToLower(strings.TrimSpace(line)); a == "y" || a == "yes" {
		return true
	}
	fmt.Println(no)
	return false
}

// loopbackHost reports whether a portal address is this machine.
func loopbackHost(api string) bool {
	u, err := url.Parse(api)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// replaceOld has the new device of the same account take over from the laptop's old one (its scan and inventory)
// with POST /device/replace. A portal from before that endpoint (404) gets the old device logged out instead. Any
// other failure keeps the old device as it is (logging it out would drop the handover) and returns the error.
func replaceOld(c, old *credentials) error {
	status, body, err := postJSON(c.API+"/paws/v1/device/replace", c.Token, map[string]string{"replaces": old.Token})
	switch {
	case err != nil:
		return err
	case status/100 == 2:
		return nil
	case status == http.StatusNotFound:
		retireOld(old)
		return nil
	}
	return portalError(status, body)
}

// logoutPending logs out the older device c still meant to hand over (Replaces), best effort, before the token is
// forgotten; if that fails, it says where to remove it.
func logoutPending(c *credentials) {
	if c.Replaces == "" || logoutPendingQuietly(c) {
		return
	}
	fmt.Fprintf(os.Stderr, "paws: couldn't log out an older device of this laptop on %s; remove it under Settings, Your laptops there\n", portalHost(c.API))
}

// logoutPendingQuietly logs out the device c.Replaces names and reports whether that worked (or there was none).
func logoutPendingQuietly(c *credentials) bool {
	if c.Replaces == "" {
		return true
	}
	return logoutDevice(c.API, c.Replaces)
}

// retryReplace is `paws sync`'s one more try at a handover login couldn't finish. Either way the pending token is
// forgotten; if this try fails too, the user removes the old laptop in Settings. The request can take a while, and a
// login or logout may replace credentials.json meanwhile: the token is cleared only in the file as it is now, and only
// if that file still holds this login and this pending token (compare and swap); c is never written back. It returns
// false when the login changed under it, so the caller stops instead of syncing with a login that is gone.
func retryReplace(c *credentials) bool {
	if c.Replaces == "" {
		return true
	}
	path := credentialsPath()
	snap := credsSnapshot()
	sameLogin := func(s credsState) *credentials {
		cur, _ := s.login(path)
		if cur == nil || cur.Token != c.Token || cur.API != c.API {
			return nil
		}
		return cur
	}
	start := sameLogin(snap)
	if start == nil || start.Replaces != c.Replaces {
		return start != nil
	}
	pending := c.Replaces
	err := replaceOld(c, &credentials{API: c.API, Token: pending, AccountEmail: c.AccountEmail})
	c.Replaces = ""
	start.Replaces = ""
	changed, werr := withCredentials(snap, func() error { return writePrivate(path, start) })
	if changed && sameLogin(credsSnapshot()) == nil {
		return false
	}
	if werr != nil && err == nil {
		err = werr
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "paws: couldn't hand the laptop's old device over to this login (%v); remove the older entry for this laptop under Settings, Your laptops\n", err)
	}
	return true
}

// retireOld logs a login this laptop just left out of its portal; if that fails, it says where to remove it.
func retireOld(old *credentials) {
	if logoutDevice(old.API, old.Token) {
		return
	}
	who := "the account"
	if old.AccountEmail != "" {
		who = old.AccountEmail
	}
	fmt.Fprintf(os.Stderr, "paws: couldn't log this laptop out of %s on %s; remove it under Settings, Your laptops there\n", who, portalHost(old.API))
}

// portalHost is the host (and port) of a portal address, for the switch question.
func portalHost(api string) string {
	if u, err := url.Parse(api); err == nil && u.Host != "" {
		return printable(u.Host)
	}
	return printable(api)
}

// loginScanFlags takes --scan and --days N out of login's arguments; --days needs --scan.
func loginScanFlags(args []string) (rest []string, scan bool, days int, ok bool) {
	days = defaultScanDays
	daysSet := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--scan":
			scan = true
		case args[i] == "--days" && i+1 < len(args):
			i++
			n, err := strconv.Atoi(args[i])
			if err != nil || !scanDays[n] {
				return nil, false, 0, false
			}
			days, daysSet = n, true
		default:
			rest = append(rest, args[i])
		}
	}
	return rest, scan, days, scan || !daysSet
}

// deviceLogin shows a code to confirm in the browser and waits for the confirmation.
func deviceLogin(api string) (deviceToken, error) {
	dc, err := requestDeviceCode(api)
	if err != nil {
		return deviceToken{}, err
	}
	fmt.Printf("Open %s and confirm code %s\n", printable(dc.VerificationURI), printable(dc.UserCode))
	if u, err := url.Parse(dc.VerificationURI); err == nil && (u.Scheme == "https" || u.Scheme == "http") {
		openURL(dc.VerificationURI)
	}
	fmt.Println("Waiting for confirmation (Ctrl-C to cancel)...")
	return pollDeviceToken(api, dc)
}

// deviceInfo names this machine to the portal.
func deviceInfo() map[string]string {
	host, _ := os.Hostname()
	return map[string]string{"device_name": host, "os": runtime.GOOS, "paws_version": Version}
}

func requestDeviceCode(api string) (deviceCode, error) {
	var dc deviceCode
	status, resp, err := postJSON(api+"/paws/v1/device/code", "", deviceInfo())
	if err != nil {
		return dc, err
	}
	if status != http.StatusOK {
		return dc, portalError(status, resp)
	}
	if err := json.Unmarshal(resp, &dc); err != nil || dc.DeviceCode == "" || dc.UserCode == "" {
		return dc, fmt.Errorf("portal: malformed device code response")
	}
	return dc, nil
}

// maxDeviceWait bounds the device flow whatever expires_in the portal sends.
const maxDeviceWait = 15 * time.Minute

// pollDeviceToken asks every interval seconds (default 5, at most 60) until the code is
// confirmed, denied or expired, giving up once expires_in (at most 15 minutes) has passed.
func pollDeviceToken(api string, dc deviceCode) (deviceToken, error) {
	body := map[string]string{"device_code": dc.DeviceCode}
	interval := time.Duration(min(dc.Interval, 60)) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	limit := time.Duration(dc.ExpiresIn) * time.Second
	if limit <= 0 || limit > maxDeviceWait {
		limit = maxDeviceWait
	}
	for waited := time.Duration(0); waited < limit; waited += interval {
		sleep(interval)
		var tok deviceToken
		status, resp, err := postJSON(api+"/paws/v1/device/token", "", body)
		if err != nil {
			return tok, err
		}
		json.Unmarshal(resp, &tok)
		switch status {
		case http.StatusPreconditionRequired: // 428: not confirmed yet
			continue
		case http.StatusForbidden:
			if isAccountDeleted(resp) {
				return tok, errAccountDeleted
			}
			return tok, errors.New("the login was denied")
		case http.StatusGone:
			return tok, fmt.Errorf("the code expired; run `%s login` again", cliName)
		case http.StatusOK:
			if tok.Status == "ok" && tok.Token != "" {
				return tok, nil
			}
			return tok, errors.New("portal: malformed token response")
		default:
			return tok, portalError(status, resp)
		}
	}
	return deviceToken{}, fmt.Errorf("the code expired; run `%s login` again", cliName)
}

// Logout forgets the portal token and everything the portal config put in place: `paws logout`.
func Logout(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: unbound-paws logout")
		return 2
	}
	return logout(false)
}

// logoutDevice logs the device token names out of portal api (POST /device/logout) and reports whether it is gone
// (see retired).
func logoutDevice(api, token string) bool {
	status, _, err := postJSON(strings.TrimSuffix(api, "/")+"/paws/v1/device/logout", token, map[string]string{})
	return err == nil && retired(status)
}

// retired reports whether a device/logout status means nothing is left to retire: success, a login the portal
// already forgot (401), or a portal from before the endpoint (404).
func retired(status int) bool {
	return status/100 == 2 || status == http.StatusUnauthorized || status == http.StatusNotFound
}

// logout is Logout. With strict, a portal that can't be reached or that answers anything else keeps the credentials and the
// rules and returns 1, so the laptop's device is never left registered with no credential to retry from.
func logout(strict bool) int {
	return logoutFrom(credsSnapshot(), strict)
}

// logoutFrom is logout of the login in snap, which the caller read: it logs out only that login, and removes the
// file only while it still holds snap (uninstall passes the snapshot it checked).
func logoutFrom(snap credsState, strict bool) int {
	path := credentialsPath()
	if path == "" {
		fmt.Println("Not logged in.")
		return 0
	}
	if !snap.same(credsSnapshot()) {
		fmt.Fprintf(os.Stderr, "paws: the login changed (another paws command logged in or out); kept it. Run `%s logout` again to log it out\n", cliName)
		return 1
	}
	// Best effort: the portal retires this laptop's device, so its history scan and laptop slot stop counting.
	// Offline, or a portal from before this endpoint, logs out locally all the same.
	if c, err := snap.login(path); err == nil && c != nil && c.Token != "" {
		loggedOut := logoutDevice(c.API, c.Token)
		if strict && !loggedOut {
			fmt.Fprintln(os.Stderr, "paws: couldn't disconnect this laptop in the portal; kept your login so you can run this again when the portal answers")
			return 1
		}
		logoutPending(c)
	}
	// Only the login logged out above is removed: a login another paws command saved meanwhile stays.
	var err error
	changed, lerr := withCredentials(snap, func() error {
		if err := clearPortal(); err != nil {
			return fmt.Errorf("removing portal rules: %v", err)
		}
		err = os.Remove(path)
		return nil
	})
	if lerr != nil {
		fmt.Fprintf(os.Stderr, "paws: %v\n", lerr)
		return 1
	}
	if changed {
		fmt.Fprintf(os.Stderr, "paws: the login changed while logging out (another paws command); kept it. Run `%s logout` again to log it out\n", cliName)
		return 1
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		fmt.Println("Not logged in.")
	case err != nil:
		fmt.Fprintf(os.Stderr, "paws: %v\n", err)
		return 1
	default:
		fmt.Println("Logged out.")
	}
	return 0
}

// accountSyncFrom is where sync's cursor stood when this account first logged in on this machine. Sync's cursor
// outlives a logout, so another account's syncs may have uploaded the records before it; from there on, this account
// may have received any record. It is kept per account in sync-from.json, which a logout leaves alone, so logging in
// again with the same account keeps the first point: a later point would treat records this account already received
// as not uploaded, and scan would count those calls twice. (Records another account synced in between are then taken
// as this account's too, so a scan can only undercount them.) The first account noted on a machine starts at the
// beginning, for the same reason. record notes a new point in sync-from.json; login calls it only once its save
// succeeded, so a failed login leaves no point behind for a retry to reuse.
func accountSyncFrom(api, account string) (cur syncCursor, record func()) {
	record = func() {}
	state := syncStatePath()
	cur, err := loadSyncCursor(state)
	if state == "" || err != nil {
		return syncCursor{}, record
	}
	path := filepath.Join(filepath.Dir(state), "sync-from.json")
	first := map[string]syncCursor{}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &first)
	}
	key := strings.TrimSuffix(api, "/") + " " + strings.ToLower(account)
	if seen, ok := first[key]; ok {
		return seen, record
	}
	if len(first) == 0 {
		// No login has been noted here yet: either a new machine (the cursor is at the start anyway) or one
		// upgraded from a paws without this file, whose earlier syncs may have gone to this same account. Take them
		// as this account's, so its calls aren't counted twice.
		cur = syncCursor{}
	}
	first[key] = cur
	return cur, func() { _ = writePrivate(path, first) }
}

// globallyHooked reports whether any harness runs paws in every project: its user hook file registers paws.
func globallyHooked() bool {
	for _, a := range adapters {
		if hasPawsHook(a.HookFile(true, "")) {
			return true
		}
	}
	return false
}
