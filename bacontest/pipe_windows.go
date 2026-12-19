package bacontest

import (
	"context"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
)

// dialPipe connects to a named pipe given as //./pipe/NAME.
func dialPipe(ctx context.Context, addr string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, strings.ReplaceAll(addr, "/", `\`))
}
