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
	expected, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !expected.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", filepath.Join(root.Name(), name))
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(expected, info) {
		return nil, fmt.Errorf("file changed during open: %s", filepath.Join(root.Name(), name))
	}
	return io.ReadAll(file)
}
