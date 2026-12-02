//go:build windows

package state

import "os"

// AcquireFileLock is a no-op on Windows; the evaluation target is Linux.
func AcquireFileLock(path string) (*FileLock, error) {
	return &FileLock{}, nil
}

func unlockFile(_ *os.File) error { return nil }
