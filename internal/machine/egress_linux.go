//go:build linux

package machine

import (
	"context"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// dialHost opens a stream to a port of the host a virtual machine runs on
// (AF_VSOCK). For a machine in a browser the host is the page.
func dialHost(ctx context.Context, port uint32) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("this machine has no way to its host: %w", err)
	}
	// Connecting is answered at once — taken or refused — by a host that is
	// one function call away, so it is not worth making it interruptible.
	if err := unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: port}); err != nil {
		unix.Close(fd)
		return nil, err
	}
	// Non-blocking from here on, so that the runtime waits for it the way it
	// waits for any connection, deadlines included.
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return &hostConn{file: os.NewFile(uintptr(fd), "vsock"), port: port}, nil
}

// hostConn is a stream to the host as a connection.
type hostConn struct {
	file *os.File
	port uint32
}

type hostAddr string

func (hostAddr) Network() string  { return "vsock" }
func (a hostAddr) String() string { return string(a) }

func (c *hostConn) Read(p []byte) (int, error)  { return c.file.Read(p) }
func (c *hostConn) Write(p []byte) (int, error) { return c.file.Write(p) }
func (c *hostConn) Close() error                { return c.file.Close() }
func (c *hostConn) LocalAddr() net.Addr         { return hostAddr("machine") }
func (c *hostConn) RemoteAddr() net.Addr        { return hostAddr(fmt.Sprintf("host:%d", c.port)) }

func (c *hostConn) SetDeadline(t time.Time) error      { return c.file.SetDeadline(t) }
func (c *hostConn) SetReadDeadline(t time.Time) error  { return c.file.SetReadDeadline(t) }
func (c *hostConn) SetWriteDeadline(t time.Time) error { return c.file.SetWriteDeadline(t) }

// CloseWrite says everything has been sent, and keeps reading.
func (c *hostConn) CloseWrite() error {
	raw, err := c.file.SyscallConn()
	if err != nil {
		return err
	}
	var failed error
	if err := raw.Control(func(fd uintptr) { failed = unix.Shutdown(int(fd), unix.SHUT_WR) }); err != nil {
		return err
	}
	return failed
}
