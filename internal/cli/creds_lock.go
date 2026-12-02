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

// credsLockStale is when a credentials lock is taken over: its holder only reads and writes local files, so a lock
// this old is from a process that died.
const credsLockStale = 10 * time.Second

// credsLockWait is how long a command waits for another to finish with credentials.json.
var credsLockWait = 5 * time.Second

// lockCredentials takes credentials.json.lock by creating it (O_CREATE|O_EXCL: portable, no flock on Windows).
func lockCredentials() (unlock func(), err error) {
	path := credentialsPath()
	if path == "" {
		return func() {}, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock := path + ".lock"
	for start := time.Now(); ; {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(lock) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if st, serr := os.Stat(lock); serr == nil && time.Since(st.ModTime()) > credsLockStale {
			os.Remove(lock)
			continue
		}
		if time.Since(start) > credsLockWait {
			return nil, fmt.Errorf("another paws command is changing the login (%s); try again", lock)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// credsSnapshot is credentials.json's bytes now; nil when there is none (or it can't be read).
func credsSnapshot() []byte {
	path := credentialsPath()
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

// withCredentials runs change under the credentials lock if credentials.json still holds exactly snap. changed
// reports that it didn't (another paws command logged in or out since snap), and then change didn't run.
func withCredentials(snap []byte, change func() error) (changed bool, err error) {
	unlock, err := lockCredentials()
	if err != nil {
		return false, err
	}
	defer unlock()
	if !bytes.Equal(credsSnapshot(), snap) {
		return true, nil
	}
	return false, change()
}
