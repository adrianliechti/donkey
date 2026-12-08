package server

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adrianliechti/donkey/internal/ai"
	"github.com/adrianliechti/donkey/internal/build"
	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/deployment"
	"github.com/adrianliechti/donkey/internal/history"
	"github.com/adrianliechti/donkey/internal/identity"
	"github.com/adrianliechti/donkey/internal/telemetry"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

type Server struct {
	cfg       *Config
	rt        runtime.Provider
	assistant ai.Assistant
	// scanner matches image inventories against the vulnerability database
	// kept on the data volume (see scan.go); the orchestrator is who scans.
	scanner *build.Scanner
	// plans holds what donkey read about an upload between review and deploy,
	// so the assistant answers once per app rather than once per screen. It
	// lives in donkey-orchestrator, which serves every plan route.
	plans     *planStore
	telemetry *telemetry.Client
	resources *telemetry.ResourceExporter
	// usage is how many people use each app, briefly cached for the
	// overview's popular insight (see insights.go).
	usage usageCache
	// history is every app's source as git. Only donkey-orchestrator, which
	// owns the data volume, has one; donkey-server forwards every route that
	// reads or writes it (see orchestrated).
	history        *history.Store
	deploymentOnce sync.Once
	deployments    *deployment.Store

	// deploying lets a terminating orchestrator finish in-flight deploys.
	deploying sync.WaitGroup
	// board is what the orchestrator is deploying now and finished lately,
	// for the console to show apps that do not exist yet (see deploys.go).
	board deployBoard
	// draining flips on SIGTERM: readiness fails and, in the orchestrator,
	// new deploys are refused.
	draining atomic.Bool
	// appLocks serializes deploys per app — two at once would interleave their
	// applies and race their rollout waits. Only donkey-orchestrator takes
	// them: everything that locks an app is routed there (see orchestrated).
	appLocks sync.Map
	// Space settings and deletion wait for deployments and other mutations
	// in that space. Different apps can still deploy concurrently.
	spaceLocks sync.Map
	// machineFolders is, per machine, the folder list this process last kept
	// with its disk — so a list that has not changed is not written again
	// every time the console asks for it (see rememberMachineFolders).
	machineFolders sync.Map
	// browserImages is the disk image of machines that run in browsers, and
	// browserConns how many connections each of them has open through this
	// process (see machine_browser_image.go, machine_browser_net.go).
	browserImageOnce sync.Once
	browserImages    *browserImageStore
	browserConns     sync.Map
	// system and nodes are what the runtime last said about the control
	// plane and its machines, kept for a moment (see system.go).
	system briefly[SystemResponse]
	nodes  briefly[NodesResponse]
	// inventory is every running app with what its records say, and facts
	// the per-app part of it that outlives one report. Only
	// donkey-orchestrator, which owns the records, fills them (see
	// inventory.go).
	inventory briefly[*fleetInventory]
	facts     factsCache
}

func (s *Server) deploymentStore() *deployment.Store {
	s.deploymentOnce.Do(func() {
		dir := ""
		if s.cfg.DataDir != "" {
			dir = filepath.Join(s.cfg.DataDir, "deployments")
		}
		s.deployments = &deployment.Store{Dir: dir}
	})
	return s.deployments
}

func New(cfg *Config, rt runtime.Provider) (*Server, error) {
	// A control plane without an assistant cannot read apps.
	assistant, err := ai.New(cfg.AIModel)
	if err != nil {
		return nil, err
	}
	// Configured is not the same as answering. Refusing to start leaves the
	// pod unready and out of rotation with the reason in its logs, which beats
	// accepting deploys it cannot carry out.
	if err := ai.Reachable(context.Background(), cfg.AIModel); err != nil {
		return nil, err
	}
	// A volume that cannot be written is a broken installation, not a reason
	// to deploy without the history it promises.
	var source *history.Store
	if cfg.DataDir != "" {
		if source, err = history.New(filepath.Join(cfg.DataDir, "source")); err != nil {
			return nil, err
		}
	}
	return &Server{
		cfg: cfg, rt: rt, assistant: assistant, scanner: newScanner(cfg), plans: newPlanStore(),
		telemetry: telemetry.NewClient(cfg.TelemetryURL, cfg.TelemetryKey),
		resources: telemetry.NewResourceExporter(cfg.TelemetryOTLPEndpoint, cfg.TelemetryKey),
		history:   source,
	}, nil
}

// lockApp serializes work on one app. The returned function releases it.
func (s *Server) lockApp(space, app string) func() {
	mu := s.appLock(space, app)
	mu.Lock()
	return mu.Unlock
}

func (s *Server) appLock(space, app string) *sync.Mutex {
	value, _ := s.appLocks.LoadOrStore(space+"/"+app, &sync.Mutex{})
	return value.(*sync.Mutex)
}

func (s *Server) spaceLock(space string) *sync.RWMutex {
	value, _ := s.spaceLocks.LoadOrStore(space, &sync.RWMutex{})
	return value.(*sync.RWMutex)
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	// healthz answers while stopping too — kubelet's liveness must not kill a
	// pod that is deliberately finishing its requests.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	// readyz fails as soon as the pod is stopping, so the Service sends new
	// requests to its replacement.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if s.draining.Load() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]bool{"ok": false})
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	// Ping is the cheap "server up, token good" check — doctor runs the
	// expensive dependency probes, login and preflights only need this.
	mux.Handle("GET /v1/ping", s.auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": Version})
	}))
	// Plans, deploys and the changes that have to wait for a deploy run in
	// donkey-orchestrator. They are authenticated here like every other call,
	// so an anonymous upload never travels further, and handed over with the
	// caller's token, which the orchestrator verifies again before it
	// authorizes the space the upload actually names.
	forward := s.orchestratorForwarder()
	for _, route := range s.orchestrated() {
		mux.Handle(route.pattern, s.auth(forward.ServeHTTP))
	}
	// Apps live in a space, so their address does too.
	mux.Handle("GET /v1/apps", s.auth(s.handleListApps))
	mux.Handle("GET /v1/fleet", s.auth(s.handleFleet))
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/status", s.auth(s.handleStatus))
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/logs", s.auth(s.handleLogs))
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/env", s.auth(s.handleGetEnv))
	// How the app is reached (exposure, domain), changeable without a deploy.
	// Changing it takes the app's deploy lock, so the change is orchestrated.
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/network", s.auth(s.handleGetNetwork))
	mux.Handle("POST /v1/spaces/{space}/apps/{app}/diagnose", s.auth(s.handleDiagnose))
	mux.Handle("GET /v1/spaces", s.auth(s.handleListSpaces))
	mux.Handle("GET /v1/spaces/{space}/settings", s.auth(s.handleGetSpaceConfig))
	mux.Handle("GET /v1/platform/settings", s.auth(s.handleGetPlatformConfig))
	mux.Handle("PUT /v1/platform/settings", s.auth(s.handlePutPlatformConfig))
	mux.Handle("GET /v1/spaces/{space}/traffic", s.auth(s.handleTraffic))
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/traffic", s.auth(s.handleTraffic))
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/resources", s.auth(s.handleResources))
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/analytics", s.auth(s.handleAnalytics))
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/analytics/live", s.auth(s.handleAnalyticsLive))
	// The service catalog, and the services of a space. Containers with safe
	// names (services, databases, tables, buckets) live in the path; leaf
	// items with arbitrary names (object keys, row keys) ride in query/body.
	mux.Handle("GET /v1/catalog", s.auth(s.handleCatalog))
	mux.Handle("GET /v1/spaces/{space}/catalog", s.auth(s.handleCatalog))
	// Creating and removing a service is orchestrated, like connecting one.
	mux.Handle("GET /v1/spaces/{space}/services", s.auth(s.handleListSpaceServices))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/binding", s.auth(s.handleServiceBinding))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/http/request", s.auth(s.handleServiceHTTPRequest))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/tunnel", s.auth(s.handleServiceTunnel))
	mux.Handle("/v1/spaces/{space}/services/{service}/tunnel/{path...}", s.auth(s.handleServiceHTTPTunnel))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/ai/models", s.auth(s.handleServiceAI))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/ai/chat/completions", s.auth(s.handleServiceAI))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/exa/search", s.auth(s.handleServiceExa))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/exa/contents", s.auth(s.handleServiceExa))
	// The file browser, for services that speak S3 or WebDAV.
	mux.Handle("GET /v1/spaces/{space}/services/{service}/buckets", s.auth(s.handleFileContainers))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/buckets", s.auth(s.handleFileCreateContainer))
	mux.Handle("DELETE /v1/spaces/{space}/services/{service}/buckets/{bucket}", s.auth(s.handleFileDeleteContainer))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/buckets/{bucket}/objects", s.auth(s.handleFileList))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/buckets/{bucket}/objects", s.auth(s.handleFileUpload))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/buckets/{bucket}/objects/download", s.auth(s.handleFileDownload))
	mux.Handle("DELETE /v1/spaces/{space}/services/{service}/buckets/{bucket}/objects", s.auth(s.handleFileDelete))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/buckets/{bucket}/objects/info", s.auth(s.handleFileInfo))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/buckets/{bucket}/objects/delete", s.auth(s.handleFileDeleteMany))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/buckets/{bucket}/folders", s.auth(s.handleFileCreateFolder))
	// Address books and calendars, for services that speak CardDAV or
	// CalDAV. Their keys are paths, so they ride in the query.
	mux.Handle("GET /v1/spaces/{space}/services/{service}/addressbooks", s.auth(s.handleAddressBooks))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/contacts", s.auth(s.handleContacts))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/contacts/item", s.auth(s.handleContact))
	mux.Handle("DELETE /v1/spaces/{space}/services/{service}/contacts/item", s.auth(s.handleDeleteContact))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/calendars", s.auth(s.handleCalendars))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/events", s.auth(s.handleEvents))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/events/item", s.auth(s.handleEvent))
	mux.Handle("DELETE /v1/spaces/{space}/services/{service}/events/item", s.auth(s.handleDeleteEvent))
	// The database browser, for services that speak SQL. Schema is a query
	// detail (default public) — most users never touch it.
	mux.Handle("GET /v1/spaces/{space}/services/{service}/databases", s.auth(s.handleDbDatabases))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/databases", s.auth(s.handleDbCreateDatabase))
	mux.Handle("DELETE /v1/spaces/{space}/services/{service}/databases/{db}", s.auth(s.handleDbDropDatabase))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/databases/{db}/schemas", s.auth(s.handleDbSchemas))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/databases/{db}/tables", s.auth(s.handleDbTables))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/databases/{db}/tables/{table}", s.auth(s.handleDbTable))
	mux.Handle("DELETE /v1/spaces/{space}/services/{service}/databases/{db}/tables/{table}", s.auth(s.handleDbDropTable))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/databases/{db}/tables/{table}/rows", s.auth(s.handleDbRows))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/databases/{db}/tables/{table}/rows", s.auth(s.handleDbInsertRow))
	mux.Handle("PUT /v1/spaces/{space}/services/{service}/databases/{db}/tables/{table}/rows", s.auth(s.handleDbUpdateRow))
	mux.Handle("DELETE /v1/spaces/{space}/services/{service}/databases/{db}/tables/{table}/rows", s.auth(s.handleDbDeleteRow))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/databases/{db}/query", s.auth(s.handleDbQuery))
	// SQL without an explicit database uses the service's configured default.
	mux.Handle("POST /v1/spaces/{space}/services/{service}/query", s.auth(s.handleDbQuery))
	// Redis keys stay behind the same admin session as the database browser.
	mux.Handle("GET /v1/spaces/{space}/services/{service}/keys", s.auth(s.handleRedisKeys))
	mux.Handle("POST /v1/spaces/{space}/services/{service}/keys", s.auth(s.handleRedisSave))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/keys/value", s.auth(s.handleRedisValue))
	mux.Handle("PUT /v1/spaces/{space}/services/{service}/keys/value", s.auth(s.handleRedisSave))
	mux.Handle("DELETE /v1/spaces/{space}/services/{service}/keys/value", s.auth(s.handleRedisDelete))
	mux.Handle("PATCH /v1/spaces/{space}/services/{service}/keys/value", s.auth(s.handleRedisChange))
	mux.Handle("GET /v1/spaces/{space}/services/{service}/keys/databases", s.auth(s.handleRedisDatabases))
	// The services an app is connected to.
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/services", s.auth(s.handleListAppServices))
	// The app's disk: browse, upload, download, rename, remove.
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/files", s.auth(s.handleListFiles))
	mux.Handle("GET /v1/spaces/{space}/apps/{app}/files/download", s.auth(s.handleReadFile))
	mux.Handle("PUT /v1/spaces/{space}/apps/{app}/files", s.auth(s.handleWriteFile))
	mux.Handle("POST /v1/spaces/{space}/apps/{app}/files", s.auth(s.handleWriteFile))
	mux.Handle("DELETE /v1/spaces/{space}/apps/{app}/files", s.auth(s.handleDeleteFile))
	mux.Handle("POST /v1/spaces/{space}/apps/{app}/files/move", s.auth(s.handleMoveFile))
	mux.Handle("POST /v1/spaces/{space}/apps/{app}/files/folder", s.auth(s.handleMakeFolder))
	// The caller's own machine. Starting, stopping and deleting it are
	// orchestrated: a start can outlive the request that asked for it.
	mux.Handle("GET /v1/machine", s.auth(s.handleGetMachine))
	mux.Handle("GET /v1/machine/logs", s.auth(s.handleMachineLogs))
	// Its folders are the machine's to answer for; this process only asks.
	mux.Handle("GET /v1/machine/workspace", s.auth(s.handleMachineWorkspace))
	mux.Handle("POST /v1/machine/workspace", s.auth(s.handleOpenMachineFolder))
	// Where machines run in browsers, the gateway leads the machines' own
	// address here: the page that runs one, its disk image and the relay for
	// its connections (machine_browser.go).
	mux.Handle(config.BrowserMachineRoute+"/", s.auth(s.handleBrowserMachine))
	mux.Handle("GET /v1/doctor", s.auth(s.handleDoctor))
	// What donkey runs on and donkey itself, as the runtime describes them.
	mux.Handle("GET /v1/system", s.auth(s.handleSystem))
	mux.Handle("GET /v1/nodes", s.auth(s.handleNodes))
	// Package installs on developer machines (`donkey packages`), forwarded
	// to the mirror builds use — see packages.go for who is admitted.
	mux.Handle("GET "+packagesRoutePrefix+"/{path...}", s.packagesHandler())
	// Everything else is the admin console.
	frames := ""
	if s.cfg.Machines.Enabled() {
		frames = s.cfg.Scheme() + "://" + config.MachineHost(s.cfg.Domain)
	}
	mux.Handle("/", uiHandler(frames))

	// Browser-side CSRF protection (Go's Fetch-metadata checks). This is
	// load-bearing: the console rides the gateway's OIDC cookie, which the
	// browser attaches to any request — including one a hostile page makes.
	// These checks refuse the cross-site ones. Non-browser clients send
	// neither Sec-Fetch-Site nor Origin and are unaffected, so the CLI is
	// untouched.
	return http.NewCrossOriginProtection().Handler(mux)
}

// shutdownGrace bounds how long a stopping donkey-server keeps answering the
// requests it already has. Nothing here outlives a request any more: a
// deploy stream cut short keeps building in donkey-orchestrator, and the CLI
// and console both fall back to following the app's status. So an upgrade
// replaces the API in seconds instead of waiting for somebody's build; the
// Deployment's terminationGracePeriodSeconds is sized to match.
const shutdownGrace = 15 * time.Second

// Run serves the API and console until the process is asked to stop, then
// takes itself out of rotation and closes what is still open.
func (s *Server) Run(ctx context.Context) error {
	srv := &http.Server{
		Addr:    s.cfg.Listen,
		Handler: s.routes(),
		// Deploy and log streams run for minutes, so no global write timeout
		// — but headers must arrive promptly (slowloris protection).
		ReadHeaderTimeout: 10 * time.Second,
	}

	errs := make(chan error, 1)
	go func() {
		log.Printf("donkey-server %s listening on %s (domain *.%s)", Version, s.cfg.Listen, s.cfg.Domain)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
			return
		}
		errs <- nil
	}()
	go s.resourceTelemetryLoop(ctx)

	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
	}

	// readyz fails from here on, so the rolling update's new pod takes the
	// traffic while this one finishes the short requests it has.
	s.draining.Store(true)
	log.Printf("donkey-server stopping: closing open requests within %s (deploys carry on in donkey-orchestrator)", shutdownGrace)
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownGrace)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if errors.Is(err, context.DeadlineExceeded) {
		// Log follows and relayed deploy streams never end on their own;
		// their clients reconnect to the replacement.
		return srv.Close()
	}
	return err
}

// auth is who may call the API: a sealed token, verified here, checked
// against the platform and space roles. The browser console's rides in
// X-Access-Token, minted per request by the gateway from the login session;
// the CLI's rides as Authorization: Bearer, through the gateway or a
// port-forward alike. An identity header is just a header: anything in the
// cluster can type one, and app pods legitimately reach this Service (the
// AI proxy), so presence must never be authorization.
func (s *Server) auth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token := callerToken(r); token != "" {
			if id, err := identity.VerifyToken(s.cfg.SessionKey, token); err == nil {
				settings, err := s.loadPlatformConfig(r.Context(), id)
				if err != nil {
					writeErr(w, http.StatusBadGateway, err)
					return
				}
				ctx := context.WithValue(r.Context(), identityContextKey{}, id)
				r = r.WithContext(context.WithValue(ctx, platformContextKey{}, settings))
				if s.authorizeRoute(w, r) {
					// A tunnel's requests are the service's, not changes to apps.
					if r.Method != http.MethodGet && r.Method != http.MethodHead && !strings.Contains(r.Pattern, "/tunnel/") {
						if provider, ok := s.rt.(runtime.AppSummaryProvider); ok {
							defer provider.InvalidateAppSummaries()
						}
					}
					next(w, r)
				}
				return
			}
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not signed in — run `donkey login`"})
	})
}

// callerToken is the sealed token a request carries: the console's in
// X-Access-Token, the CLI's as a Bearer. auth decides whether it is any good.
func callerToken(r *http.Request) string {
	if token := r.Header.Get("X-Access-Token"); token != "" {
		return token
	}
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	if errors.Is(err, errSpaceForbidden) {
		status = http.StatusForbidden
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
