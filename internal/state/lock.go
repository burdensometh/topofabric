package state

import "os"

// FileLock is an advisory exclusive lock held on a file inside the state
// directory. The kernel releases the lock automatically when the holding
// process exits (including on crash or SIGKILL), so a crashed process can
// never leave a stale lock behind.
type FileLock struct {
	f *os.File
}

// Release unlocks and closes the lock file. It is safe to call twice.
func (l *FileLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := unlockFile(l.f)
	closeErr := l.f.Close()
	l.f = nil
	if err != nil {
		return err
	}
	return closeErr
}
