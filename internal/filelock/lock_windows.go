// Package filelock takes an exclusive advisory lock on an open file.
package filelock

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	lockEx   = kernel32.NewProc("LockFileEx")
	unlockEx = kernel32.NewProc("UnlockFileEx")
)

const (
	failImmediately = 1
	exclusive       = 2
)

// One byte far beyond any content is locked, so reading the file still works.
func region() *syscall.Overlapped { return &syscall.Overlapped{OffsetHigh: 0x7fffffff} }

func lock(f *os.File, flags uintptr) error {
	ov := region()
	if r, _, err := lockEx.Call(f.Fd(), flags, 0, 1, 0, uintptr(unsafe.Pointer(ov))); r == 0 {
		return err
	}
	return nil
}

// Lock waits for the lock.
func Lock(f *os.File) error { return lock(f, exclusive) }

// TryLock fails at once when the lock is held.
func TryLock(f *os.File) error { return lock(f, exclusive|failImmediately) }

// Unlock releases it.
func Unlock(f *os.File) error {
	ov := region()
	if r, _, err := unlockEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(ov))); r == 0 {
		return err
	}
	return nil
}
