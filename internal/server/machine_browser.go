package server

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/adrianliechti/donkey/internal/browservm"
	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/identity"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

// Machines that run in their owners' browsers (machines.kind: browser).
//
// The machine is the same thing a container machine is — the image's
// userland, the donkey CLI signed in as its owner, a coding agent — booted in
// a browser tab by an emulator, with its disk in the browser's own storage.
// The installation runs nothing for it. What donkey-server does is all here,
// on the machines' address, which the gateway leads to this handler for
// whoever is signed in (config.BrowserMachineRoute):
//
//   - the page that runs the machine, and the emulator it boots it with;
//   - the disk image, which the browser keeps a copy of;
//   - a session: the environment a container machine would be started with —
//     the owner's own sign-in, and a model token donkey-ai accepts for as
//     long as the page keeps asking for it;
//   - the machine's connections. A machine in a browser has no network — a
//     page cannot open one — so each connection its programs make comes here
//     over a WebSocket and is dialled from here, where the installation's
//     egress setting is applied to it (machine_browser_net.go).
//
// Everything here acts on the caller's own machine, like the rest of the
// machine API, and nothing here keeps state: a second replica answers the
// same.

const (
	// browserMachineLease is how long a model token counts without the page
	// asking again, and browserMachineKeep how often the page asks: a tab
	// that was closed takes its machine's model access with it within the
	// first, a page that missed a turn keeps it.
	browserMachineLease = 10 * time.Minute
	browserMachineKeep  = 3 * time.Minute
)

// browserVMReady says the emulator was built into this binary. The files
// are another module's build output, which a test does not need to have.
var browserVMReady = browservm.Ready

// errBrowserMachine answers the container machine API where machines run in
// browsers: there is nothing for the control plane to start, stop or ask.
var errBrowserMachine = errors.New("this installation's machines run in their owners' browsers — open yours in the console")

// BrowserMachineInfo is what the page needs to know before it starts a
// machine. It holds no credential.
type BrowserMachineInfo struct {
	// ID names the machine, and with it the disk the browser keeps for it.
	ID string `json:"id"`
	// Ready says a machine can be started; Message why not, or not yet.
	Ready   bool   `json:"ready"`
	Message string `json:"message,omitempty"`
	// Image is the disk image as it is now. A browser that holds another
	// version fetches this one.
	Image *BrowserMachineImage `json:"image,omitempty"`
	// Memory in MiB and Storage in bytes: what every machine gets.
	Memory  int    `json:"memory"`
	Storage int64  `json:"storage"`
	Egress  string `json:"egress"`
	// Keep is how often, in seconds, a running machine's page renews its
	// session.
	Keep int `json:"keep"`
	// Port is the port of the page the machine opens its connections to.
	Port int `json:"port"`
}

// BrowserMachineImage names one version of the disk image.
type BrowserMachineImage struct {
	Version string `json:"version"`
	// Size is the image's size in bytes as the browser stores it, where it
	// is known before the image has been read.
	Size int64 `json:"size,omitempty"`
}

// BrowserMachineSession is one start of a machine in a browser.
type BrowserMachineSession struct {
	// Started identifies the session (RFC 3339, with nanoseconds).
	Started string `json:"started"`
	// Env is the environment the machine starts with — what
	// runtime.MachineEnv gives a container machine.
	Env map[string]string `json:"env"`
	// Control is what the page presents to the machine's front door to ask
	// for its folders and to open one, as donkey-server does for a container
	// machine.
	Control       string `json:"control"`
	SignInExpires string `json:"signInExpires"`
}

func (s *Server) browserMachines() (runtime.BrowserMachines, error) {
	if !s.cfg.Machines.Enabled() || !s.cfg.Machines.Browser() {
		return nil, errMachinesOff
	}
	provider, ok := s.rt.(runtime.BrowserMachineProvider)
	if !ok {
		return nil, fmt.Errorf("this installation's runtime cannot serve machines in browsers")
	}
	return provider.BrowserMachines(), nil
}

// browserMachine resolves the caller's machine, or answers why there is none.
func (s *Server) browserMachine(w http.ResponseWriter, r *http.Request) (runtime.BrowserMachines, string, bool) {
	machines, err := s.browserMachines()
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return nil, "", false
	}
	allowed, err := s.mayUseMachines(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err)
		return nil, "", false
	}
	if !allowed {
		writeErr(w, http.StatusForbidden, errMachineForbidden)
		return nil, "", false
	}
	return machines, config.MachineID(requestIdentity(r.Context()).Subject), true
}

// handleBrowserMachine answers everything asked of the machines' address
// where machines run in browsers. The gateway puts the address's paths under
// config.BrowserMachineRoute and nothing else there, and the route answers
// for that address only — on the console's own, the page that runs a
// machine would be a page of the console's origin, which is exactly what a
// machine must not be.
func (s *Server) handleBrowserMachine(w http.ResponseWriter, r *http.Request) {
	path, ok := strings.CutPrefix(r.URL.Path, config.BrowserMachineRoute)
	if !ok || !s.cfg.Machines.Enabled() || !s.cfg.Machines.Browser() || !s.onMachineHost(r) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	name, asset := strings.CutPrefix(path, config.BrowserMachineAssets)
	switch {
	case !asset:
		// The address itself is the machine's: its front door answers for
		// it, as on a container machine's address — from the browser, through
		// the page's service worker. What is asked of the server found no
		// machine running in the browser that asks. A window is sent to the
		// page that runs one; anything else is told.
		if r.Method == http.MethodGet && r.Header.Get("Sec-Fetch-Dest") == "document" {
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, config.BrowserMachineAssets, http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>Not running</title>`+
			`<p style="font: 15px system-ui; margin: 3rem auto; max-width: 32rem">`+
			`This is something your machine serves, and it isn't running in this browser right now. `+
			`<a href="`+config.BrowserMachineAssets+`" target="_top">Open your machine</a>, then try again.</p>`)
	case name == "":
		s.serveBrowserMachineAsset(w, r, browservm.Page(), true)
	case name == "info" && r.Method == http.MethodGet:
		s.handleBrowserMachineInfo(w, r)
	case name == "session" && r.Method == http.MethodPost:
		s.handleBrowserMachineStart(w, r)
	case name == "session" && r.Method == http.MethodPut:
		s.handleBrowserMachineKeep(w, r)
	case name == "session/end" && r.Method == http.MethodPost:
		s.handleBrowserMachineEnd(w, r)
	case name == "image" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		s.handleBrowserMachineImage(w, r)
	case name == "net" && r.Method == http.MethodGet:
		s.handleBrowserMachineNet(w, r)
	case name == "sw.js":
		// The service worker, at the one address the gateway lets one come
		// from. It answers for the whole address, which is the machine's.
		w.Header().Set("Service-Worker-Allowed", "/")
		s.serveBrowserMachineAsset(w, r, browservm.Worker(config.MachinePort, config.BrowserMachineAssets), false)
	default:
		s.serveBrowserMachineAsset(w, r, browservm.Open(name), false)
	}
}

// onMachineHost says the request came in on the machines' address.
func (s *Server) onMachineHost(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.EqualFold(host, config.MachineHost(s.cfg.Domain))
}

func (s *Server) serveBrowserMachineAsset(w http.ResponseWriter, r *http.Request, asset *browservm.Asset, page bool) {
	if asset == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	header := w.Header()
	if page {
		// The page holds its owner's sign-in while a machine runs, so it
		// loads nothing that is not its own. 'wasm-unsafe-eval' is the
		// emulator: the kernel and the guest CPU are WebAssembly. Frames are
		// the machine's own pages, which the service worker serves on this
		// origin. Who may frame the page itself is the gateway's to say, as
		// for every machine: the console, and nobody else.
		header.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' 'wasm-unsafe-eval'; "+
			"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'; "+
			"worker-src 'self'; frame-src 'self'; base-uri 'none'; form-action 'self'")
		header.Set("Strict-Transport-Security", "max-age=31536000")
	}
	// Named by their content and asked about every time: a new server's
	// files are used at once, the same ones are not sent again.
	header.Set("Cache-Control", "no-cache")
	header.Set("ETag", asset.ETag)
	header.Set("Content-Type", asset.Type)
	header.Set("Vary", "Accept-Encoding")
	if match := r.Header.Get("If-None-Match"); match != "" && strings.Contains(match, asset.ETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	data := asset.Data
	if asset.Gzip != nil && acceptsEncoding(r, "gzip") {
		header.Set("Content-Encoding", "gzip")
		data = asset.Gzip
	}
	header.Set("Content-Length", fmt.Sprint(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

// acceptsEncoding reports whether the client takes a content coding.
func acceptsEncoding(r *http.Request, coding string) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if strings.EqualFold(strings.TrimSpace(name), coding) {
			return strings.ReplaceAll(strings.TrimSpace(params), " ", "") != "q=0"
		}
	}
	return false
}

// handleBrowserMachineInfo: GET /.donkey/vm/info.
func (s *Server) handleBrowserMachineInfo(w http.ResponseWriter, r *http.Request) {
	_, id, ok := s.browserMachine(w, r)
	if !ok {
		return
	}
	settings := s.cfg.Machines
	info := BrowserMachineInfo{
		ID:      id,
		Memory:  settings.BrowserMemoryMiB(),
		Storage: settings.BrowserStorageBytes(),
		Egress:  settings.EgressMode(),
		Keep:    int(browserMachineKeep.Seconds()),
		Port:    config.BrowserMachineNetPort,
	}
	image, err := s.browserImage().current(r.Context())
	switch {
	case !browserVMReady():
		info.Message = "This donkey-server was built without the files a browser runs a machine with (task machine-vm)."
	case err != nil:
		info.Message = err.Error()
	default:
		info.Ready = true
		info.Image = &BrowserMachineImage{Version: image.version, Size: image.size}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, info)
}

// handleBrowserMachineStart: POST /.donkey/vm/session — what a start is for a
// machine in a browser. It hands the page the environment the machine boots
// with and has donkey-ai accept its model token. The machine itself is the
// browser's to boot.
func (s *Server) handleBrowserMachineStart(w http.ResponseWriter, r *http.Request) {
	machines, id, ok := s.browserMachine(w, r)
	if !ok {
		return
	}
	if !browserVMReady() {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("this donkey-server was built without the files a browser runs a machine with"))
		return
	}
	owner := requestIdentity(r.Context())
	now := time.Now()
	signIn := machineSignIn(owner, now)
	if time.Until(time.Unix(signIn.Expires, 0)) < time.Hour {
		writeErr(w, http.StatusUnauthorized,
			fmt.Errorf("your own sign-in is about to expire, so the machine would lose its sign-in right away — sign in again, then start it"))
		return
	}
	token, err := identity.SealToken(s.cfg.SessionKey, signIn)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// The door's credentials are this start's alone. Nothing but the page
	// presents them, and nothing reaches the machine except through the page.
	guard, err := browserMachineSecret()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	control, err := browserMachineSecret()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	started := now.UTC().Format(time.RFC3339Nano)
	aiToken := browserMachineAIToken(s.cfg.SessionKey, id, started)
	// A machine in a browser has nothing that stops it, and nobody else pays
	// for it standing there.
	settings := s.cfg.Machines
	settings.Idle = "never"
	spec := runtime.MachineSpec{
		ID:            id,
		Owner:         owner.Subject,
		Email:         owner.Email,
		Name:          owner.Name,
		Image:         settings.Image,
		Host:          config.MachineHost(s.cfg.Domain),
		Token:         token,
		SignInExpires: time.Unix(signIn.Expires, 0),
		GuardToken:    guard,
		ControlToken:  control,
		AIToken:       aiToken,
		Model:         s.cfg.AIModel,
		Settings:      settings,
	}
	endpoints := machines.Endpoints()
	env := runtime.MachineEnv(spec, endpoints.API, endpoints.AI, endpoints.Packages)
	// What tells the machine's entry point where it is: its connections go
	// to the page, not to a network, and no gateway stands in front of its
	// door — which therefore says itself that only the console may show the
	// machine in a frame.
	env["DONKEY_MACHINE_KIND"] = config.MachineKindBrowser
	env["DONKEY_MACHINE_CONSOLE"] = s.cfg.ConsoleOrigin()

	defer s.lockApp(machineLockSpace, id)()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
	defer cancel()
	if endpoints.AI != "" {
		if err := machines.Admit(ctx, id, aiToken, now.Add(browserMachineLease)); err != nil {
			writeErr(w, http.StatusBadGateway, fmt.Errorf("the machine couldn't be started: %w", err))
			return
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, BrowserMachineSession{
		Started:       started,
		Env:           env,
		Control:       control,
		SignInExpires: spec.SignInExpires.UTC().Format(time.RFC3339),
	})
}

// browserMachineSessionRequest names the session a page keeps or ends.
type browserMachineSessionRequest struct {
	Started string `json:"started"`
}

// browserMachineSession reads which session a request is about and derives
// its model token again. A session this server never started yields a token
// nobody holds.
func (s *Server) browserMachineSession(w http.ResponseWriter, r *http.Request, id string) (string, bool) {
	var req browserMachineSessionRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("the request is not valid JSON: %w", err))
		return "", false
	}
	if _, err := time.Parse(time.RFC3339Nano, req.Started); err != nil || len(req.Started) > 64 {
		writeErr(w, http.StatusBadRequest, fmt.Errorf("started is not a session of a machine"))
		return "", false
	}
	return browserMachineAIToken(s.cfg.SessionKey, id, req.Started), true
}

// handleBrowserMachineKeep: PUT /.donkey/vm/session — the page says its
// machine is still there, which keeps its model token accepted.
func (s *Server) handleBrowserMachineKeep(w http.ResponseWriter, r *http.Request) {
	machines, id, ok := s.browserMachine(w, r)
	if !ok {
		return
	}
	aiToken, ok := s.browserMachineSession(w, r, id)
	if !ok {
		return
	}
	if machines.Endpoints().AI != "" {
		defer s.lockApp(machineLockSpace, id)()
		err := machines.Renew(r.Context(), id, aiToken, time.Now().Add(browserMachineLease))
		if errors.Is(err, runtime.ErrMachineSuperseded) {
			writeErr(w, http.StatusConflict, fmt.Errorf("your machine was started in another browser since — its model answers there now"))
			return
		}
		if err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleBrowserMachineEnd: POST /.donkey/vm/session/end — the machine
// stopped, or its page is going away.
func (s *Server) handleBrowserMachineEnd(w http.ResponseWriter, r *http.Request) {
	machines, id, ok := s.browserMachine(w, r)
	if !ok {
		return
	}
	aiToken, ok := s.browserMachineSession(w, r, id)
	if !ok {
		return
	}
	if machines.Endpoints().AI != "" {
		defer s.lockApp(machineLockSpace, id)()
		// The page may be gone before this is done.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		defer cancel()
		if err := machines.Withdraw(ctx, id, aiToken); err != nil {
			writeErr(w, http.StatusBadGateway, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// browserMachineAIToken is the model token of one start of a machine. It is
// derived, not kept: any replica knows it again from the session's name, and
// nobody else can make one.
func browserMachineAIToken(key []byte, id, started string) string {
	h := hmac.New(sha256.New, key)
	_, _ = h.Write([]byte("donkey/machine/browser/ai/v1\x00" + id + "\x00" + started))
	return "dkm_" + hex.EncodeToString(h.Sum(nil))
}

func browserMachineSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// browserMachineResponse is GET /v1/machine where machines run in browsers.
// Whether there is one, and whether it runs, is the browser's to say: the
// console asks the page at URL.
func (s *Server) browserMachineResponse() MachineResponse {
	settings := s.cfg.Machines
	return MachineResponse{
		Enabled: true, Allowed: true,
		Kind:    config.MachineKindBrowser,
		State:   string(runtime.MachineAbsent),
		URL:     s.cfg.Scheme() + "://" + config.MachineHost(s.cfg.Domain),
		Egress:  settings.EgressMode(),
		Storage: settings.StorageSize(), CPU: "1", Memory: settings.MemoryLimit(),
	}
}
