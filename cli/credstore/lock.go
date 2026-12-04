package credstore

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

// lockFile takes an exclusive lock on path, shared by every process and every
// open of the file in this process. The OS drops it if the holder dies.
func lockFile(ctx context.Context, path string, timeout time.Duration) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		ok, err := tryLock(f)
		if ok {
			return func() { unlockFile(f); _ = f.Close() }, nil
		}
		if err != nil || !time.Now().Before(deadline) {
			_ = f.Close()
			if err != nil {
				return nil, err
			}
			return nil, ErrLockTimeout
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
