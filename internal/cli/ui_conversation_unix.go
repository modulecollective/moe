//go:build linux || darwin

package cli

import (
	"fmt"
	"os"
	"syscall"
)

// The stdout terminal device distinguishes simultaneous UIs while retaining a
// draft across a restart on the same terminal. Root scoping lives in the path.
func uiConversationDevice(out *os.File) string {
	var st syscall.Stat_t
	if err := syscall.Fstat(int(out.Fd()), &st); err != nil {
		return fmt.Sprintf("process-%d", os.Getpid())
	}
	return fmt.Sprintf("tty-%x-%x", st.Dev, st.Rdev)
}
