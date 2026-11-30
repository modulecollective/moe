//go:build !unix

package conversation

// Live conversation IPC is unavailable on these platforms. Context cancellation
// still interrupts a direct worker invocation's native command.
func retireWorkerGroup() {}
