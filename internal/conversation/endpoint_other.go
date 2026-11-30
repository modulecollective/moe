//go:build !linux

package conversation

import (
	"context"
	"net"
)

func listenLocal(path string) (net.Listener, error) { return net.Listen("unix", path) }
func dialLocal(ctx context.Context, path string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "unix", path)
}
