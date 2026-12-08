package machine

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// pageRelay stands in for the page that runs the machine and donkey-server
// behind it: each stream names where to on its first line and is answered
// "ok", or "no" and why, before it carries the connection's bytes.
type pageRelay struct {
	listener net.Listener
	mu       sync.Mutex
	asked    []string
	// refuse answers every stream with a refusal.
	refuse string
}

func newPageRelay(t *testing.T) *pageRelay {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := &pageRelay{listener: listener}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go relay.serve(conn)
		}
	}()
	return relay
}

func (p *pageRelay) serve(conn net.Conn) {
	defer conn.Close()
	reader := bufio.NewReader(conn)
	line, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	target := strings.TrimSpace(line)
	p.mu.Lock()
	p.asked = append(p.asked, target)
	refuse := p.refuse
	p.mu.Unlock()
	if refuse != "" {
		_, _ = io.WriteString(conn, "no "+refuse+"\n")
		return
	}
	upstream, err := net.Dial("tcp", target)
	if err != nil {
		_, _ = io.WriteString(conn, "no "+target+" refused the connection\n")
		return
	}
	defer upstream.Close()
	_, _ = io.WriteString(conn, "ok\n")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(upstream, reader)
		_ = upstream.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.Copy(conn, upstream)
	_ = conn.(*net.TCPConn).CloseWrite()
	<-done
}

func (p *pageRelay) targets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.asked...)
}

// egressProxy is the machine's proxy over a relay, and a client that uses it
// the way a program in the machine does: through HTTP_PROXY.
func egressProxy(t *testing.T, relay *pageRelay) (*httptest.Server, *http.Client) {
	t.Helper()
	egress := &Egress{Host: func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", relay.listener.Addr().String())
	}}
	proxy := httptest.NewServer(egress.Handler())
	t.Cleanup(proxy.Close)
	address, _ := url.Parse(proxy.URL)
	client := &http.Client{Transport: &http.Transport{
		Proxy:           http.ProxyURL(address),
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // the test server's certificate
	}}
	t.Cleanup(client.CloseIdleConnections)
	return proxy, client
}

// A machine in a browser has no network. What its programs connect to goes
// through a proxy on its loopback, which hands each connection to the page
// as a stream — plain requests and tunnels alike.
func TestEgressCarriesTheMachinesConnections(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Seen-Host", r.Host)
		_, _ = io.WriteString(w, r.Method+" "+r.URL.Path+" "+string(body))
	})
	plain := httptest.NewServer(handler)
	defer plain.Close()
	secure := httptest.NewTLSServer(handler)
	defer secure.Close()
	relay := newPageRelay(t)
	_, client := egressProxy(t, relay)

	for _, target := range []*httptest.Server{plain, secure} {
		res, err := client.Post(target.URL+"/v1/models", "text/plain", strings.NewReader("hello"))
		if err != nil {
			t.Fatalf("%s: %v", target.URL, err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		address := strings.TrimPrefix(strings.TrimPrefix(target.URL, "https://"), "http://")
		if res.StatusCode != http.StatusOK || string(body) != "POST /v1/models hello" || res.Header.Get("X-Seen-Host") != address {
			t.Errorf("%s: %d %q (host %q)", target.URL, res.StatusCode, body, res.Header.Get("X-Seen-Host"))
		}
	}
	// Each went to the page by name: where to is decided there, not here.
	asked := relay.targets()
	if len(asked) != 2 || asked[0] != plain.Listener.Addr().String() || asked[1] != secure.Listener.Addr().String() {
		t.Errorf("asked for %v", asked)
	}
}

// What donkey-server will not connect to is said in its words, so that
// whoever sits at the machine reads why.
func TestEgressSaysWhyAConnectionWasRefused(t *testing.T) {
	relay := newPageRelay(t)
	relay.refuse = "this installation's machines reach donkey only (machines.egress), not example.org:80"
	proxy, client := egressProxy(t, relay)

	res, err := client.Get("http://example.org/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "machines.egress") {
		t.Errorf("plain: %d %q", res.StatusCode, body)
	}
	// A tunnel that is refused is refused before it is one.
	conn, err := net.Dial("tcp", proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "CONNECT example.org:443 HTTP/1.1\r\nHost: example.org:443\r\n\r\n")
	answer, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(answer.Body)
	if answer.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "machines.egress") {
		t.Errorf("tunnel: %d %q", answer.StatusCode, body)
	}
	// Not a proxy request at all.
	direct, err := http.Get(proxy.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	direct.Body.Close()
	if direct.StatusCode != http.StatusBadRequest {
		t.Errorf("a request to the proxy itself: %d", direct.StatusCode)
	}
}

func TestEgressWithoutAPage(t *testing.T) {
	egress := &Egress{Host: func(context.Context) (net.Conn, error) { return nil, io.ErrClosedPipe }}
	if conn, err := egress.Dial(context.Background(), "example.org:443"); err == nil {
		conn.Close()
		t.Fatal("connected without a page")
	}
	for _, address := range []string{"example.org", "example.org:443\nother:1", ""} {
		if conn, err := egress.Dial(context.Background(), address); err == nil {
			conn.Close()
			t.Errorf("%q was taken for an address", address)
		}
	}
}

// Programs find the proxy through the environment, in both spellings, and
// keep talking to the machine's own loopback directly.
func TestEgressEnv(t *testing.T) {
	env := egressEnv("127.0.0.1:3128")
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if env[name] != "http://127.0.0.1:3128" {
			t.Errorf("%s = %q", name, env[name])
		}
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if !strings.Contains(env[name], "localhost") || !strings.Contains(env[name], "127.0.0.1") {
			t.Errorf("%s = %q", name, env[name])
		}
	}
}

// A machine in a browser is handed its environment as a file.
func TestLoadEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "machine.json")
	if err := os.WriteFile(path, []byte(`{"DONKEY_TEST_LOADED":"yes","":"nameless","BAD=NAME":"x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DONKEY_TEST_LOADED", "")
	if err := LoadEnv(path); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DONKEY_TEST_LOADED") != "yes" {
		t.Error("the environment was not set")
	}
	if _, ok := os.LookupEnv("BAD=NAME"); ok {
		t.Error("a name that is none was set")
	}
	if err := os.WriteFile(path, []byte(`["not", "an", "object"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := LoadEnv(path); err == nil {
		t.Error("a list was taken for an environment")
	}
	if err := LoadEnv(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Error("a missing file was taken for an environment")
	}
}
