package atomicfile

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// ReadRegularAt opens the repository once for a confined single-file read.
func ReadRegularAt(root, name string) ([]byte, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return ReadRegular(dir, name)
}

// ReadRegular reads an ordinary file under root without following a symlink
// at the leaf or blocking if the path is replaced with a FIFO.
func ReadRegular(root *os.Root, name string) ([]byte, error) {
	body, _, err := ReadRegularWithMode(root, name)
	return body, err
}

// ReadRegularWithMode returns the permission bits of the same file read.
func ReadRegularWithMode(root *os.Root, name string) ([]byte, os.FileMode, error) {
	body, info, err := ReadRegularWithInfo(root, name)
	if info == nil {
		return body, 0, err
	}
	return body, info.Mode().Perm(), err
}

// ReadRegularWithInfo returns the info of the opened descriptor the bytes
// came from, so a caller's modification time cannot describe another file.
func ReadRegularWithInfo(root *os.Root, name string) ([]byte, os.FileInfo, error) {
	expected, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !expected.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("not a regular file: %s", filepath.Join(root.Name(), name))
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(expected, info) {
		return nil, nil, fmt.Errorf("file changed during open: %s", filepath.Join(root.Name(), name))
	}
	body, err := io.ReadAll(file)
	return body, info, err
}
