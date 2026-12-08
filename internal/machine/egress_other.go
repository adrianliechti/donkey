//go:build !linux

package machine

import (
	"context"
	"errors"
	"net"
)

// dialHost exists where machines do: on Linux.
func dialHost(context.Context, uint32) (net.Conn, error) {
	return nil, errors.New("a machine in a browser runs Linux")
}
