// Package gateway is donkey's edge: it terminates TLS, routes hostnames to
// apps, runs the OIDC login, checks
// each route's access rules and forwards with identity headers.
//
// Keeping login, TLS and routing together gives every supported runtime the
// same authentication boundary.
package gateway

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/identity"
	"github.com/adrianliechti/donkey/internal/storage"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

type Config struct {
	// Runtime is which provider's world the gateway lives in: "kubernetes"
	// (the default — routes from ConfigMaps, certificates in Secrets) or
	// "docker" (routes and certificates from the shared state directory).
	Runtime string
	// StateDir is the persistent gateway state directory. The composition
	// root also passes it to Docker's route/TLS adapter.
	StateDir string

	// Listen serves plain http (the https redirect, and ACME HTTP-01
	// challenges); TLSListen terminates TLS. HealthListen serves the
	// kubelet's probes — separate, because /healthz on a traffic port would
	// shadow every app's own /healthz.
	Listen       string
	TLSListen    string
	HealthListen string

	// TLSMode is how the gateway gets certificates: "cert-manager" (Secrets
	// issued for exact hostnames), "acme" (on-demand), or "ca" (a built-in
	// private CA).
	TLSMode string
	// ACMEEmail is the ACME account contact; ACMEDirectory overrides the
	// ACME endpoint (staging, or an internal CA speaking ACME).
	ACMEEmail     string
	ACMEDirectory string
	// SystemNamespace is where cert-manager Secrets and the gateway's ACME/CA
	// state live.
	SystemNamespace string
	// WorkloadNamespace, when set, is the single namespace apps live in.
	// Together with SystemNamespace it is the whole of what this gateway may
	// read — and what stops it from picking up a second installation's routes
	// and serving that installation's apps under this one's TLS and login.
	WorkloadNamespace string
	// ServerHost is the console's hostname — always entitled to a
	// certificate, whatever the routing table says.
	ServerHost string
	// BrowserMachines says the installation's machines run in their owners'
	// browsers (machines.kind: browser): the machines' address then leads to
	// donkey-server, which serves the page that runs one, instead of to a
	// container.
	BrowserMachines bool

	OIDCIssuer       string
	OIDCClientID     string
	OIDCClientSecret string
	// OIDCScope is donkey's own API (e.g. api://<donkey-client-id>/<scope>).
	// When set, logins keep the IdP's refresh token and login-protected apps
	// get the visitor's access token for it as X-Forwarded-Access-Token.
	OIDCScope string

	// Domain centralizes logins: every hostname under it shares one callback
	// and one domain-wide cookie, so there is a single redirect URI to
	// register and one sign-in covers every app. Hostnames outside it keep
	// the per-host flow.
	Domain string

	// SessionKey seals the session cookie (32 bytes, hex). Sessions live in
	// the cookie, not in memory, so replicas need nothing but the same key.
	SessionKey []byte

	// TelemetryEndpoint is donkey-telemetry's OTLP/HTTP base URL. Empty keeps
	// telemetry disabled for standalone gateway development.
	TelemetryEndpoint string
	// TelemetryKey authenticates gateway metrics and derives privacy-preserving
	// visitor identifiers without sharing the login-session sealing key.
	TelemetryKey []byte
}

func FromEnv() (*Config, error) {
	c := &Config{
		Runtime:           envOr("DONKEY_RUNTIME", "kubernetes"),
		StateDir:          envOr("DONKEY_STATE_DIR", "/var/lib/donkey"),
		Listen:            envOr("DONKEY_LISTEN", ":8090"),
		TLSListen:         envOr("DONKEY_TLS_LISTEN", ":8443"),
		HealthListen:      envOr("DONKEY_HEALTH_LISTEN", ":8091"),
		TLSMode:           envOr("DONKEY_TLS_MODE", "acme"),
		ACMEEmail:         os.Getenv("DONKEY_ACME_EMAIL"),
		ACMEDirectory:     os.Getenv("DONKEY_ACME_DIRECTORY"),
		SystemNamespace:   envOr("DONKEY_SYSTEM_NAMESPACE", "donkey-system"),
		WorkloadNamespace: os.Getenv("DONKEY_WORKLOAD_NAMESPACE"),
		ServerHost:        os.Getenv("DONKEY_SERVER_HOST"),
		BrowserMachines:   os.Getenv("DONKEY_MACHINE_KIND") == config.MachineKindBrowser,
		OIDCIssuer:        os.Getenv("DONKEY_OIDC_ISSUER"),
		OIDCClientID:      os.Getenv("DONKEY_OIDC_CLIENT_ID"),
		OIDCClientSecret:  os.Getenv("DONKEY_OIDC_CLIENT_SECRET"),
		OIDCScope:         os.Getenv("DONKEY_OIDC_SCOPE"),
		Domain:            os.Getenv("DONKEY_DOMAIN"),
		TelemetryEndpoint: os.Getenv("DONKEY_TELEMETRY_OTLP_ENDPOINT"),
	}
	switch c.TLSMode {
	case "acme", "ca", "cert-manager":
	default:
		return nil, fmt.Errorf("DONKEY_TLS_MODE must be acme, ca or cert-manager, not %q", c.TLSMode)
	}
	// No issuer is a legal installation: the gateway still routes every
	// app, it just has no login to offer — and it fails closed if a route
	// demands one anyway.
	key, err := hex.DecodeString(os.Getenv("DONKEY_SESSION_KEY"))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("DONKEY_SESSION_KEY must be 32 bytes of hex — `donkey server install` generates it")
	}
	c.SessionKey = key
	if c.TelemetryEndpoint != "" {
		telemetryKey, err := hex.DecodeString(os.Getenv("DONKEY_TELEMETRY_KEY"))
		if err != nil || len(telemetryKey) != 32 {
			return nil, fmt.Errorf("DONKEY_TELEMETRY_KEY must be 32 bytes of hex — `donkey server install` generates it")
		}
		c.TelemetryKey = telemetryKey
	}
	return c, nil
}

// authConfigured says the installation can actually run a login round trip.
func (c *Config) authConfigured() bool {
	return c.OIDCIssuer != "" && c.OIDCClientID != "" && c.OIDCClientSecret != ""
}

// ssoHost reports whether host shares the installation's session domain —
// its logins ride the central callback on the base domain and a cookie the
// whole domain sees. Without a base domain (an older installation), every
// host keeps its own flow.
func (c *Config) ssoHost(host string) bool {
	if c.Domain == "" {
		return false
	}
	return host == c.Domain || strings.HasSuffix(host, "."+c.Domain)
}

// machineHost is the one address every machine of the installation answers
// on (config.MachineHost), or "" where there is no base domain to put it
// under. The gateway keeps it for machines whether or not one is running:
// nothing else is ever served there, and a visitor without a machine is told
// so instead of meeting somebody's app.
func (c *Config) machineHost() string {
	if c.Domain == "" {
		return ""
	}
	if host := config.MachineHost(c.Domain); host != c.ServerHost {
		return host
	}
	return ""
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// route is one hostname (or one path prefix of a hostname) this gateway
// serves, read from the route ConfigMaps donkey rendered.
type route struct {
	// Space/App are donkey's logical identity, independent of qualified
	// Kubernetes object names. Only app routes carry them; console traffic is
	// intentionally not mixed into tenant analytics.
	Space string
	App   string
	Host  string
	// Path is the route's prefix; "/" for an app's own address.
	Path        string
	StripPrefix bool
	Backend     *url.URL
	// Login says visitors must sign in before this route forwards.
	Login bool
	// Mode describes the route's traffic. A login-protected web route uses a
	// browser session; a login-protected API uses OAuth. Public routes proxy
	// directly in either mode.
	Mode string
	CORS string
	OIDC *config.OIDCClient
	// Analytics is config.AnalyticsOff when the app opted out of web
	// analytics; see countsVisits.
	Analytics string
	Policy    *config.SpaceConfig
	Platform  config.PlatformConfig
	// Token forwards a short-lived sealed credential (X-Access-Token) to the
	// backend. Only donkey's own API route carries it: an app given one
	// could replay its visitors' credentials against the API.
	Token bool
	// Machine is the personal machine this route leads to and Owner the IdP
	// subject it belongs to. Nobody else passes — see allows.
	Machine string
	Owner   string
	// Personal marks the machines' shared address before it is known who is
	// asking: it demands a sign-in and leads nowhere by itself. Once there is
	// a visitor, their own machine's route takes its place — see machineOf.
	Personal bool
	// Browser marks the route of a machine that runs in its owner's browser:
	// it leads to donkey-server, under Prefix — see browserMachine.
	Browser bool
	Prefix  string
}

// routeSource is where the routing table comes from — the one seam between
// the gateway and the runtime it serves on.
type routeSource interface {
	list(ctx context.Context) ([]route, error)
}

type Server struct {
	cfg      *Config
	tlsStore runtime.GatewayTLSStore
	source   routeSource
	auth     *authenticator

	mu          sync.RWMutex
	routes      map[string][]route     // host -> routes, most specific path first
	machines    map[string]route       // owner's subject -> their machine, all on the machines' address
	oidcClients map[string]*oidcClient // published with the same route snapshot
	// lastAttempt rate-limits the on-miss refresh: a fresh deploy's hostname
	// must work immediately, an unknown-host scan (or a down API server)
	// must not turn every request into a List.
	lastAttempt time.Time
	// refresh collapses concurrent on-miss refreshes into one List — an
	// unknown-host burst must not fan out to the API server.
	refresh singleflight.Group

	// warmed remembers which hostnames this process already asked an ACME
	// certificate for, so route syncs don't re-kick issuance forever.
	warmed sync.Map
	// warm pre-issues a certificate for a hostname (set in acme mode).
	warm func(host string)

	telemetry *edgeTelemetry

	// upstream mints the IdP access tokens login-protected apps and the
	// console receive — here only; nil or unconfigured forwards none.
	upstream             *identity.Upstream
	upstreamMissingToken sync.Once

	// API/MCP authorization codes are short-lived and one-use. The gateway is
	// deployed as one replica, so keeping them here avoids a client database
	// while still preventing replay. Rotated refresh tokens use the same
	// short in-memory replay ledger; the tokens themselves remain sealed.
	oauthMu          sync.Mutex
	oauthCodes       map[string]oauthAuthorizationCode
	oauthRefreshUsed map[string]int64
	// Web-app OIDC state uses persistent transactions for codes, grants and keys.
	oidcStore storage.Store
}

func New(cfg *Config, backend runtime.GatewayBackend, state storage.Store) (*Server, error) {
	if backend == nil || state == nil {
		return nil, fmt.Errorf("gateway requires a runtime backend and persistent state store")
	}
	telemetry, err := newEdgeTelemetry(cfg)
	if err != nil {
		return nil, fmt.Errorf("configuring gateway telemetry: %w", err)
	}
	s := &Server{
		cfg:              cfg,
		auth:             newAuthenticator(cfg),
		routes:           map[string][]route{},
		oauthCodes:       map[string]oauthAuthorizationCode{},
		oauthRefreshUsed: map[string]int64{},
		telemetry:        telemetry,
		upstream: &identity.Upstream{
			Issuer: cfg.OIDCIssuer, ClientID: cfg.OIDCClientID, ClientSecret: cfg.OIDCClientSecret,
			Scope: cfg.OIDCScope,
		},
	}
	s.source = runtimeRoutes{source: backend}
	s.tlsStore = backend
	s.oidcStore = state
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.updateOIDCState(ctx, func(*oidcProviderState) error { return nil }); err != nil {
		_ = telemetry.Shutdown(ctx)
		return nil, fmt.Errorf("opening gateway state: %w", err)
	}
	return s, nil
}

// runtimeRoutes translates a runtime-neutral snapshot into the proxy's lookup
// table. Membership decisions remain here; storage and ownership stay outside.
type runtimeRoutes struct{ source runtime.GatewayRouteSource }

func (s runtimeRoutes) list(ctx context.Context) ([]route, error) {
	snapshot, err := s.source.GatewaySnapshot(ctx)
	if err != nil {
		return nil, err
	}
	var out []route
	for _, rec := range snapshot.Routes {
		target, err := url.Parse(rec.Backend)
		if err != nil || target.Scheme != "http" || target.Host == "" || rec.Host == "" {
			continue
		}
		if err := rec.OIDC.Validate(); err != nil {
			return nil, err
		}
		r := route{Space: rec.Space, App: rec.App, Host: rec.Host, Path: rec.Path, Backend: target, Login: rec.Login, Mode: rec.Mode, CORS: rec.CORS, OIDC: rec.OIDC, Analytics: rec.Analytics, Token: rec.Token, StripPrefix: rec.StripPrefix}
		if rec.Machine != "" {
			// A machine's route is its owner's alone. One that does not say
			// whose it is, or tries to be something else as well, is not
			// served at all rather than served to everyone.
			if !config.ValidMachineID(rec.Machine) || rec.Owner == "" || rec.Space != "" || rec.App != "" || rec.Token {
				continue
			}
			r = route{Host: rec.Host, Path: "/", Backend: target, Login: true, Analytics: config.AnalyticsOff, Machine: rec.Machine, Owner: rec.Owner}
		}
		if r.Path == "" {
			r.Path = "/"
		}
		applyPolicy(&r, snapshot.Spaces, snapshot.Platform)
		out = append(out, r)
	}
	return out, nil
}

// routePollInterval is how often the routing table is re-read. Routes change
// on deploys and console edits — human-paced events — and an unknown host
// triggers an immediate refresh anyway.
const routePollInterval = 10 * time.Second

func (s *Server) Run(ctx context.Context) error {
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.telemetry.Shutdown(shutdown); err != nil {
			log.Printf("gateway telemetry shutdown: %v", err)
		}
	}()
	// TLS first: edgeTLS installs s.warm, and route syncs read it — setting
	// it up before the first sync (and the poller goroutine) means the
	// initial routes get their certificates pre-issued too, without a race.
	tlsCfg, httpHandler, err := s.edgeTLS(ctx)
	if err != nil {
		return err
	}
	if err := s.refreshRoutes(ctx); err != nil {
		// Not fatal: the API server may still be warming up; requests miss
		// and retry, and the poller keeps trying.
		log.Printf("initial route sync failed (will retry): %v", err)
	}
	go s.pollRoutes(ctx)

	health := &http.Server{Addr: s.cfg.HealthListen, Handler: healthMux(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := health.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("health listener: %v", err)
		}
	}()

	httpsSrv := &http.Server{
		Addr:              s.cfg.TLSListen,
		Handler:           s.handler(),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
	}
	// The plain listener redirects to https — and in acme mode it also
	// answers the HTTP-01 challenges (edgeTLS wrapped that in).
	httpSrv := &http.Server{
		Addr:              s.cfg.Listen,
		Handler:           httpHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	errs := make(chan error, 2)
	servers := []*http.Server{httpsSrv, httpSrv}
	go func() {
		log.Printf("donkey-gateway serving https on %s (tls %s; issuer %s)", s.cfg.TLSListen, s.cfg.TLSMode, s.cfg.OIDCIssuer)
		if s.upstream.Enabled() {
			log.Printf("IdP access-token forwarding enabled for auth.scope %s; existing sign-ins need to sign out and in again", s.cfg.OIDCScope)
		} else if s.cfg.OIDCScope != "" {
			log.Print("auth.scope is set, but the OIDC client credentials are incomplete: no X-Forwarded-Access-Token is forwarded")
		}
		if err := httpsSrv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
			return
		}
		errs <- nil
	}()
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
			return
		}
		errs <- nil
	}()
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	_ = health.Shutdown(shutdownCtx)
	var shutdownErr error
	for _, srv := range servers {
		if serr := srv.Shutdown(shutdownCtx); serr != nil {
			shutdownErr = serr
		}
	}
	return shutdownErr
}

func healthMux() *http.ServeMux {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"ok":true}`)
	}
	mux.HandleFunc("GET /healthz", ok)
	mux.HandleFunc("GET /readyz", ok)
	return mux
}

func (s *Server) pollRoutes(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(routePollInterval):
		}
		if err := s.refreshRoutes(ctx); err != nil {
			log.Printf("route sync failed: %v", err)
		}
	}
}

// refreshRoutes rebuilds the host table from the route source. Only entries
// carrying a backend are this gateway's to serve — that is how the renderer
// says "this route points at me".
func (s *Server) refreshRoutes(ctx context.Context) error {
	return s.refreshRoutesAfter(ctx, 0)
}

func (s *Server) refreshRoutesAfter(ctx context.Context, minAge time.Duration) error {
	_, err, _ := s.refresh.Do("routes", func() (any, error) {
		s.mu.Lock()
		// Recheck inside the coalesced call: callers may have observed stale
		// data before another refresh finished and entered this function late.
		if time.Since(s.lastAttempt) < minAge {
			s.mu.Unlock()
			return nil, nil
		}
		s.lastAttempt = time.Now()
		s.mu.Unlock()
		list, err := s.source.list(ctx)
		if err != nil {
			// Cached membership is not authority after a failed policy read.
			// Keep the console reachable, but fail closed for app traffic.
			s.mu.Lock()
			s.oidcClients = nil
			s.machines = nil
			for host, routes := range s.routes {
				var system []route
				for _, r := range routes {
					if r.Space == "" && r.App == "" {
						system = append(system, r)
					}
				}
				if len(system) == 0 {
					delete(s.routes, host)
				} else {
					s.routes[host] = system
				}
			}
			s.mu.Unlock()
			return nil, err
		}
		table := map[string][]route{}
		machines := map[string]route{}
		machineHost := s.cfg.machineHost()
		for _, r := range list {
			switch {
			case r.Machine != "":
				// Machines share one address and are told apart by who is
				// signed in, so they are kept by owner. One that names
				// another address is not served anywhere: no hostname stands
				// for a single machine.
				if r.Host == machineHost {
					machines[r.Owner] = r
				}
			case r.Host == machineHost:
				// The machines' address is theirs alone. Whatever else claims
				// it — an app of a space that may take any hostname — is not
				// served there, with or without a machine running.
			default:
				table[r.Host] = append(table[r.Host], r)
			}
		}
		for host := range table {
			sort.Slice(table[host], func(i, j int) bool {
				return len(table[host][i].Path) > len(table[host][j].Path)
			})
		}
		clients, clientErr := s.syncOIDCClients(ctx, table)
		s.mu.Lock()
		s.routes = table
		s.machines = machines
		s.oidcClients = clients
		s.mu.Unlock()
		// A hostname that just appeared gets its certificate now, not on
		// its first visit — the deploy's announcement should be
		// immediately true.
		if s.warm != nil {
			hosts := slices.Collect(maps.Keys(table))
			if len(machines) > 0 {
				// Once for the installation, with its first machine — not
				// once per machine.
				hosts = append(hosts, machineHost)
			}
			for _, host := range hosts {
				if _, seen := s.warmed.LoadOrStore(host, true); !seen {
					go s.warm(host)
				}
			}
		}
		return nil, clientErr
	})
	return err
}

// lookup finds the most specific route for a request. On a miss it refreshes
// once (rate-limited) — a hostname deployed seconds ago must already work.
func (s *Server) lookup(ctx context.Context, host, path string) (route, bool) {
	if host != "" && host == s.cfg.machineHost() {
		return route{Host: host, Path: "/", Login: true, Analytics: config.AnalyticsOff, Personal: true}, true
	}
	if r, ok := s.tableLookup(host, path); ok {
		return r, true
	}
	s.mu.RLock()
	stale := time.Since(s.lastAttempt) > 2*time.Second
	s.mu.RUnlock()
	if stale {
		if err := s.refreshRoutesAfter(ctx, 2*time.Second); err == nil {
			return s.tableLookup(host, path)
		}
	}
	return route{}, false
}

// machineOf finds the machine of one signed-in person. Like lookup it
// refreshes once on a miss (rate-limited): a machine started seconds ago
// must already answer.
func (s *Server) machineOf(ctx context.Context, subject string) (route, bool) {
	find := func() (route, bool) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		r, ok := s.machines[subject]
		return r, ok && subject != ""
	}
	if r, ok := find(); ok {
		return r, true
	}
	s.mu.RLock()
	stale := time.Since(s.lastAttempt) > 2*time.Second
	s.mu.RUnlock()
	if stale {
		if err := s.refreshRoutesAfter(ctx, 2*time.Second); err == nil {
			return find()
		}
	}
	return route{}, false
}

// browserMachine is the route of the machine of one signed-in person where
// machines run in browsers. There is nothing to look up: the page that runs
// a machine, the disk image it boots and the relay for its connections are
// all donkey-server's, on the route the console already has — under a path
// of its own, so that nothing else of the API answers on the machines'
// address — and with the same sealed sign-in, so the server knows whose
// machine it is asked about.
func (s *Server) browserMachine(subject string) (route, bool) {
	api, ok := s.tableLookup(s.consoleHost(), "/")
	if !ok || api.Backend == nil || !api.Token || subject == "" {
		return route{}, false
	}
	return route{
		Host: s.cfg.machineHost(), Path: "/", Login: true, Analytics: config.AnalyticsOff,
		Backend: api.Backend, Token: true, Platform: api.Platform,
		Machine: config.MachineID(subject), Owner: subject,
		Browser: true, Prefix: config.BrowserMachineRoute,
	}, true
}

func (s *Server) tableLookup(host, path string) (route, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.routes[host] {
		if r.Path == "/" || path == r.Path || strings.HasPrefix(path, r.Path+"/") {
			return r, true
		}
	}
	return route{}, false
}

// requestHost is the hostname the browser is on, without any port —
// normalized the way the route table is keyed (and allowHost checks), so an
// uppercase or trailing-dot spelling doesn't handshake fine and then 404.
func requestHost(r *http.Request) string {
	h := r.Host
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}
