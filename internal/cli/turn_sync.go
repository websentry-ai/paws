package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/websentry-ai/paws/internal/gate"
)

const (
	// defaultSyncInterval is how often a hook round uploads records (PAWS_SYNC_INTERVAL).
	defaultSyncInterval = 5 * time.Minute
	// defaultCheckInterval is how often, between uploads, a hook round asks the portal whether the
	// config changed (PAWS_CHECK_INTERVAL): one small GET, so a skill turned on in the browser lands
	// with the next prompt sent to Claude.
	defaultCheckInterval = 30 * time.Second
	// sessionStartFloor spaces out the syncs new sessions start, so several sessions opened
	// together (or a run of /clear) make one round, not one each.
	sessionStartFloor = time.Minute
	stopHookTimeout   = 5 * time.Second // per portal request in a hook round
)

// stopHookDeadline bounds a hook's portal round, skill downloads included. Tests shorten it.
var stopHookDeadline = 12 * time.Second

// syncInHook is the portal step of the async UserPromptSubmit hook and of the Stop hook's detached round (see
// syncAfterTurn): an upload at most every PAWS_SYNC_INTERVAL, and a config check at most every PAWS_CHECK_INTERVAL in
// between. paws keeps no process running between hooks, so a laptop where nobody is prompting Claude sends nothing.
func syncInHook(cwd string) {
	syncRound(cwd, syncInterval())
}

// syncAfterTurn starts the Stop hook's portal round as `paws sync --background-turn`, without waiting for it. Only when
// logged in and a round is due, so most Stops pay two small file reads and no process.
func syncAfterTurn(cwd string) {
	if creds, err := loadCredentials(); err != nil || creds == nil {
		return
	}
	if !roundDue(loadPortalState(), syncInterval(), time.Now().UTC()) {
		return
	}
	spawnTurnSync(cwd)
}

// roundDue reports whether a round with upload interval every has anything to do at now: an upload, or a config check.
func roundDue(st portalState, every time.Duration, now time.Time) bool {
	return now.Sub(st.LastUpload) >= every || now.Sub(st.LastCheck) >= checkInterval()
}

// syncRound is one best-effort portal round when logged in. Once `every` has passed since the last
// upload, one POST /sync uploads new records (none is fine: it still reports the inventory) and returns
// the portal's config hash. Otherwise, once the check interval has passed since the last check, GET
// /config/hash asks for the hash alone. Either way the config itself is fetched only when that hash
// changed. Errors are dropped and nothing is printed, since a hook's stdout carries its decision. A 401
// logs this machine out (forgetIfRevoked).
func syncRound(cwd string, every time.Duration) {
	recoverPortalAside()
	creds, err := loadCredentials()
	if err != nil || creds == nil {
		return
	}
	unlock, ok := lockSyncRound()
	if !ok {
		return // another process is in a round right now
	}
	defer unlock()
	st := loadPortalState()
	now := time.Now().UTC()
	if !roundDue(st, every, now) {
		return
	}
	upload := now.Sub(st.LastUpload) >= every
	st.LastCheck = now
	if upload {
		st.LastUpload = now
	}
	// Claim the slot before the network, so a parallel session's round skips it; every state write here goes in only
	// while creds is still the laptop's login (see whileLoggedIn).
	if whileLoggedIn(creds, func() error { return savePortalState(st) }) != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), stopHookDeadline)
	defer cancel()
	oldClient, oldCtx := portalClient, portalCtx
	portalClient, portalCtx = &http.Client{Timeout: stopHookTimeout}, ctx
	defer func() { portalClient, portalCtx = oldClient, oldCtx }()

	known := "" // pullConfig asks GET /config/hash
	if upload {
		recs, _ := pendingRecords()
		up, err := uploadRecords(creds, st.AppliedHash, cwd, recs, true)
		if forgetIfRevoked(creds, err) || err != nil {
			return
		}
		known = up.configHash
	}
	res, err := pullConfig(creds, &st, known, cwd)
	if forgetIfRevoked(creds, err) {
		return
	}
	whileLoggedIn(creds, func() error { return savePortalState(st) }) // the agents pullConfig noted, even when nothing changed
	if res == nil {
		return
	}
	if res.Hash == st.AppliedHash {
		reportApplied(creds, st.AppliedHash, cwd)
	}
}

// syncLockStale is the age past which a round's lock is taken to be left by a round that died: a live
// round ends within stopHookDeadline.
const syncLockStale = time.Minute

// lockHeartbeat is how often the round lock's holder touches it, well inside syncLockStale. Tests shorten it.
var lockHeartbeat = 15 * time.Second

// syncRoundLock is the background-round lock's path, $PAWS_HOME/sync-round.lock. Not in portal/: everything there is
// the login's, written under the credentials lock, so login can swap the folder whole (see setPortalAside).
func syncRoundLock() string {
	dir := gate.UserDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "sync-round.lock")
}

// lockSyncRound takes the background-round lock (syncRoundLock), or reports false while
// another process holds it. Without it, rounds in parallel processes (two sessions starting together, a
// prompt hook beside a session start) could both pass the interval check before either saved its claim,
// and upload the same records twice.
func lockSyncRound() (unlock func(), ok bool) {
	path := syncRoundLock()
	if path == "" || os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return nil, false
	}
	for try := 0; try < 2; try++ {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600); err == nil {
			// The lock names its holder, and the holder touches it while it runs: a long sync (a big backlog on a slow
			// link) is never taken for a dead round, and its unlock never removes a lock another process took.
			token := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
			f.WriteString(token)
			f.Close()
			owns := func() bool { b, err := os.ReadFile(path); return err == nil && string(b) == token }
			stop, stopped, every := make(chan struct{}), make(chan struct{}), lockHeartbeat
			go func() {
				defer close(stopped)
				t := time.NewTicker(every)
				defer t.Stop()
				for {
					select {
					case <-stop:
						return
					case <-t.C:
						if owns() {
							now := time.Now()
							os.Chtimes(path, now, now)
						}
					}
				}
			}()
			return func() {
				close(stop)
				<-stopped
				if owns() {
					os.Remove(path)
				}
			}, true
		}
		if fi, err := os.Stat(path); err != nil || time.Since(fi.ModTime()) < syncLockStale && ownerAlive(path) {
			return nil, false
		}
		os.Remove(path) // stale: its round died without unlocking (a Ctrl-C'd sync, say)
	}
	return nil, false
}

// ownerAlive reports whether the process named in a round lock still runs. Unknown (no pid in the lock, or Windows,
// where paws can't probe a process this way) counts as alive: then only the lock's age frees it.
func ownerAlive(path string) bool {
	b, err := os.ReadFile(path)
	if err != nil || runtime.GOOS == "windows" {
		return true
	}
	pid, err := strconv.Atoi(strings.SplitN(string(b), "-", 2)[0])
	if err != nil || pid <= 0 {
		return true
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	err = p.Signal(syscall.Signal(0))
	return err == nil || errors.Is(err, syscall.EPERM)
}

// syncWait bounds how long `paws sync` (and login's first sync) waits for a hook round in progress: longer than a
// round's own deadline (stopHookDeadline). Tests shorten it.
var syncWait = stopHookDeadline + 3*time.Second

// waitSyncRound takes the round lock, waiting up to syncWait for a round that holds it to finish.
func waitSyncRound() (unlock func(), ok bool) {
	deadline := time.Now().Add(syncWait)
	for {
		if unlock, ok := lockSyncRound(); ok {
			return unlock, true
		}
		if time.Now().After(deadline) {
			return nil, false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// syncInterval is PAWS_SYNC_INTERVAL (a Go duration), else the default.
func syncInterval() time.Duration {
	return envDuration("PAWS_SYNC_INTERVAL", defaultSyncInterval)
}

// checkInterval is PAWS_CHECK_INTERVAL (a Go duration), else the default.
func checkInterval() time.Duration {
	return envDuration("PAWS_CHECK_INTERVAL", defaultCheckInterval)
}

func envDuration(name string, fallback time.Duration) time.Duration {
	d, err := time.ParseDuration(os.Getenv(name))
	if err != nil || d < 0 {
		return fallback
	}
	return d
}

// spawnSessionSync starts `paws sync --background`, and spawnTurnSync `paws sync --background-turn`, and neither waits
// for it. The SessionStart and Stop hooks are synchronous and the gate stays offline, so the network work runs in that
// separate process. Tests replace them.
var (
	spawnSessionSync = func(cwd string) { spawnSync(cwd, "--background") }
	spawnTurnSync    = func(cwd string) { spawnSync(cwd, "--background-turn") }
)

func spawnSync(cwd, flag string) {
	self, err := os.Executable()
	if err != nil {
		return
	}
	cmd := exec.Command(self, "sync", flag) // nil stdio is the null device: the hook's pipes close when the gate exits
	cmd.Dir = cwd
	if cmd.Start() == nil {
		cmd.Process.Release()
	}
}

// syncAtSessionStart pulls portal changes when a session starts, before the first prompt.
// Tool rules are read on every tool call, so they apply in this session as soon as the round lands.
// A session-start rule's context went out before the round, so a new one applies from the next
// session; waiting here would put the network in front of every session start. It spawns only when
// logged in and the last round is older than sessionStartFloor, so the gate pays two small file reads.
func syncAtSessionStart(cwd, source string) {
	if source == "compact" { // the same session carrying on, not a new one
		return
	}
	if creds, err := loadCredentials(); err != nil || creds == nil {
		return
	}
	if time.Since(loadPortalState().LastUpload) < sessionStartFloor {
		return
	}
	spawnSessionSync(cwd)
}
