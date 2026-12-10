//go:build unix

package hub

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lock takes an exclusive lock on path, so a second cah process can't fail the runs of the first.
func lock(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return fmt.Errorf("another cah process uses %s, start runs from its pages or its MCP endpoint", path)
		}
		return err
	}
	// the descriptor stays open until the process exits, and the lock with it
	return nil
}
