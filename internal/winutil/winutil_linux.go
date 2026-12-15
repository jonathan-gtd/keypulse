//go:build linux

// Package winutil holds process-level helpers.
package winutil

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// ErrAlreadyRunning is returned by SingleInstance when another instance holds the lock.
var ErrAlreadyRunning = errors.New("keypulse is already running")

// LowerPriority runs the process at the lowest CPU priority (nice 19), so
// that it never competes with a game for CPU time.
func LowerPriority() error {
	return unix.Setpriority(unix.PRIO_PROCESS, 0, 19)
}

// SetDPIAware is a no-op on Linux: KWin reports positions in desktop pixels.
func SetDPIAware() error { return nil }

// SingleInstance holds a lock file in the user's runtime directory. The
// kernel drops the lock when the process ends, even if it crashes.
func SingleInstance(name string) (func(), error) {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	name = strings.TrimPrefix(name, `Local\`)
	f, err := os.OpenFile(filepath.Join(dir, name+".lock"), os.O_CREATE|os.O_RDWR|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrAlreadyRunning
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}
