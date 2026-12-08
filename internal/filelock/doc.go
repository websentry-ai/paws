// Package filelock takes and drops the kernel's exclusive lock on an open file: flock on unix, LockFileEx on
// Windows. The kernel drops the lock of a process that dies, so a lock never goes stale.
package filelock
