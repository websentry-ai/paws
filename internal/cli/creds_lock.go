package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/websentry-ai/paws/internal/filelock"
)

// Login, logout, sync's handover retry and a revoked token's cleanup each read credentials.json, wait on the network
// (or on the person at the terminal), then write it. Run side by side, one could write back a login another just
// replaced. So each takes a snapshot of the file before the wait and writes only under the credentials lock, and only
// if the file still holds that snapshot. Nobody holds the lock across a network call or a question.

// credsLockWait is how long a command waits for another to finish with credentials.json.
var credsLockWait = 5 * time.Second

// lockCredentials takes an exclusive kernel lock on credentials.json.lock (flock on unix, LockFileEx on Windows). The
// kernel drops the lock of a process that dies: no staleness guess, and no takeover that could remove another
// holder's lock. Only removeCredentialsLock deletes the file, and only while holding the lock; a command that was
// waiting on the deleted file sees, once it has the lock, that the path names another file now, and locks that one.
func lockCredentials() (unlock func(), err error) {
	path := credentialsPath()
	if path == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock := path + ".lock"
	start := time.Now()
	for {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		ok, err := filelock.TryLock(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		if ok {
			if lockedPathStill(f, lock) {
				return func() {
					filelock.Unlock(f)
					f.Close()
				}, nil
			}
			filelock.Unlock(f) // the file was deleted while we waited: lock the one the path names now
			f.Close()
			continue
		}
		f.Close()
		if time.Since(start) > credsLockWait {
			return nil, fmt.Errorf("another paws command is changing the login (%s); try again", lock)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lockedPathStill reports whether path still names the file f has open.
func lockedPathStill(f *os.File, path string) bool {
	held, err := f.Stat()
	if err != nil {
		return false
	}
	now, err := os.Stat(path)
	return err == nil && os.SameFile(held, now)
}

// removeCredentialsLock deletes the lock's file (uninstall), holding the lock while it does. Where an open file can't
// be deleted (Windows), the empty file stays.
func removeCredentialsLock() {
	if !filelock.OpenFilesRemovable {
		return
	}
	unlock, err := lockCredentials()
	if err != nil {
		return
	}
	if path := credentialsPath(); path != "" {
		os.Remove(path + ".lock")
	}
	unlock()
}

// credsState is credentials.json as read at one moment: its bytes, that there is none, or that it couldn't be read.
type credsState struct {
	data    []byte
	missing bool
	err     error // a read error other than "not there": the file may hold a login paws can't see
}

// credsSnapshot reads credentials.json now. Only a file that isn't there counts as missing; any other read error is
// kept, so the login is treated as one paws can't read, not as none.
func credsSnapshot() credsState {
	path := credentialsPath()
	if path == "" {
		return credsState{missing: true}
	}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return credsState{missing: true}
	case err != nil:
		return credsState{err: err}
	}
	return credsState{data: data}
}

// same reports whether two reads saw the same file. A read that failed matches only another that failed the same way,
// never a missing file or bytes.
func (s credsState) same(o credsState) bool {
	if s.err != nil || o.err != nil {
		return s.err != nil && o.err != nil && s.err.Error() == o.err.Error()
	}
	return s.missing == o.missing && bytes.Equal(s.data, o.data)
}

// login is the login s holds: nil, nil when there is none; the read error when the file couldn't be read.
func (s credsState) login(path string) (*credentials, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.missing {
		return nil, nil
	}
	return credentialsFrom(path, s.data)
}

// errLoginChanged is a write dropped because the login it belonged to is no longer this laptop's.
var errLoginChanged = errors.New("the login on this laptop changed while this ran (another paws command logged in or out); nothing was written")

// whileLoggedIn runs write (portal rules, portal state, scan state) under the credentials lock, only if
// credentials.json still holds creds' login: its token on its portal. A sync, scan or hook round that started before
// a logout or a switch then drops its writes instead of putting the old login's rules and state back. With creds nil
// (no login involved) it just writes.
func whileLoggedIn(creds *credentials, write func() error) error {
	if creds == nil {
		return write()
	}
	unlock, err := lockCredentials()
	if err != nil {
		return err
	}
	defer unlock()
	cur, _ := credsSnapshot().login(credentialsPath())
	if cur == nil || cur.Token != creds.Token || strings.TrimSuffix(cur.API, "/") != strings.TrimSuffix(creds.API, "/") {
		return errLoginChanged
	}
	return write()
}

// withCredentials runs change under the credentials lock if credentials.json still is what snap saw. changed
// reports that it isn't (another paws command logged in or out since snap), and then change didn't run.
func withCredentials(snap credsState, change func() error) (changed bool, err error) {
	unlock, err := lockCredentials()
	if err != nil {
		return false, err
	}
	defer unlock()
	if !snap.same(credsSnapshot()) {
		return true, nil
	}
	return false, change()
}
