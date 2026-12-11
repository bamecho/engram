package archive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/bamecho/engram/internal/domain"
)

const lockRetryInterval = 10 * time.Millisecond

// archiveLock serializes write operations across goroutines (sem) and OS
// processes or distinct Store handles on the same DB path (flock).
type archiveLock struct {
	path    string
	timeout time.Duration
	sem     chan struct{}
	file    *os.File
}

func newArchiveLock(lockPath string, timeout time.Duration) (*archiveLock, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open archive lock file %s: %w", lockPath, err)
	}
	return &archiveLock{
		path:    lockPath,
		timeout: timeout,
		sem:     make(chan struct{}, 1),
		file:    f,
	}, nil
}

func (l *archiveLock) close() error {
	if l == nil || l.file == nil {
		return nil
	}
	return l.file.Close()
}

func (l *archiveLock) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var deadline time.Time
	if l.timeout > 0 {
		deadline = time.Now().Add(l.timeout)
	}

	select {
	case l.sem <- struct{}{}:
	default:
		if l.timeout <= 0 {
			return nil, domain.ErrArchiveWriteLockBusy
		}
		timer := time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		select {
		case l.sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, domain.ErrArchiveWriteLockBusy
		}
	}

	fd := int(l.file.Fd())
	for {
		err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(fd, syscall.LOCK_UN)
				<-l.sem
			}, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			if l.timeout <= 0 {
				<-l.sem
				return nil, domain.ErrArchiveWriteLockBusy
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				<-l.sem
				return nil, domain.ErrArchiveWriteLockBusy
			}
			wait := lockRetryInterval
			if remaining < wait {
				wait = remaining
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				<-l.sem
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		<-l.sem
		return nil, fmt.Errorf("acquire archive write lock %s: %w", l.path, err)
	}
}
