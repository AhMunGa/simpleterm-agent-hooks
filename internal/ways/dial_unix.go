//go:build !windows

package ways

import (
	"context"
	"net"
)

func dialGrok(ctx context.Context, socket string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", socket)
}
