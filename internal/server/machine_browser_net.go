package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/adrianliechti/donkey/pkg/runtime"
)

// The network of a machine in a browser.
//
// A page cannot open a TCP connection, so the machine has no network device
// at all. What its programs connect to goes, inside the machine, to a proxy
// of its entry point (internal/machine/egress.go), from there as a stream to
// the page that runs the machine, and from the page here: one WebSocket for
// each connection, which this process dials.
//
// The stream begins with a line that names where to: "host:port\n". The
// answer is a line too — "ok\n", or "no <reason>\n" and the end. After that
// the bytes are the connection's. A text message "end" from either side says
// that side has sent everything, the way a TCP connection is closed in one
// direction while the other still has data to deliver.
//
// This is where machines.egress applies, and it has to be read differently
// from a container's: these connections leave from donkey-server's place in
// the network, which is inside the control plane, not from a fenced pod.
//
//   - restricted: the API, the model endpoint and the package mirror, the
//     same three a container machine reaches, and nothing else.
//   - open: those, and the public internet. Not "the network at large": an
//     address that is private, loopback, link-local or otherwise not the
//     internet's is refused, whatever name led to it, because from here it
//     would be the cluster's own services and the host's metadata.

const (
	// browserMachineConnections is how many connections one machine may
	// have open through this process at a time.
	browserMachineConnections = 256
	// browserMachineDialTimeout bounds connecting to where a machine asks.
	browserMachineDialTimeout = 15 * time.Second
	// browserMachinePing keeps a quiet connection from looking dead to
	// whatever stands between the browser and this process.
	browserMachinePing = 30 * time.Second
)

// browserMachineUpgrader takes the WebSocket. Its origin check is gorilla's
// default — the page's origin must be the address the request came in on —
// which is what keeps another site's page, in a browser where the owner is
// signed in, from borrowing the machine's way out.
var browserMachineUpgrader = websocket.Upgrader{
	ReadBufferSize:  32 << 10,
	WriteBufferSize: 32 << 10,
}

// handleBrowserMachineNet: GET /.donkey/vm/net — one connection of the
// caller's machine.
func (s *Server) handleBrowserMachineNet(w http.ResponseWriter, r *http.Request) {
	machines, id, ok := s.browserMachine(w, r)
	if !ok {
		return
	}
	value, _ := s.browserConns.LoadOrStore(id, &atomic.Int64{})
	open := value.(*atomic.Int64)
	if open.Add(1) > browserMachineConnections {
		open.Add(-1)
		writeErr(w, http.StatusTooManyRequests, fmt.Errorf("the machine has too many connections open"))
		return
	}
	defer open.Add(-1)

	ws, err := browserMachineUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return // Upgrade has answered.
	}
	defer ws.Close()
	stream := &browserMachineStream{ws: ws, ended: make(chan struct{})}

	// Where to: the first line.
	ws.SetReadLimit(1 << 20)
	_ = ws.SetReadDeadline(time.Now().Add(browserMachineDialTimeout))
	reader := bufio.NewReaderSize(stream, 32<<10)
	target, err := readTarget(reader)
	if err != nil {
		stream.refuse(err.Error())
		return
	}
	_ = ws.SetReadDeadline(time.Time{})
	policy := browserEgress{endpoints: machines.Endpoints(), open: !s.cfg.Machines.RestrictEgress()}
	ctx, cancel := context.WithTimeout(r.Context(), browserMachineDialTimeout)
	conn, err := policy.dial(ctx, target)
	cancel()
	if err != nil {
		stream.refuse(err.Error())
		return
	}
	defer conn.Close()
	if _, err := stream.Write([]byte("ok\n")); err != nil {
		return
	}

	done := make(chan struct{})
	stop := make(chan struct{})
	go stream.keepAlive(stop)
	defer close(stop)
	// The destination's bytes to the machine.
	go func() {
		defer close(done)
		buf := make([]byte, 32<<10)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				if _, werr := stream.Write(buf[:n]); werr != nil {
					_ = ws.Close()
					return
				}
			}
			if err == nil {
				continue
			}
			if errors.Is(err, io.EOF) && stream.end() == nil {
				// The destination has said everything; the machine may
				// still be sending.
				<-stream.ended
				return
			}
			// The destination is gone, and with it what the machine would
			// still send there.
			_ = ws.Close()
			return
		}
	}()
	// The machine's bytes to the destination.
	_, err = io.Copy(conn, reader)
	if err == nil {
		// The machine has sent everything; what the destination still has to
		// say is delivered.
		if half, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite()
			<-done
			return
		}
	}
	// One side is gone: so is the connection.
	_ = conn.Close()
	_ = ws.Close()
	<-done
}

// readTarget reads the line that names the destination.
func readTarget(reader *bufio.Reader) (string, error) {
	var line []byte
	for len(line) <= 300 {
		b, err := reader.ReadByte()
		if err != nil {
			return "", fmt.Errorf("the connection did not say where to")
		}
		if b == '\n' {
			return strings.TrimSpace(string(line)), nil
		}
		line = append(line, b)
	}
	return "", fmt.Errorf("the connection did not say where to")
}

// browserMachineStream is a machine's connection as a stream of bytes: the
// binary messages of the WebSocket, one after the other. Reading ends when
// the machine says it has sent everything ("end") or the socket closes.
type browserMachineStream struct {
	ws *websocket.Conn
	// Writes come from the copy loop, the keep-alive and the end mark.
	write sync.Mutex
	rest  io.Reader
	// ended is closed once the machine's direction is over, however.
	ended     chan struct{}
	endedOnce sync.Once
}

func (c *browserMachineStream) over() { c.endedOnce.Do(func() { close(c.ended) }) }

func (c *browserMachineStream) Read(p []byte) (int, error) {
	for {
		if c.rest != nil {
			n, err := c.rest.Read(p)
			if n > 0 || err == nil {
				return n, nil
			}
			c.rest = nil
			if err != io.EOF {
				c.over()
				return 0, err
			}
		}
		kind, reader, err := c.ws.NextReader()
		if err != nil {
			c.over()
			return 0, err
		}
		if kind == websocket.TextMessage {
			mark, _ := io.ReadAll(io.LimitReader(reader, 16))
			if string(mark) == "end" {
				c.over()
				return 0, io.EOF
			}
			continue
		}
		c.rest = reader
	}
}

func (c *browserMachineStream) Write(p []byte) (int, error) {
	c.write.Lock()
	defer c.write.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// end says this side has sent everything.
func (c *browserMachineStream) end() error {
	c.write.Lock()
	defer c.write.Unlock()
	return c.ws.WriteMessage(websocket.TextMessage, []byte("end"))
}

// refuse answers a connection that is not made, and why.
func (c *browserMachineStream) refuse(reason string) {
	_, _ = c.Write([]byte("no " + strings.ReplaceAll(reason, "\n", " ") + "\n"))
	c.write.Lock()
	defer c.write.Unlock()
	_ = c.ws.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
}

func (c *browserMachineStream) keepAlive(stop <-chan struct{}) {
	ticker := time.NewTicker(browserMachinePing)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			c.write.Lock()
			err := c.ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			c.write.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// browserEgress decides where a machine in a browser may connect, and
// connects.
type browserEgress struct {
	endpoints runtime.MachineEndpoints
	// open admits the public internet beside the control plane.
	open bool
	// resolve and connect stand in for the network in tests.
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	connect func(ctx context.Context, address string) (net.Conn, error)
}

func (e browserEgress) dial(ctx context.Context, target string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(target)
	if n, perr := strconv.Atoi(port); err != nil || perr != nil || host == "" || n < 1 || n > 65535 {
		return nil, fmt.Errorf("%q is not an address to connect to", target)
	}
	connect := e.connect
	if connect == nil {
		dialer := &net.Dialer{Timeout: browserMachineDialTimeout, KeepAlive: 30 * time.Second}
		connect = func(ctx context.Context, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp", address)
		}
	}
	// The control plane, by the names the machine was given: dialled as
	// named, the way a container machine reaches them.
	for _, endpoint := range []string{e.endpoints.API, e.endpoints.AI, e.endpoints.Packages} {
		if endpointAddress(endpoint) == strings.ToLower(net.JoinHostPort(host, port)) {
			conn, err := connect(ctx, net.JoinHostPort(host, port))
			if err != nil {
				return nil, fmt.Errorf("%s is not answering", target)
			}
			return conn, nil
		}
	}
	if !e.open {
		return nil, fmt.Errorf("this installation's machines reach donkey, its models and its package mirror only (machines.egress), not %s", target)
	}
	resolve := e.resolve
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	var addrs []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{ip}
	} else if addrs, err = resolve(ctx, host); err != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("%s is not a name that resolves", host)
	}
	// The address that was checked is the address that is dialled: a name
	// that answers differently the second time gets nowhere.
	var failed error
	public := false
	for _, addr := range addrs {
		if !publicAddress(addr) {
			continue
		}
		public = true
		conn, err := connect(ctx, net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		failed = err
	}
	if !public {
		return nil, fmt.Errorf("%s is not on the public internet, which is all a machine in a browser reaches beside donkey", host)
	}
	var timeout net.Error
	if errors.As(failed, &timeout) && timeout.Timeout() {
		return nil, fmt.Errorf("%s did not answer in time", target)
	}
	return nil, fmt.Errorf("%s refused the connection", target)
}

// endpointAddress is host:port of one of the control plane's addresses, or
// "" for one the installation does not have.
func endpointAddress(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return strings.ToLower(net.JoinHostPort(u.Hostname(), port))
}

// notPublic are the ranges that are not the internet's, beyond what the
// standard library already tells apart: shared address space (carrier NAT,
// which clusters use too), protocol assignments, documentation and
// benchmarking ranges, and what is reserved.
var notPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

// nat64 is the well-known prefix that carries an IPv4 address in an IPv6 one.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// publicAddress reports whether addr is an address of the public internet.
func publicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	if nat64.Contains(addr) {
		// It is the IPv4 address inside that is reached.
		raw := addr.As16()
		return publicAddress(netip.AddrFrom4([4]byte(raw[12:])))
	}
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() || addr.IsMulticast() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsInterfaceLocalMulticast() {
		return false
	}
	for _, prefix := range notPublic {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}
