package filelock

import (
	"os"
	"path/filepath"
	"testing"
)

// A second open of the file can't take the lock while the first holds it, and can once it is dropped.
func TestTryLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	open := func() *os.File {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	a, b := open(), open()
	if ok, err := TryLock(a); !ok || err != nil {
		t.Fatalf("TryLock(a) = %v, %v; want the lock", ok, err)
	}
	if ok, err := TryLock(b); ok || err != nil {
		t.Fatalf("TryLock(b) = %v, %v while a holds it; want false, nil", ok, err)
	}
	Unlock(a)
	if ok, err := TryLock(b); !ok || err != nil {
		t.Fatalf("TryLock(b) = %v, %v once a dropped it; want the lock", ok, err)
	}
	Unlock(b)
}
