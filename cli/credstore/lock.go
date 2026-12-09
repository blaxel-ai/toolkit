package credstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The lock protocol is shared with sdk-go, sdk-typescript and sdk-python, so
// every client excludes every other: an O_EXCL lock file holding
// "<pid> <unix-ms> <random>", stale once its mtime is older than staleLock, and
// released by unlinking it only while it still holds this holder's content.
const (
	defaultLockWait = 10 * time.Second
	staleLock       = 30 * time.Second
	lockPoll        = 50 * time.Millisecond
)

// lockFile creates path exclusively and returns a function that unlinks it if
// no other client has replaced it since. After timeout it returns
// ErrLockTimeout and the caller goes ahead unlocked.
func lockFile(ctx context.Context, path string, timeout time.Duration) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			owner := lockContent()
			_, _ = f.Write(owner)
			_ = f.Close()
			return func() { releaseLock(path, owner) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if info, statErr := os.Stat(path); statErr == nil && time.Since(info.ModTime()) > staleLock {
			_ = os.Remove(path)
			continue
		}
		if !time.Now().Before(deadline) {
			return nil, ErrLockTimeout
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(lockPoll):
		}
	}
}

func lockContent() []byte {
	random := make([]byte, 8)
	_, _ = rand.Read(random)
	return fmt.Appendf(nil, "%d %d %s\n", os.Getpid(), time.Now().UnixMilli(), hex.EncodeToString(random))
}

// releaseLock leaves a lock that another client took after breaking ours as
// stale; removing it would let a third client in beside that holder.
func releaseLock(path string, owner []byte) {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, owner) {
		_ = os.Remove(path)
	}
}

// lock takes the login lock, or goes ahead without it after the wait or when
// the lock file cannot be created: the server's 30s grace window covers that.
func (s *Store) lock(ctx context.Context) (func(), error) {
	timeout := s.LockTimeout
	if timeout <= 0 {
		timeout = defaultLockWait
	}
	unlock, err := lockFile(ctx, s.Path+".lock", timeout)
	if err != nil && ctx.Err() == nil {
		// Timed out, or the lock file cannot be created (read-only home).
		return func() {}, nil
	}
	return unlock, err
}
