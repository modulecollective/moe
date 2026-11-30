//go:build !linux && !darwin

package cli

import (
	"fmt"
	"os"
)

func uiConversationDevice(out *os.File) string { return fmt.Sprintf("process-%d", os.Getpid()) }
