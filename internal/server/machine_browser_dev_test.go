//go:build browserdev

package server

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/identity"
	"github.com/adrianliechti/donkey/internal/packages"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

// A stand-in installation for trying machines in a browser by hand:
//
//	DONKEY_BROWSER_DEV=127.0.0.1:8777 DONKEY_BROWSER_DEV_IP=<this host's address> \
//	DONKEY_BROWSER_DEV_IMAGE=/path/machine.erofs.zst \
//	go test -tags browserdev -run TestBrowserMachineDev -timeout 0 ./internal/server
//
// http://machine.donkey.localhost:8777/ is the machines' address, behind what
// the gateway does to it; http://donkey.localhost:8777/ a page that frames
// it the way the console does. The two are one site, as a console and its
// machines' address are: a browser gives a frame of another site storage
// and a service worker of its own.

type devBrowserMachines struct {
	mu        sync.Mutex
	endpoints runtime.MachineEndpoints
	tokens    map[string]string
}

func (m *devBrowserMachines) Endpoints() runtime.MachineEndpoints { return m.endpoints }
func (m *devBrowserMachines) Admit(_ context.Context, id, token string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens[id] = token
	log.Printf("admit %s until %s", id, until.Format(time.TimeOnly))
	return nil
}
func (m *devBrowserMachines) Renew(_ context.Context, id, token string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.tokens[id]; current != "" && current != token {
		return runtime.ErrMachineSuperseded
	}
	m.tokens[id] = token
	log.Printf("renew %s until %s", id, until.Format(time.TimeOnly))
	return nil
}
func (m *devBrowserMachines) Withdraw(_ context.Context, id, token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tokens[id] == token {
		delete(m.tokens, id)
		log.Printf("withdraw %s", id)
	}
	return nil
}

type devBrowserRuntime struct {
	*spaceTestRuntime
	machines *devBrowserMachines
}

func (r *devBrowserRuntime) BrowserMachines() runtime.BrowserMachines { return r.machines }

// devPolicy has the console's content security policy name the machines'
// address of this stand-in, which is not on https.
type devPolicy struct {
	http.ResponseWriter
	from, to string
	done     bool
}

func (p *devPolicy) WriteHeader(code int) {
	if !p.done {
		p.done = true
		if policy := p.Header().Get("Content-Security-Policy"); policy != "" {
			p.Header().Set("Content-Security-Policy", strings.ReplaceAll(policy, p.from, p.to))
		}
	}
	p.ResponseWriter.WriteHeader(code)
}

func (p *devPolicy) Write(b []byte) (int, error) {
	if !p.done {
		p.WriteHeader(http.StatusOK)
	}
	return p.ResponseWriter.Write(b)
}

func (p *devPolicy) Flush() {
	if f, ok := p.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// devCounted counts what a stand-in endpoint is asked: the requests, the
// bytes it answers with, how many it answers at once. GET /__stats says so
// (?reset=1 starts over).
type devCounted struct {
	next                              http.Handler
	requests, failed, bytes, open, at atomic.Int64
	mu                                sync.Mutex
	most                              int64
}

type devCountedWriter struct {
	http.ResponseWriter
	code  int
	bytes int64
}

func (w *devCountedWriter) WriteHeader(code int) { w.code = code; w.ResponseWriter.WriteHeader(code) }
func (w *devCountedWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}
func (w *devCountedWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *devCounted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/__stats" {
		c.mu.Lock()
		most := c.most
		if r.URL.Query().Get("reset") != "" {
			c.most = 0
		}
		c.mu.Unlock()
		fmt.Fprintf(w, `{"requests":%d,"failed":%d,"bytes":%d,"open":%d,"most":%d}`+"\n",
			c.requests.Load(), c.failed.Load(), c.bytes.Load(), c.open.Load(), most)
		if r.URL.Query().Get("reset") != "" {
			c.requests.Store(0)
			c.failed.Store(0)
			c.bytes.Store(0)
		}
		return
	}
	open := c.open.Add(1)
	c.mu.Lock()
	c.most = max(c.most, open)
	c.mu.Unlock()
	began := time.Now()
	counted := &devCountedWriter{ResponseWriter: w, code: http.StatusOK}
	c.next.ServeHTTP(counted, r)
	c.open.Add(-1)
	c.requests.Add(1)
	c.bytes.Add(counted.bytes)
	if took := time.Since(began); counted.code >= 400 || took > 20*time.Second {
		if counted.code >= 400 {
			c.failed.Add(1)
		}
		log.Printf("packages: %d %s %s — %d bytes in %s", counted.code, r.Method, r.URL.Path, counted.bytes, took.Round(time.Millisecond))
	}
}

const devConsole = `<!doctype html><meta charset="utf-8"><title>console</title>
<style>html,body{height:100%;margin:0;font:13px system-ui}iframe{width:100%;height:80%;border:0;border-top:1px solid #888}pre{margin:4px;max-height:18%;overflow:auto}</style>
<pre id="log"></pre>
<iframe id="machine" allow="clipboard-read; clipboard-write"></iframe>
<script>
const frame = document.getElementById("machine");
const origin = location.protocol + "//machine." + location.host;
let next = 1; const waiting = new Map();
window.states = []; window.machineReady = false;
addEventListener("message", (event) => {
  if (event.origin !== origin || event.source !== frame.contentWindow) return;
  const m = event.data; if (!m || m.donkey !== "machine") return;
  if (m.event === "ready") { window.machineReady = true; return; }
  if (m.event === "state") { window.states.push(m.state); document.getElementById("log").textContent = JSON.stringify(m.state); return; }
  const w = waiting.get(m.id); if (!w) return; waiting.delete(m.id);
  if (m.error) w.reject(Object.assign(new Error(m.error.message), { status: m.error.status })); else w.resolve(m.result);
});
window.machine = (op, args = {}) => new Promise((resolve, reject) => {
  const id = next++; waiting.set(id, { resolve, reject });
  frame.contentWindow.postMessage({ donkey: "machine", id, op, ...args }, origin);
});
frame.src = origin + "/.donkey/vm/";
</script>`

func TestBrowserMachineDev(t *testing.T) {
	listen, ip, image := os.Getenv("DONKEY_BROWSER_DEV"), os.Getenv("DONKEY_BROWSER_DEV_IP"), os.Getenv("DONKEY_BROWSER_DEV_IMAGE")
	if listen == "" || ip == "" || image == "" {
		t.Skip("set DONKEY_BROWSER_DEV, DONKEY_BROWSER_DEV_IP and DONKEY_BROWSER_DEV_IMAGE")
	}
	s, spaces := spaceTestServer()
	machines := &devBrowserMachines{tokens: map[string]string{}}
	s.rt = &devBrowserRuntime{spaceTestRuntime: spaces, machines: machines}
	s.cfg.Domain = "donkey.localhost"
	s.cfg.Machines = config.MachineSettings{
		Kind: config.MachineKindBrowser, Image: image,
		Egress: os.Getenv("DONKEY_BROWSER_DEV_EGRESS"), Memory: os.Getenv("DONKEY_BROWSER_DEV_MEMORY"),
	}
	if err := s.cfg.Machines.Validate(); err != nil {
		t.Fatal(err)
	}
	s.cfg.AIModel = "test-model"
	routes := s.routes()

	// The control plane as a machine reaches it: on this host's own address,
	// which a machine does not take for its loopback.
	serve := func(name string, handler http.Handler) string {
		l, err := net.Listen("tcp", ip+":0")
		if err != nil {
			t.Fatal(err)
		}
		go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.Printf("%s: %s %s (%s)", name, r.Method, r.URL.Path, r.UserAgent())
			handler.ServeHTTP(w, r)
		}))
		return "http://" + l.Addr().String()
	}
	api := serve("api", routes)
	ai := serve("ai", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		machines.mu.Lock()
		known := false
		for _, admitted := range machines.tokens {
			known = known || admitted == token
		}
		machines.mu.Unlock()
		if !known {
			log.Printf("ai: token not admitted")
			http.Error(w, `{"error":"not admitted"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"test-model","object":"model","owned_by":"donkey"}]}`)
	}))
	machines.endpoints = runtime.MachineEndpoints{API: api, AI: ai + "/v1"}
	// DONKEY_BROWSER_DEV_PACKAGES runs the real package mirror, with the
	// upstreams of its environment (npm and PyPI themselves unless named),
	// and counts what machines ask of it.
	if os.Getenv("DONKEY_BROWSER_DEV_PACKAGES") != "" {
		cfg, err := packages.ConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Listen = l.Addr().String()
		l.Close()
		go func() { log.Printf("packages: stopped: %v", packages.Run(context.Background(), cfg)) }()
		backend, _ := url.Parse("http://" + cfg.Listen)
		front, err := net.Listen("tcp", ip+":0")
		if err != nil {
			t.Fatal(err)
		}
		go http.Serve(front, &devCounted{next: httputil.NewSingleHostReverseProxy(backend)})
		machines.endpoints.Packages = "http://" + front.Addr().String()
		log.Printf("packages: %s (the mirror itself on %s)", machines.endpoints.Packages, cfg.Listen)
	}

	token, err := identity.SealToken(testSessionKey, identity.Identity{
		Subject: machineAdmin.Subject, Email: machineAdmin.Email, Name: "Root Admin",
		LoginTime: time.Now().Unix(), Expires: time.Now().Add(12 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	front := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Host, "machine.") {
			// The console itself, signed in; /dev-console is a bare page
			// that frames the machine's page and says what it is told.
			if r.URL.Path == "/dev-console" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				fmt.Fprint(w, devConsole)
				return
			}
			out := r.Clone(r.Context())
			out.Header.Set("X-Access-Token", token)
			if r.URL.Path == "/v1/machine" {
				// The machines' address of this stand-in is not on https.
				rec := httptest.NewRecorder()
				routes.ServeHTTP(rec, out)
				for name, values := range rec.Header() {
					w.Header()[name] = values
				}
				w.Header().Del("Content-Length")
				w.WriteHeader(rec.Code)
				fmt.Fprint(w, strings.ReplaceAll(rec.Body.String(), "https://machine."+s.cfg.Domain, "http://machine."+r.Host))
				return
			}
			routes.ServeHTTP(&devPolicy{ResponseWriter: w, from: "https://machine." + s.cfg.Domain, to: "http://machine." + r.Host}, out)
			return
		}
		// What the gateway does for the machines' address.
		if r.Header.Get("Service-Worker") != "" && r.URL.Path != config.BrowserMachineWorker {
			http.Error(w, "A machine's address takes no service workers.", http.StatusForbidden)
			return
		}
		out := r.Clone(r.Context())
		out.URL.Path = config.BrowserMachineRoute + r.URL.Path
		out.Header.Set("X-Access-Token", token)
		out.Header.Del(config.MachineControlHeader)
		console := "http://" + strings.TrimPrefix(r.Host, "machine.")
		w.Header().Add("Content-Security-Policy", "frame-ancestors 'self' "+console)
		if r.Method == http.MethodPost && r.URL.Path == config.BrowserMachineAssets+"session" {
			// The console of this stand-in is not on https, which is where
			// the machine is told its console is.
			rec := httptest.NewRecorder()
			routes.ServeHTTP(rec, out)
			for name, values := range rec.Header() {
				w.Header()[name] = values
			}
			w.Header().Del("Content-Length")
			w.WriteHeader(rec.Code)
			// DONKEY_BROWSER_DEV_CONSOLE names another console, to see a
			// machine refuse to be shown by this one.
			if said := os.Getenv("DONKEY_BROWSER_DEV_CONSOLE"); said != "" {
				console = said
			}
			fmt.Fprint(w, strings.ReplaceAll(rec.Body.String(), s.cfg.ConsoleOrigin(), console))
			return
		}
		routes.ServeHTTP(w, out)
	})
	at := strings.Replace(listen, "127.0.0.1", "donkey.localhost", 1)
	log.Printf("machines: http://machine.%s/ — console: http://%s/ — api %s — ai %s", at, at, api, ai)
	t.Fatal(http.ListenAndServe(listen, front))
}
