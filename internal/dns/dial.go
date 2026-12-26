package dns

import (
	"context"
	"net"
)

func dial4(ctx context.Context, _, addr string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
}
