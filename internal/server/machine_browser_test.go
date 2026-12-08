package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/identity"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

// fakeBrowserMachines is a runtime's half of machines in browsers: where
// the control plane answers, and which model token counts for each machine.
type fakeBrowserMachines struct {
	mu        sync.Mutex
	endpoints runtime.MachineEndpoints
	tokens    map[string]string
	until     map[string]time.Time
}

func (m *fakeBrowserMachines) Endpoints() runtime.MachineEndpoints { return m.endpoints }

func (m *fakeBrowserMachines) Admit(_ context.Context, id, token string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tokens[id], m.until[id] = token, until
	return nil
}

func (m *fakeBrowserMachines) Renew(_ context.Context, id, token string, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if current := m.tokens[id]; current != "" && current != token && time.Now().Before(m.until[id]) {
		return runtime.ErrMachineSuperseded
	}
	m.tokens[id], m.until[id] = token, until
	return nil
}

func (m *fakeBrowserMachines) Withdraw(_ context.Context, id, token string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tokens[id] == token {
		delete(m.tokens, id)
	}
	return nil
}

func (m *fakeBrowserMachines) token(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tokens[id]
}

type browserTestRuntime struct {
	*spaceTestRuntime
	machines *fakeBrowserMachines
}

func (r *browserTestRuntime) BrowserMachines() runtime.BrowserMachines { return r.machines }

const browserTestHost = "machine.example.com"

// browserTestServer is a control plane whose machines run in browsers, over
// the spaces of spaceTestServer, with image as the disk image's content.
func browserTestServer(t *testing.T, image []byte) (*Server, *fakeBrowserMachines) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "machine.erofs")
	if err := os.WriteFile(path, image, 0o644); err != nil {
		t.Fatal(err)
	}
	s, spaces := spaceTestServer()
	machines := &fakeBrowserMachines{
		tokens: map[string]string{}, until: map[string]time.Time{},
		endpoints: runtime.MachineEndpoints{API: "http://donkey-server:8088", AI: "http://donkey-ai:8089/v1"},
	}
	s.rt = &browserTestRuntime{spaceTestRuntime: spaces, machines: machines}
	s.cfg.Domain = "example.com"
	s.cfg.Machines = config.MachineSettings{Kind: config.MachineKindBrowser, Image: path}
	if err := s.cfg.Machines.Validate(); err != nil {
		t.Fatal(err)
	}
	s.cfg.AIModel = "test-model"
	ready := browserVMReady
	browserVMReady = func() bool { return true }
	t.Cleanup(func() { browserVMReady = ready })
	return s, machines
}

// browserRequest is a request to the machines' address as the gateway hands
// it on: under the server's prefix, for one signed-in person.
func browserRequest(t *testing.T, id identity.Identity, method, path string, body []byte) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, "https://"+browserTestHost+config.BrowserMachineRoute+path, bytes.NewReader(body))
	if id.Subject != "" {
		if id.Expires == 0 {
			id.Expires = time.Now().Add(12 * time.Hour).Unix()
		}
		token, err := identity.SealToken(testSessionKey, id)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

func browserCall(t *testing.T, s *Server, id identity.Identity, method, path string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, browserRequest(t, id, method, path, body))
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("status %d, not JSON: %s", rec.Code, rec.Body.String())
	}
	return out
}

// The page that runs a machine holds its owner's sign-in. It answers on the
// machines' address, which is an origin of its own, and nowhere else — on
// the console's it would be a page of the console.
func TestBrowserMachineAnswersOnItsAddressOnly(t *testing.T) {
	s, _ := browserTestServer(t, []byte("image"))
	if rec := browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil); rec.Code != http.StatusOK {
		t.Fatalf("on the machines' address: %d %s", rec.Code, rec.Body.String())
	}
	req := browserRequest(t, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil)
	req.Host = "example.com"
	rec := httptest.NewRecorder()
	s.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("on the console's address: %d", rec.Code)
	}
	if rec := browserCall(t, s, identity.Identity{}, "GET", config.BrowserMachineAssets+"info", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a sign-in: %d", rec.Code)
	}
	if rec := browserCall(t, s, machineStranger, "GET", config.BrowserMachineAssets+"info", nil); rec.Code != http.StatusForbidden {
		t.Errorf("for somebody who does not build here: %d", rec.Code)
	}
	// Where machines are containers, there is no such page.
	s.cfg.Machines.Kind = config.MachineKindContainer
	if rec := browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil); rec.Code != http.StatusNotFound {
		t.Errorf("with container machines: %d", rec.Code)
	}
}

// The machines' address is the machine's own: its front door answers for it,
// from the browser. What reaches the server found no machine there — a
// window is sent to the page that runs one, anything else is told so.
func TestBrowserMachineAddressItself(t *testing.T) {
	s, _ := browserTestServer(t, []byte("image"))
	for _, path := range []string{"/", "/api/workspace", "/.donkey/port/3000/"} {
		req := browserRequest(t, machineAdmin, "GET", path, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusFound || rec.Header().Get("Location") != config.BrowserMachineAssets {
			t.Errorf("a window at %s: %d to %q", path, rec.Code, rec.Header().Get("Location"))
		}
		if rec := browserCall(t, s, machineAdmin, "GET", path, nil); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("a request for %s: %d", path, rec.Code)
		}
	}
	if rec := browserCall(t, s, machineAdmin, "POST", "/api/turn", []byte(`{}`)); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a POST meant for the machine: %d", rec.Code)
	}
	// The page itself, which loads nothing that is not its own.
	rec := browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets, nil)
	csp := rec.Header().Get("Content-Security-Policy")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") ||
		!strings.Contains(csp, "default-src 'self'") || !strings.Contains(csp, "'wasm-unsafe-eval'") {
		t.Errorf("the page: %d %q, policy %q", rec.Code, rec.Header().Get("Content-Type"), csp)
	}
	if again := browserRequest(t, machineAdmin, "GET", config.BrowserMachineAssets, nil); true {
		again.Header.Set("If-None-Match", rec.Header().Get("ETag"))
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, again)
		if rec.Code != http.StatusNotModified {
			t.Errorf("the page a browser already has: %d", rec.Code)
		}
	}
	for _, path := range []string{"nothing.js", ".hidden", "page/index.html", "roomette/.gitkeep"} {
		if rec := browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
}

func TestBrowserMachineInfo(t *testing.T) {
	s, _ := browserTestServer(t, []byte("0123456789"))
	s.cfg.Machines.Memory = "2Gi"
	info := decode[BrowserMachineInfo](t, browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil))
	if info.ID != config.MachineID(machineAdmin.Subject) || !info.Ready || info.Image == nil || info.Image.Version == "" || info.Image.Size != 10 {
		t.Fatalf("info = %+v, image %+v", info, info.Image)
	}
	if info.Memory != 2048 || info.Storage <= 0 || info.Egress != s.cfg.Machines.EgressMode() || info.Port != config.BrowserMachineNetPort || info.Keep <= 0 {
		t.Errorf("info = %+v", info)
	}
	// A server built without the emulator has no machine to offer, and says so.
	browserVMReady = func() bool { return false }
	info = decode[BrowserMachineInfo](t, browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil))
	if info.Ready || info.Message == "" {
		t.Errorf("without the emulator: %+v", info)
	}
	if rec := browserCall(t, s, machineAdmin, "POST", config.BrowserMachineAssets+"session", nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("a start without the emulator: %d", rec.Code)
	}
}

// A start hands the page what a container machine is started with, and has
// the model endpoint accept the machine's token — for as long as the page
// keeps saying the machine is there, and for one browser at a time.
func TestBrowserMachineSession(t *testing.T) {
	s, machines := browserTestServer(t, []byte("image"))
	s.cfg.ServerHost = "console.example.com"
	id := config.MachineID(machineOwner.Subject)

	rec := browserCall(t, s, machineOwner, "POST", config.BrowserMachineAssets+"session", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("start: %d %s (%q)", rec.Code, rec.Body.String(), rec.Header().Get("Cache-Control"))
	}
	first := decode[BrowserMachineSession](t, rec)
	env := first.Env
	for name, want := range map[string]string{
		"DONKEY_MACHINE_KIND":    config.MachineKindBrowser,
		"DONKEY_MACHINE_HOST":    browserTestHost,
		"DONKEY_MACHINE_CONSOLE": "https://console.example.com",
		"DONKEY_SERVER_URL":      "http://donkey-server:8088",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
	if env["DONKEY_MACHINE_CONTROL_TOKEN"] == "" || env["DONKEY_MACHINE_CONTROL_TOKEN"] != first.Control {
		t.Errorf("the page was not given the door's control credential: %q / %q", env["DONKEY_MACHINE_CONTROL_TOKEN"], first.Control)
	}
	// The sign-in in the machine is its owner's own.
	who, err := identity.VerifyToken(testSessionKey, env["DONKEY_TOKEN"])
	if err != nil || who.Subject != machineOwner.Subject {
		t.Fatalf("DONKEY_TOKEN: %+v, %v", who, err)
	}
	// A machine in a browser stops with its tab, not by a timer.
	if idle := env["DONKEY_MACHINE_IDLE"]; idle != "" && idle != "0s" {
		t.Errorf("DONKEY_MACHINE_IDLE = %q", idle)
	}
	token := machines.token(id)
	if !strings.HasPrefix(token, "dkm_") || token != env["OPENAI_API_KEY"] {
		t.Fatalf("admitted %q, the machine holds %q", token, env["OPENAI_API_KEY"])
	}

	keep := func(started string) int {
		body, _ := json.Marshal(map[string]string{"started": started})
		return browserCall(t, s, machineOwner, "PUT", config.BrowserMachineAssets+"session", body).Code
	}
	end := func(started string) int {
		body, _ := json.Marshal(map[string]string{"started": started})
		return browserCall(t, s, machineOwner, "POST", config.BrowserMachineAssets+"session/end", body).Code
	}
	if code := keep(first.Started); code != http.StatusOK {
		t.Fatalf("keep: %d", code)
	}
	if code := keep("yesterday"); code != http.StatusBadRequest {
		t.Errorf("keep of no session: %d", code)
	}

	// The same machine started in another browser: its model answers there,
	// and the first is told so. Ending the first takes nothing from the second.
	second := decode[BrowserMachineSession](t, browserCall(t, s, machineOwner, "POST", config.BrowserMachineAssets+"session", nil))
	if second.Started == first.Started || machines.token(id) == token || second.Control == first.Control {
		t.Fatalf("a second start is the first again")
	}
	if code := keep(first.Started); code != http.StatusConflict {
		t.Errorf("keep of a superseded session: %d", code)
	}
	if code := end(first.Started); code != http.StatusOK || machines.token(id) == "" {
		t.Errorf("ending the superseded session: %d, token kept = %v", code, machines.token(id) != "")
	}
	if code := keep(second.Started); code != http.StatusOK {
		t.Errorf("keep of the current session: %d", code)
	}
	if code := end(second.Started); code != http.StatusOK || machines.token(id) != "" {
		t.Errorf("ending the session: %d, token left = %q", code, machines.token(id))
	}

	// Each person's machine is their own.
	browserCall(t, s, machineAdmin, "POST", config.BrowserMachineAssets+"session", nil)
	if machines.token(config.MachineID(machineAdmin.Subject)) == "" || machines.token(id) != "" {
		t.Error("another person's start touched this machine")
	}
}

// The machine's sign-in is its owner's, and does not outlive it by much: a
// machine is not started on a sign-in that is about to end.
func TestBrowserMachineStartRefusesAnExpiringSignIn(t *testing.T) {
	s, machines := browserTestServer(t, []byte("image"))
	soon := machineOwner
	soon.LoginTime = time.Now().Add(-identity.TokenTTL).Add(10 * time.Minute).Unix()
	if rec := browserCall(t, s, soon, "POST", config.BrowserMachineAssets+"session", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", rec.Code)
	}
	if machines.token(config.MachineID(machineOwner.Subject)) != "" {
		t.Error("a token was admitted for a machine that was not started")
	}
}

// The machine API is the container machines'. Where machines run in
// browsers it says so, and where the page is that runs one.
func TestMachineAPIWhereMachinesRunInBrowsers(t *testing.T) {
	s, _ := browserTestServer(t, []byte("image"))
	got := machineBody(t, machineCall(t, s, machineAdmin, "GET", "/v1/machine"))
	if !got.Enabled || !got.Allowed || got.Kind != config.MachineKindBrowser || got.URL != "https://"+browserTestHost {
		t.Fatalf("machine = %+v", got)
	}
	for _, call := range [][2]string{{"POST", "/v1/machine"}, {"POST", "/v1/machine/stop"}, {"DELETE", "/v1/machine"}, {"GET", "/v1/machine/workspace"}} {
		if rec := machineCall(t, s, machineAdmin, call[0], call[1]); rec.Code != http.StatusConflict {
			t.Errorf("%s %s: %d %s", call[0], call[1], rec.Code, rec.Body.String())
		}
	}
}

// The image is what the machine's kernel reads. A browser that takes zstd
// gets a compressed file as it is and unpacks it on the way to its storage;
// any other client gets the image itself.
func TestBrowserMachineImage(t *testing.T) {
	raw := bytes.Repeat([]byte("donkey machine image "), 4096)
	t.Run("as it is", func(t *testing.T) {
		s, _ := browserTestServer(t, raw)
		info := decode[BrowserMachineInfo](t, browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil))
		rec := browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"image?v="+info.Image.Version, nil)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), raw) || rec.Header().Get("Content-Encoding") != "" {
			t.Fatalf("status = %d, %d bytes, encoding %q", rec.Code, rec.Body.Len(), rec.Header().Get("Content-Encoding"))
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("Cache-Control = %q", rec.Header().Get("Cache-Control"))
		}
		// Another version than the one the page was told about is not handed
		// out under its name.
		if rec := browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"image?v=0000000000000000", nil); rec.Code != http.StatusConflict {
			t.Errorf("another version: %d", rec.Code)
		}
		if rec := browserCall(t, s, machineStranger, "GET", config.BrowserMachineAssets+"image", nil); rec.Code != http.StatusForbidden {
			t.Errorf("for somebody without a machine: %d", rec.Code)
		}
		// The file changed: so does its name.
		path := s.cfg.Machines.Image
		if err := os.WriteFile(path, append(raw, 'x'), 0o644); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(path, time.Now().Add(time.Hour), time.Now().Add(time.Hour))
		if next := decode[BrowserMachineInfo](t, browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil)); next.Image.Version == info.Image.Version {
			t.Error("a changed image kept its version")
		}
	})
	t.Run("compressed", func(t *testing.T) {
		var packed bytes.Buffer
		zw, err := zstd.NewWriter(&packed)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = zw.Write(raw)
		_ = zw.Close()
		s, _ := browserTestServer(t, packed.Bytes())
		info := decode[BrowserMachineInfo](t, browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil))
		if !info.Ready || (info.Image.Size != 0 && info.Image.Size != int64(len(raw))) {
			t.Fatalf("info = %+v, image %+v", info, info.Image)
		}
		req := browserRequest(t, machineAdmin, "GET", config.BrowserMachineAssets+"image", nil)
		req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
		rec := httptest.NewRecorder()
		s.routes().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "zstd" || !bytes.Equal(rec.Body.Bytes(), packed.Bytes()) {
			t.Fatalf("to a browser that takes zstd: %d, encoding %q, %d bytes", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
		rec = browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"image", nil)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), raw) {
			t.Fatalf("to a client that does not: %d, encoding %q, %d bytes", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.Len())
		}
	})
	t.Run("missing", func(t *testing.T) {
		s, _ := browserTestServer(t, raw)
		if err := os.Remove(s.cfg.Machines.Image); err != nil {
			t.Fatal(err)
		}
		info := decode[BrowserMachineInfo](t, browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil))
		if info.Ready || info.Message == "" {
			t.Errorf("info = %+v", info)
		}
		if rec := browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"image", nil); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("image: %d", rec.Code)
		}
	})
}

// An image named by an address is fetched once, by the server, and handed
// out from there; until it has arrived the page is told to wait.
func TestBrowserMachineImageFromAnAddress(t *testing.T) {
	raw := bytes.Repeat([]byte("fetched image "), 1024)
	hits := 0
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		<-release
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write(raw)
	}))
	defer upstream.Close()
	s, _ := browserTestServer(t, nil)
	s.cfg.Machines.Image = upstream.URL + "/machine.erofs"

	info := decode[BrowserMachineInfo](t, browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil))
	if info.Ready || !strings.Contains(info.Message, "being fetched") {
		t.Fatalf("while it is fetched: %+v", info)
	}
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for !info.Ready {
		if time.Now().After(deadline) {
			t.Fatalf("the image never arrived: %+v", info)
		}
		time.Sleep(20 * time.Millisecond)
		info = decode[BrowserMachineInfo](t, browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"info", nil))
	}
	rec := browserCall(t, s, machineAdmin, "GET", config.BrowserMachineAssets+"image?v="+info.Image.Version, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatalf("image: %d, %d bytes", rec.Code, rec.Body.Len())
	}
	if hits != 1 {
		t.Errorf("the address was asked %d times", hits)
	}
}

// What a machine in a browser may connect to. Its connections leave from
// donkey-server, which stands inside the control plane: restricted is the
// control plane's three addresses, and open adds the public internet — not
// the installation's own network, whatever name leads there.
func TestBrowserMachineEgress(t *testing.T) {
	endpoints := runtime.MachineEndpoints{API: "http://donkey-server:8088", AI: "http://donkey-ai.donkey-system.svc:8089/v1", Packages: "https://packages.example.com"}
	names := map[string][]netip.Addr{
		"example.org":        {netip.MustParseAddr("93.184.215.14")},
		"internal.example":   {netip.MustParseAddr("10.0.0.7")},
		"metadata.example":   {netip.MustParseAddr("169.254.169.254")},
		"both.example":       {netip.MustParseAddr("10.0.0.7"), netip.MustParseAddr("93.184.215.14")},
		"six.example":        {netip.MustParseAddr("2606:2800:21f:cb07:6820:80da:af6b:8b2c")},
		"local6.example":     {netip.MustParseAddr("fd00::1")},
		"nat64.example":      {netip.MustParseAddr("64:ff9b::a00:7")},
		"mapped.example":     {netip.MustParseAddr("::ffff:127.0.0.1")},
		"kubernetes.default": {netip.MustParseAddr("10.96.0.1")},
	}
	var dialled []string
	policy := func(open bool) browserEgress {
		return browserEgress{
			endpoints: endpoints, open: open,
			resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
				if addrs, ok := names[host]; ok {
					return addrs, nil
				}
				return nil, errors.New("no such host")
			},
			connect: func(_ context.Context, address string) (net.Conn, error) {
				dialled = append(dialled, address)
				a, b := net.Pipe()
				_ = b.Close()
				return a, nil
			},
		}
	}
	for _, tc := range []struct {
		target string
		open   bool
		// to is what is dialled, or "" for a connection that is refused.
		to string
	}{
		// The control plane, by the names the machine was given, either way.
		{"donkey-server:8088", false, "donkey-server:8088"},
		{"donkey-ai.donkey-system.svc:8089", false, "donkey-ai.donkey-system.svc:8089"},
		{"packages.example.com:443", false, "packages.example.com:443"},
		{"DONKEY-SERVER:8088", true, "DONKEY-SERVER:8088"},
		// Another port of the same host is not the endpoint.
		{"donkey-server:22", false, ""},
		{"donkey-server:22", true, ""},
		// Restricted reaches nothing else.
		{"example.org:443", false, ""},
		{"93.184.215.14:443", false, ""},
		// Open reaches the internet, at the address that was checked…
		{"example.org:443", true, "93.184.215.14:443"},
		{"93.184.215.14:80", true, "93.184.215.14:80"},
		{"six.example:443", true, "[2606:2800:21f:cb07:6820:80da:af6b:8b2c]:443"},
		{"both.example:443", true, "93.184.215.14:443"},
		// …and nothing of the installation's own network.
		{"internal.example:5432", true, ""},
		{"kubernetes.default:443", true, ""},
		{"metadata.example:80", true, ""},
		{"169.254.169.254:80", true, ""},
		{"127.0.0.1:8088", true, ""},
		{"localhost:8088", true, ""},
		{"[::1]:8088", true, ""},
		{"10.0.0.7:80", true, ""},
		{"100.64.0.1:80", true, ""},
		{"local6.example:80", true, ""},
		{"nat64.example:80", true, ""},
		{"mapped.example:80", true, ""},
		{"0.0.0.0:80", true, ""},
		// Not addresses at all.
		{"example.org", true, ""},
		{"example.org:0", true, ""},
		{"example.org:http", true, ""},
		{":443", true, ""},
		{"nowhere.example:443", true, ""},
	} {
		dialled = nil
		conn, err := policy(tc.open).dial(context.Background(), tc.target)
		if conn != nil {
			_ = conn.Close()
		}
		switch {
		case tc.to == "" && (err == nil || len(dialled) != 0):
			t.Errorf("%s (open=%v): connected to %v", tc.target, tc.open, dialled)
		case tc.to != "" && (err != nil || len(dialled) != 1 || dialled[0] != tc.to):
			t.Errorf("%s (open=%v): dialled %v, %v — want %s", tc.target, tc.open, dialled, err, tc.to)
		}
	}
}

// browserRelay is a server whose machines' address answers on a real port,
// for a WebSocket.
func browserRelay(t *testing.T, s *Server) (string, http.Header) {
	t.Helper()
	srv := httptest.NewServer(s.routes())
	t.Cleanup(srv.Close)
	token, err := identity.SealToken(testSessionKey, identity.Identity{
		Subject: machineAdmin.Subject, Email: machineAdmin.Email, Expires: time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": {"Bearer " + token}, "Host": {browserTestHost}}
	return "ws" + strings.TrimPrefix(srv.URL, "http") + config.BrowserMachineRoute + config.BrowserMachineAssets + "net", header
}

// One connection of a machine: a line that names where to, an answer, and
// then the connection's bytes — each direction ending by itself, as a TCP
// connection's does.
func TestBrowserMachineRelay(t *testing.T) {
	// What the machine connects to: it answers once the client has said
	// everything, and says what it heard.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				heard, _ := io.ReadAll(conn)
				_, _ = conn.Write(append([]byte("heard: "), heard...))
			}()
		}
	}()
	s, machines := browserTestServer(t, []byte("image"))
	machines.endpoints.API = "http://" + listener.Addr().String()
	address, header := browserRelay(t, s)

	ws, res, err := websocket.DefaultDialer.Dial(address, header)
	if err != nil {
		t.Fatalf("dial: %v (%v)", err, res)
	}
	defer ws.Close()
	if err := ws.WriteMessage(websocket.BinaryMessage, []byte(listener.Addr().String()+"\nhello ")); err != nil {
		t.Fatal(err)
	}
	_ = ws.WriteMessage(websocket.BinaryMessage, []byte("machine"))
	// The machine has sent everything; the answer still comes.
	_ = ws.WriteMessage(websocket.TextMessage, []byte("end"))
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	var got []byte
	ended := false
	for !ended {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			break
		}
		if kind == websocket.TextMessage && string(data) == "end" {
			ended = true
			break
		}
		got = append(got, data...)
	}
	if string(got) != "ok\nheard: hello machine" || !ended {
		t.Fatalf("got %q, ended = %v", got, ended)
	}

	// Somewhere a restricted machine does not reach: told, and closed.
	refused, _, err := websocket.DefaultDialer.Dial(address, header)
	if err != nil {
		t.Fatal(err)
	}
	defer refused.Close()
	_ = refused.WriteMessage(websocket.BinaryMessage, []byte("example.org:443\n"))
	_ = refused.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, data, err := refused.ReadMessage()
	if err != nil || !strings.HasPrefix(string(data), "no ") || !strings.Contains(string(data), "machines.egress") {
		t.Fatalf("answer = %q, %v", data, err)
	}
	if _, _, err := refused.ReadMessage(); err == nil {
		t.Error("the refused connection stayed open")
	}

	// A page of another site, in a browser where the owner is signed in,
	// does not get the machine's way out.
	foreign := header.Clone()
	foreign.Set("Origin", "https://evil.example.org")
	if conn, res, err := websocket.DefaultDialer.Dial(address, foreign); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		if conn != nil {
			_ = conn.Close()
		}
		t.Errorf("another site's page: %v, %v", err, res)
	}
	own := header.Clone()
	own.Set("Origin", "https://"+browserTestHost)
	conn, _, err := websocket.DefaultDialer.Dial(address, own)
	if err != nil {
		t.Fatalf("the machine's own page: %v", err)
	}
	_ = conn.Close()

	// Nobody else's sign-in opens it.
	anonymous := http.Header{"Host": {browserTestHost}}
	if conn, res, err := websocket.DefaultDialer.Dial(address, anonymous); err == nil || res == nil || res.StatusCode != http.StatusUnauthorized {
		if conn != nil {
			_ = conn.Close()
		}
		t.Errorf("without a sign-in: %v, %v", err, res)
	}
}

func TestBrowserMachineModelToken(t *testing.T) {
	a := browserMachineAIToken(testSessionKey, "m1", "2026-01-01T00:00:00Z")
	if a != browserMachineAIToken(testSessionKey, "m1", "2026-01-01T00:00:00Z") {
		t.Error("the token of one start is not the same twice")
	}
	for name, other := range map[string]string{
		"another machine": browserMachineAIToken(testSessionKey, "m2", "2026-01-01T00:00:00Z"),
		"another start":   browserMachineAIToken(testSessionKey, "m1", "2026-01-01T00:00:01Z"),
		"another key":     browserMachineAIToken(bytes.Repeat([]byte{8}, 32), "m1", "2026-01-01T00:00:00Z"),
	} {
		if other == a {
			t.Errorf("%s has the same token", name)
		}
	}
}
