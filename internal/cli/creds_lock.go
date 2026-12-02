package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Login, logout, sync's handover retry and a revoked token's cleanup each read credentials.json, wait on the network
// (or on the person at the terminal), then write it. Run side by side, one could write back a login another just
// replaced. So each takes a snapshot of the file before the wait and writes only under the credentials lock, and only
// if the file still holds that snapshot. Nobody holds the lock across a network call or a question.

// credsLockWait is how long a command waits for another to finish with credentials.json.
var credsLockWait = 5 * time.Second

// lockCredentials takes an exclusive kernel lock on credentials.json.lock (flock on unix, LockFileEx on Windows). The
// file is never removed, so two processes always lock the same file, and the kernel drops the lock of a process that
// dies: no staleness guess, and no takeover that could remove another holder's lock.
func lockCredentials() (unlock func(), err error) {
	path := credentialsPath()
	if path == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock := path + ".lock"
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for start := time.Now(); ; {
		ok, err := tryLockFile(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		if ok {
			return func() {
				unlockFile(f)
				f.Close()
			}, nil
		}
		if time.Since(start) > credsLockWait {
			f.Close()
			return nil, fmt.Errorf("another paws command is changing the login (%s); try again", lock)
		}
		time.Sleep(50 * time.Millisecond)
	}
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
