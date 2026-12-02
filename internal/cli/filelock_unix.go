//go:build unix

package cli

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// tryLockFile takes an exclusive flock on f without waiting; false when another holder has it.
func tryLockFile(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// openFilesRemovable: an open file can be deleted (unix), so uninstall may delete the lock file while it holds it.
const openFilesRemovable = true

func unlockFile(f *os.File) { unix.Flock(int(f.Fd()), unix.LOCK_UN) }
