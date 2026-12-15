//go:build linux

package gittest

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

// WatchIndexFIFO lets a test require a prompt refusal of an index FIFO
// without hanging if Git opens it. The watchdog supplies EOF to a blocked read.
func WatchIndexFIFO(t *testing.T, path string) func() {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		timer := time.NewTimer(6 * time.Second)
		defer timer.Stop()
		select {
		case <-stop:
			done <- nil
			return
		case <-timer.C:
		}
		fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err == nil {
			err = syscall.Close(fd)
		}
		done <- errors.Join(errors.New("index FIFO watchdog had to release the Git read"), err)
	}()
	return func() {
		close(stop)
		if err := <-done; err != nil {
			t.Error(err)
		}
		if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("index FIFO %s was changed: %v, %v", path, info, err)
		}
	}
}
