package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

// browserMachineGateway is a gateway of an installation whose machines run
// in their owners' browsers, and the backend standing in for donkey-server,
// which keeps every request that got through.
func browserMachineGateway(t *testing.T) (*Server, *[]*http.Request) {
	t.Helper()
	var seen []*http.Request
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Clone(context.Background()))
		w.Header().Set("X-Frame-Options", "DENY")
		_, _ = w.Write([]byte("server"))
	}))
	t.Cleanup(backend.Close)
	s := testServer()
	s.cfg.Domain = "example.com"
	s.cfg.BrowserMachines = true
	s.cfg.OIDCIssuer, s.cfg.OIDCClientID, s.cfg.OIDCClientSecret = "https://idp.example.com", "id", "secret"
	s.source = runtimeRoutes{source: &snapshotSource{snapshot: runtime.GatewaySnapshot{
		Routes: []config.GatewayRoute{
			{Host: "example.com", Path: "/", Backend: backend.URL, Login: true, Token: true},
		},
		Platform: config.PlatformConfig{Admins: config.AccessConfig{Users: []string{"root@example.com"}}},
	}}}
	if err := s.refreshRoutes(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, &seen
}

// Where machines run in browsers, the machines' address leads whoever is
// signed in to donkey-server — the page that runs a machine, its image and
// the relay for its connections — under a path of the server's that holds
// nothing else, and with the visitor's sealed sign-in, so the server knows
// whose machine it is asked about. Nobody gets there without signing in.
func TestBrowserMachineAddressLeadsToTheServer(t *testing.T) {
	s, seen := browserMachineGateway(t)
	rt := machinesRoute(t, s)

	w := httptest.NewRecorder()
	r := machineBrowser(t, s, testMachineOwner, "")
	r.URL.Path = config.BrowserMachineAssets + "info"
	r.Header.Set(config.MachineControlHeader, "from-a-browser")
	r.Header.Set(accessTokenHeader, "from-a-browser")
	s.serveRoute(w, r, rt)
	if w.Code != http.StatusOK || len(*seen) != 1 {
		t.Fatalf("status = %d, requests = %d (%s)", w.Code, len(*seen), strings.TrimSpace(w.Body.String()))
	}
	got := (*seen)[0]
	if want := config.BrowserMachineRoute + config.BrowserMachineAssets + "info"; got.URL.Path != want {
		t.Errorf("path = %q, want %q", got.URL.Path, want)
	}
	if got.Host != testMachineHost {
		t.Errorf("host = %q: the server answers for the machines' address only", got.Host)
	}
	if token := got.Header.Get(accessTokenHeader); token == "" || token == "from-a-browser" {
		t.Errorf("the server got no sign-in of the gateway's: %q", token)
	}
	// There is no machine behind this route to present a credential to, and
	// what only the control plane may say never comes from a browser.
	if got.Header.Get(config.MachineGuardHeader) != "" || got.Header.Get(config.MachineControlHeader) != "" {
		t.Errorf("machine credentials travelled on: %v", got.Header)
	}
	// The page is another origin than the console's, which may frame it.
	if csp := strings.Join(w.Header().Values("Content-Security-Policy"), ";"); !strings.Contains(csp, "frame-ancestors 'self' https://example.com") {
		t.Errorf("Content-Security-Policy = %q", csp)
	}
	if w.Header().Get("X-Frame-Options") != "" {
		t.Error("X-Frame-Options was kept: the console could not show the machine")
	}
	if !strings.Contains(strings.Join(w.Header().Values("Vary"), ","), "Cookie") {
		t.Errorf("Vary = %q", w.Header().Values("Vary"))
	}

	t.Run("anonymous", func(t *testing.T) {
		before := len(*seen)
		w := httptest.NewRecorder()
		s.serveRoute(w, machineRequest(t, "", "", nil), rt)
		if w.Code != http.StatusUnauthorized || len(*seen) != before {
			t.Fatalf("status = %d, reached the server = %v", w.Code, len(*seen) != before)
		}
	})

	// The prefix is where the request is kept: a path that would climb out
	// of it is not passed on.
	t.Run("a path that climbs", func(t *testing.T) {
		for _, path := range []string{"/../../spaces", "/.donkey/vm/../../../v1/spaces", "/a/./b", "//v1/spaces"} {
			before := len(*seen)
			w := httptest.NewRecorder()
			r := machineBrowser(t, s, testMachineOwner, testMachineID)
			r.URL.Path = path
			s.serveRoute(w, r, rt)
			if w.Code != http.StatusBadRequest || len(*seen) != before {
				t.Errorf("%s: status = %d, reached the server = %v", path, w.Code, len(*seen) != before)
			}
		}
	})
}

// A machine in a browser is reached through a service worker: the one script
// donkey-server serves for it. Nothing else on the address may become one —
// what a machine serves least of all.
func TestBrowserMachineAddressTakesOneServiceWorker(t *testing.T) {
	s, seen := browserMachineGateway(t)
	rt := machinesRoute(t, s)
	for path, want := range map[string]int{
		config.BrowserMachineWorker:                    http.StatusOK,
		config.BrowserMachineAssets + "roomette/sw.js": http.StatusForbidden,
		"/sw.js": http.StatusForbidden,
		"/":      http.StatusForbidden,
	} {
		before := len(*seen)
		r := machineBrowser(t, s, testMachineOwner, testMachineID)
		r.URL.Path = path
		r.Header.Set("Service-Worker", "script")
		w := httptest.NewRecorder()
		s.serveRoute(w, r, rt)
		if w.Code != want || (len(*seen) != before) != (want == http.StatusOK) {
			t.Errorf("%s: status = %d, want %d; reached the server = %v", path, w.Code, want, len(*seen) != before)
		}
	}
}

// The disk of a machine in a browser is part of what the browser stored for
// the machines' address. It is cleared for another person's machine like
// everything else there — and the note that says whose it is is written
// again whenever its owner opens a page, so that it does not run out, and
// the disk with it, while they keep coming back.
func TestBrowserMachineKeepsItsBrowser(t *testing.T) {
	s, _ := browserMachineGateway(t)
	rt := machinesRoute(t, s)
	id := config.MachineID(testMachineOwner)
	for name, tc := range map[string]struct {
		showed string
		page   bool
		clean  bool
		noted  bool
	}{
		"first visit":               {showed: "", page: true, clean: true, noted: true},
		"somebody else's was shown": {showed: "mfedcba9876543210", page: true, clean: true, noted: true},
		"a page of this machine":    {showed: id, page: true, clean: false, noted: true},
		"a request of its page":     {showed: id, page: false, clean: false, noted: false},
	} {
		t.Run(name, func(t *testing.T) {
			r := machineBrowser(t, s, testMachineOwner, tc.showed)
			r.URL.Path = config.BrowserMachineAssets
			if !tc.page {
				r.URL.Path += "info"
				r.Header.Set("Accept", "application/json")
			}
			w := httptest.NewRecorder()
			s.serveRoute(w, r, rt)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d", w.Code)
			}
			if got := w.Header().Get("Clear-Site-Data"); (got == `"storage"`) != tc.clean {
				t.Errorf("Clear-Site-Data = %q, clean = %v", got, tc.clean)
			}
			var note *http.Cookie
			for _, c := range w.Result().Cookies() {
				if c.Name == machineBrowserCookie {
					note = c
				}
			}
			if (note != nil) != tc.noted {
				t.Fatalf("note = %+v, want one = %v", note, tc.noted)
			}
			if note != nil && (note.Value != id || !note.HttpOnly || !note.Secure || note.MaxAge <= 0) {
				t.Errorf("note = %+v, want this machine's, kept from scripts, and lasting", note)
			}
		})
	}
}

// Without the console's route there is no server to lead to yet: the address
// says so instead of guessing one.
func TestBrowserMachineAddressWithoutAServer(t *testing.T) {
	s, seen := browserMachineGateway(t)
	source := s.source.(runtimeRoutes).source.(*snapshotSource)
	source.snapshot.Routes = nil
	if err := s.refreshRoutes(context.Background()); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.serveRoute(w, machineBrowser(t, s, testMachineOwner, ""), machinesRoute(t, s))
	if w.Code != http.StatusServiceUnavailable || len(*seen) != 0 {
		t.Fatalf("status = %d, requests = %d", w.Code, len(*seen))
	}
}
