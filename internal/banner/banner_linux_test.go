//go:build linux

package banner

import (
	"bytes"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

// openPTY opens a pseudo-terminal pair: the slave is the terminal a
// stage writes to, the master reads back what reached it.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pty: %v", err)
	}
	t.Cleanup(func() { master.Close() })
	var lock int32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&lock))); e != 0 {
		t.Fatalf("TIOCSPTLCK: %v", e)
	}
	var n uint32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&n))); e != 0 {
		t.Fatalf("TIOCGPTN: %v", e)
	}
	slave, err = os.OpenFile("/dev/pts/"+strconv.Itoa(int(n)), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	return master, slave
}

// TestStageTitleOnTerminal pins the OSC 2 pane title a terminal receives:
// at entry the same string the agent launch and the Rex status record
// carry while the stage runs, at exit a ✓ in front of the bare run. A
// writer that is not a terminal gets no sequence (the golden tests).
func TestStageTitleOnTerminal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(*os.File)
		want  string
	}{
		{"entry", func(w *os.File) { StageEntry(w, "claude", "sdlc", "design", "moe", "nice-banners") }, "\x1b]2;moe/nice-banners sdlc:design\x07"},
		{"exit", func(w *os.File) { StageExit(w, "design", "moe", "nice-banners") }, "\x1b]2;✓ moe/nice-banners\x07"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			master, slave := openPTY(t)
			tc.write(slave)
			buf := make([]byte, 4096)
			n, err := master.Read(buf)
			if err != nil {
				t.Fatal(err)
			}
			got := string(buf[:n])
			if !strings.HasPrefix(got, tc.want) {
				t.Fatalf("terminal got %q, want prefix %q", got, tc.want)
			}
			if strings.Count(got, "\x1b]2;") != 1 {
				t.Fatalf("want exactly one title sequence: %q", got)
			}
		})
	}
	var buf bytes.Buffer
	StageEntry(&buf, "claude", "sdlc", "design", "moe", "nice-banners")
	StageExit(&buf, "design", "moe", "nice-banners")
	if strings.Contains(buf.String(), "\x1b]") {
		t.Fatalf("non-terminal writer got an OSC sequence: %q", buf.String())
	}
}

func TestSetTitleWithoutColor(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	master, slave := openPTY(t)
	SetTitle(slave, "moe/nice-\x1bbanners sdlc:design")
	if err := slave.Close(); err != nil {
		t.Fatal(err)
	}
	var buf [128]byte
	n, err := master.Read(buf[:])
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(buf[:n]), "\x1b]2;moe/nice-banners sdlc:design\x07"; got != want {
		t.Fatalf("terminal got %q, want %q", got, want)
	}
}
