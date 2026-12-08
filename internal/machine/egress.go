package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/adrianliechti/donkey/internal/config"
)

// A machine that runs in its owner's browser (machines.kind: browser) has no
// network: a page cannot give it one. What it has is a way to open a stream
// to the page that runs it, and the page a way to donkey-server, which dials
// (internal/server/machine_browser_net.go). Egress is this end of that: a
// forward proxy on the machine's loopback that turns each connection a
// program asks it for into such a stream.
//
// Programs find it the usual way, through HTTP_PROXY and HTTPS_PROXY, which
// the door sets for everything it starts — the agent, and with it every
// terminal and command. That covers what a development machine does all day:
// git over https, curl, package managers, the donkey CLI, the model. What
// does not ask a proxy does not get out: ssh, a database across the network,
// anything that opens a socket of its own.

// egressListen is where the proxy answers, inside the machine only.
const egressListen = "127.0.0.1:3128"

// egressDialTimeout bounds getting a connection through: the stream to the
// page, the page's to donkey-server, and the dial from there.
const egressDialTimeout = 30 * time.Second

// Egress is the machine's way out.
type Egress struct {
	// Host opens a stream to the page that runs the machine.
	Host func(ctx context.Context) (net.Conn, error)

	once    sync.Once
	forward *httputil.ReverseProxy
}

// errEgressRefused is a connection donkey-server would not make, in its own
// words.
type errEgressRefused struct{ reason string }

func (e *errEgressRefused) Error() string { return e.reason }

// Dial connects to address (host:port) through the page. The stream begins
// with the address on a line of its own, and the answer is a line too: "ok",
// or "no" and why.
func (e *Egress) Dial(ctx context.Context, address string) (net.Conn, error) {
	if _, _, err := net.SplitHostPort(address); err != nil || strings.ContainsAny(address, "\r\n") {
		return nil, fmt.Errorf("%q is not an address to connect to", address)
	}
	conn, err := e.Host(ctx)
	if err != nil {
		return nil, fmt.Errorf("the page that runs this machine is not taking its connections: %w", err)
	}
	deadline := time.Now().Add(egressDialTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = conn.SetDeadline(deadline)
	if _, err := io.WriteString(conn, address+"\n"); err != nil {
		conn.Close()
		return nil, err
	}
	// One byte at a time: what follows the line is the connection's.
	var line []byte
	for one := make([]byte, 1); ; {
		if _, err := io.ReadFull(conn, one); err != nil {
			conn.Close()
			return nil, fmt.Errorf("no answer for %s: %w", address, err)
		}
		if one[0] == '\n' {
			break
		}
		if line = append(line, one[0]); len(line) > 1024 {
			conn.Close()
			return nil, fmt.Errorf("no answer for %s", address)
		}
	}
	_ = conn.SetDeadline(time.Time{})
	if answer := strings.TrimSpace(string(line)); answer != "ok" {
		conn.Close()
		reason, _ := strings.CutPrefix(answer, "no ")
		return nil, &errEgressRefused{reason: reason}
	}
	return conn, nil
}

// Handler is the forward proxy: CONNECT for everything that brings its own
// encryption, and plain requests with an absolute address for http.
func (e *Egress) Handler() http.Handler {
	e.once.Do(func() {
		e.forward = &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL = pr.In.URL
				pr.Out.Host = pr.In.Host
			},
			Transport: &http.Transport{
				Proxy: nil,
				DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
					return e.Dial(ctx, address)
				},
				MaxIdleConnsPerHost:   4,
				IdleConnTimeout:       60 * time.Second,
				ResponseHeaderTimeout: 0, // a model thinks for as long as it does
			},
			// A model's answer arrives a token at a time.
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				egressError(w, r.URL.Host, err)
			},
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodConnect:
			e.tunnel(w, r)
		case r.URL.IsAbs() && r.URL.Scheme == "http" && r.URL.Host != "":
			e.forward.ServeHTTP(w, r)
		default:
			http.Error(w, "This is the machine's proxy: it takes CONNECT, and requests for http:// addresses.", http.StatusBadRequest)
		}
	})
}

func egressError(w http.ResponseWriter, target string, err error) {
	var refused *errEgressRefused
	if errors.As(err, &refused) {
		// Said by donkey-server, about this installation's settings or about
		// the destination: the one message worth reading.
		http.Error(w, refused.reason, http.StatusForbidden)
		return
	}
	http.Error(w, fmt.Sprintf("%s could not be reached: %v", target, err), http.StatusBadGateway)
}

func (e *Egress) tunnel(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), egressDialTimeout)
	upstream, err := e.Dial(ctx, r.Host)
	cancel()
	if err != nil {
		egressError(w, r.Host, err)
		return
	}
	defer upstream.Close()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "this connection cannot become a tunnel", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// What the client sent right behind its request is already read.
		_, _ = io.Copy(upstream, buffered)
		closeWrite(upstream)
	}()
	_, _ = io.Copy(client, upstream)
	closeWrite(client)
	<-done
}

// closeWrite ends one direction of a connection and leaves the other open,
// where the connection can; otherwise it closes it.
func closeWrite(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()
		return
	}
	_ = conn.Close()
}

// egressEnv is what makes the machine's programs use the proxy. Both
// spellings: curl reads the lower-case http_proxy only, Go either, others
// the upper-case ones. Node asks to be told to look at all.
func egressEnv(address string) map[string]string {
	proxy := "http://" + address
	local := "localhost,127.0.0.1,::1"
	return map[string]string{
		"HTTP_PROXY": proxy, "HTTPS_PROXY": proxy, "ALL_PROXY": proxy, "NO_PROXY": local,
		"http_proxy": proxy, "https_proxy": proxy, "all_proxy": proxy, "no_proxy": local,
		"NODE_USE_ENV_PROXY": "1",
	}
}

// startEgress starts the proxy and points this process, and everything it
// starts, at it.
func startEgress(opts Options) (*http.Server, error) {
	egress := &Egress{Host: func(ctx context.Context) (net.Conn, error) {
		return dialHost(ctx, config.BrowserMachineNetPort)
	}}
	listener, err := net.Listen("tcp", egressListen)
	if err != nil {
		return nil, fmt.Errorf("the machine's proxy cannot listen: %w", err)
	}
	srv := &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           egress.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = srv.Serve(listener) }()
	for name, value := range egressEnv(srv.Addr) {
		if err := os.Setenv(name, value); err != nil {
			srv.Close()
			return nil, err
		}
	}
	fmt.Fprintf(opts.Log, "donkey machine: this machine runs in a browser — its connections leave through %s\n", srv.Addr)
	return srv, nil
}

// LoadEnv sets this process's environment from a JSON file of names and
// values: how a machine in a browser is handed what a container machine
// finds in its environment already.
func LoadEnv(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("the machine's environment could not be read: %w", err)
	}
	var env map[string]string
	if err := json.Unmarshal(data, &env); err != nil {
		return fmt.Errorf("the machine's environment (%s) is not a JSON object of names and values: %w", path, err)
	}
	for name, value := range env {
		if name == "" || strings.ContainsAny(name, "=\x00") || strings.ContainsRune(value, 0) {
			continue
		}
		if err := os.Setenv(name, value); err != nil {
			return err
		}
	}
	return nil
}
