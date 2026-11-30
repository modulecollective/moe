package conversation

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
)

type directoryListener struct {
	net.Listener
	directory *os.File
}

func (l *directoryListener) Close() error { err := l.Listener.Close(); l.directory.Close(); return err }

// Bind/dial through an open parent directory to keep sun_path short even when
// the bureaucracy root exceeds Linux's 108-byte Unix socket path limit. The
// socket inode still lives at the actual root-scoped .moe path, with no pointer
// file or second runtime namespace to go stale.
func socketAddress(path string) (string, *os.File, error) {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", nil, err
	}
	return fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), filepath.Base(path)), dir, nil
}

func listenLocal(path string) (net.Listener, error) {
	address, dir, err := socketAddress(path)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", address)
	if err != nil {
		dir.Close()
		return nil, err
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	return &directoryListener{Listener: ln, directory: dir}, nil
}

func dialLocal(ctx context.Context, path string) (net.Conn, error) {
	address, dir, err := socketAddress(path)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return (&net.Dialer{}).DialContext(ctx, "unix", address)
}
