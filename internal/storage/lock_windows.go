//go:build windows

package storage

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

var procLockFileEx = syscall.NewLazyDLL("kernel32.dll").NewProc("LockFileEx")

// lockFile takes an exclusive lock on f without waiting. Windows drops it when f is closed
// or the process dies. Locked bytes cannot be read by others, so lock one far past the data.
func lockFile(f *os.File) error {
	const (
		failImmediately    = 0x1
		exclusiveLock      = 0x2
		errorLockViolation = syscall.Errno(33)
	)
	ol := syscall.Overlapped{OffsetHigh: 0x7fffffff}
	r, _, err := procLockFileEx.Call(f.Fd(), failImmediately|exclusiveLock, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	if r != 0 {
		return nil
	}
	if errors.Is(err, errorLockViolation) {
		return ErrDatabaseInUse
	}
	return err
}
