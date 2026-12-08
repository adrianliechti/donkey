package browservm

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"testing"
)

// The page is served with everything it loads, from one place: what it
// names is there, and nothing beside the files is handed out.
func TestPageAndItsFiles(t *testing.T) {
	page := Page()
	if page == nil || !strings.HasPrefix(page.Type, "text/html") || page.ETag == "" {
		t.Fatalf("page = %+v", page)
	}
	// The page lives at /.donkey/vm/ (config.BrowserMachineAssets), and
	// names its files from the root: the machine's own pages are served on
	// the same address.
	for _, ref := range regexp.MustCompile(`(?:href|src)="([^"]+)"`).FindAllStringSubmatch(string(page.Data), -1) {
		name, ok := strings.CutPrefix(ref[1], "/.donkey/vm/")
		if !ok {
			t.Errorf("the page names %q, which is not one of its own files", ref[1])
			continue
		}
		if Open(name) == nil {
			t.Errorf("the page names %q, which is not there", ref[1])
		}
	}
	script := Open("machine.js")
	if script == nil || !strings.HasPrefix(script.Type, "text/javascript") {
		t.Fatalf("machine.js = %+v", script)
	}
	if script.Gzip != nil {
		zr, err := gzip.NewReader(bytes.NewReader(script.Gzip))
		if err != nil {
			t.Fatal(err)
		}
		plain, _ := io.ReadAll(zr)
		if !bytes.Equal(plain, script.Data) {
			t.Error("the compressed script is another script")
		}
	}
	if again := Open("machine.js"); again != script {
		t.Error("an asset is read again each time")
	}
	for _, name := range []string{"", ".", "..", "../browservm.go", "page/index.html", ".gitignore", "roomette/.gitkeep", "roomette/../index.html", "/index.html", "nothing"} {
		if Open(name) != nil {
			t.Errorf("%q is served", name)
		}
	}
}

// The service worker is the emulator's, told first that the machines'
// address is the machine's front door and which part of it stays the page's.
func TestWorker(t *testing.T) {
	if !Ready() {
		if Worker(8080, "/.donkey/vm/") != nil {
			t.Error("a worker without the emulator")
		}
		t.Skip("the emulator is not built into this binary (task machine-vm)")
	}
	asset := Worker(8080, "/.donkey/vm/")
	if asset == nil || !strings.HasPrefix(asset.Type, "text/javascript") {
		t.Fatalf("worker = %+v", asset)
	}
	first, rest, _ := strings.Cut(string(asset.Data), "\n")
	settings, ok := strings.CutPrefix(strings.TrimSuffix(first, ";"), "self.roomette = ")
	if !ok {
		t.Fatalf("the worker begins with %q", first)
	}
	var said struct {
		Root  int      `json:"root"`
		Own   []string `json:"own"`
		Home  string   `json:"home"`
		Ports *bool    `json:"ports"`
	}
	if err := json.Unmarshal([]byte(settings), &said); err != nil {
		t.Fatalf("%q: %v", settings, err)
	}
	if said.Root != 8080 || len(said.Own) != 1 || said.Own[0] != ".donkey/vm/" || said.Home != ".donkey/vm/" || said.Ports == nil || *said.Ports {
		t.Errorf("settings = %s", settings)
	}
	if rest != string(Open(worker).Data) {
		t.Error("what follows is not the emulator's service worker")
	}
	// The emulator's reads what it is told: a build that does not know
	// these settings would serve the machine under port/N/ only.
	for _, word := range []string{"self.roomette", "CONFIG.root", "CONFIG.own", "CONFIG.home", "CONFIG.ports"} {
		if !strings.Contains(rest, word) {
			t.Errorf("the emulator's service worker does not read %s", word)
		}
	}
}
