package machine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/adrianliechti/donkey/internal/config"
)

// localDoor is the front door of a machine that runs in its owner's browser,
// before an agent that records what reaches it.
func localDoor(t *testing.T, agent http.HandlerFunc) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var seen []*http.Request
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Clone(r.Context()))
		if agent != nil {
			agent(w, r)
			return
		}
		_, _ = w.Write([]byte("agent"))
	}))
	t.Cleanup(backend.Close)
	upstream, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	guard := &Guard{
		Token: testToken, Host: testHost, Upstream: upstream,
		ControlToken: "the-control-credential",
		Control: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("control"))
		}),
		Reserved: []string{"3128"},
		Local:    "http://localhost:8080",
		Frames:   "https://console.example.com",
	}
	door := httptest.NewServer(guard.Handler())
	t.Cleanup(door.Close)
	return door, &seen
}

// A machine in a browser is on no network: what reaches its door comes from
// a page of the machine's own address, through that address's service
// worker. There is no gateway whose credential could be asked for — and none
// to say who may frame the machine's pages, which the door therefore says.
func TestGuardOfAMachineInABrowser(t *testing.T) {
	door, seen := localDoor(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'")
		_, _ = w.Write([]byte("agent"))
	})
	res := doorRequest(t, door, "GET", "/", nil)
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK || string(body) != "agent" || len(*seen) != 1 {
		t.Fatalf("status = %d %q, reached the agent %d times", res.StatusCode, body, len(*seen))
	}
	policies := res.Header.Values("Content-Security-Policy")
	if len(policies) != 2 || policies[0] != "default-src 'self'" || policies[1] != "frame-ancestors 'self' https://console.example.com" {
		t.Errorf("Content-Security-Policy = %q: the agent's own, and who may frame it", policies)
	}
	if res.Header.Get("X-Frame-Options") != "" {
		t.Error("X-Frame-Options was kept: the console could not show the machine")
	}

	// The service worker names the door's own loopback address on what it
	// sends; nothing else is a page of the machine's.
	for origin, want := range map[string]int{
		"http://localhost:8080":       http.StatusOK,
		"https://" + testHost:         http.StatusOK,
		"http://localhost:3000":       http.StatusForbidden,
		"http://127.0.0.1:8080":       http.StatusForbidden,
		"https://console.example.com": http.StatusForbidden,
		"https://evil.example.org":    http.StatusForbidden,
		"null":                        http.StatusForbidden,
	} {
		before := len(*seen)
		res := doorRequest(t, door, "POST", "/api/turn", map[string]string{"Origin": origin})
		if res.StatusCode != want || (len(*seen) != before) != (want == http.StatusOK) {
			t.Errorf("origin %s: %d, reached the agent = %v", origin, res.StatusCode, len(*seen) != before)
		}
	}
	// The agent sees its own loopback origin, as behind a gateway.
	if got := (*seen)[len(*seen)-1].Header.Get("Origin"); !strings.HasPrefix(got, "http://127.0.0.1:") {
		t.Errorf("the agent saw origin %q", got)
	}

	// What is donkey's own stays donkey's: the page presents the control
	// credential it was handed for this start, and nothing else opens it.
	if res := doorRequest(t, door, "GET", ControlPrefix+"workspace", nil); res.StatusCode != http.StatusForbidden {
		t.Errorf("control without its credential: %d", res.StatusCode)
	}
	if res := doorRequest(t, door, "GET", ControlPrefix+"workspace", map[string]string{config.MachineControlHeader: "the-control-credential"}); res.StatusCode != http.StatusOK {
		t.Errorf("control with its credential: %d", res.StatusCode)
	}
	// The machine's way out is not a page's to use.
	if res := doorRequest(t, door, "GET", PortPrefix+"3128/", nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("the proxy's port through the door: %d", res.StatusCode)
	}
}

// Without a console to name, the machine's pages frame each other and
// nothing else does.
func TestGuardFramePolicyWithoutAConsole(t *testing.T) {
	guard := &Guard{Local: "http://localhost:8080"}
	header := http.Header{"X-Frame-Options": {"SAMEORIGIN"}}
	guard.allowFrames(header)
	if got := header.Values("Content-Security-Policy"); len(got) != 1 || got[0] != "frame-ancestors 'self'" || header.Get("X-Frame-Options") != "" {
		t.Errorf("headers = %v", header)
	}
}

// Behind a gateway the door says nothing about frames: the gateway does.
func TestGuardLeavesFramesToTheGateway(t *testing.T) {
	door, _ := guarded(t)
	res := doorRequest(t, door, "GET", "/", map[string]string{config.MachineGuardHeader: testToken})
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Security-Policy") != "" {
		t.Errorf("status = %d, policy %q", res.StatusCode, res.Header.Get("Content-Security-Policy"))
	}
}
