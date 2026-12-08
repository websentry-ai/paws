//go:build unix

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// TryLock takes an exclusive flock on f without waiting; false when another holder has it.
func TryLock(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// OpenFilesRemovable: an open file can be deleted (unix), so uninstall may delete the lock file while it holds it.
const OpenFilesRemovable = true

func Unlock(f *os.File) { unix.Flock(int(f.Fd()), unix.LOCK_UN) }
