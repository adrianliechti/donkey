// Package browservm is what a browser needs to run a machine itself
// (machines.kind: browser): the page donkey-server answers with on the
// machines' address, and the emulator that page boots the machine with.
//
// The emulator is roomette's browser SDK: a few scripts, the kernel and the
// guest CPU, both WebAssembly. They are another module's build output, so
// they are generated into roomette/ — `task machine-vm`, which the server's
// image build runs too — and embedded from there, the way the console's
// bundle is embedded from web/dist. A server built without them still
// builds and runs; it only has no machine to offer, and says so.
package browservm

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"mime"
	"path"
	"strconv"
	"strings"
	"sync"
)

//go:embed page
var page embed.FS

//go:embed all:roomette
var emulator embed.FS

// worker is the emulator's service worker, by its name among the assets.
const worker = "roomette/sw.js"

// Ready reports whether the emulator was built into this binary.
func Ready() bool {
	for _, name := range []string{"roomette/roomette.js", "roomette/roomette.wasm", "roomette/cpu.wasm", worker} {
		if _, err := fs.Stat(emulator, name); err != nil {
			return false
		}
	}
	return true
}

// Asset is one file as it is served.
type Asset struct {
	Type string
	// ETag names the content: the files change only with the binary.
	ETag string
	Data []byte
	// Gzip is the same content compressed, where that is worth sending.
	Gzip []byte
}

var (
	mu     sync.Mutex
	assets = map[string]*Asset{}
)

// Page is the page that runs a machine.
func Page() *Asset { return Open("index.html") }

// Worker is the service worker of the machines' address: the emulator's,
// told first what the address is. root is the machine's front door, which
// answers for the address itself — the agent expects to be at the root of
// its origin, as it is on a container machine's address. own is where the
// page that runs the machine and its files are, which stay donkey-server's;
// a window that asks for the machine while none runs is sent there. The
// machine's other ports get no addresses of their own: they are reached
// through the door, which is where a machine says who may see what.
//
// It is one script, not one that imports the other: the gateway lets a
// service worker's script come from one address only.
func Worker(root int, own string) *Asset {
	own = strings.TrimPrefix(own, "/")
	key := "\x00worker/" + strconv.Itoa(root) + "/" + own
	script := Open(worker)
	if script == nil {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if asset, ok := assets[key]; ok {
		return asset
	}
	prelude, _ := json.Marshal(map[string]any{"root": root, "own": []string{own}, "home": own, "ports": false})
	data := append([]byte("self.roomette = "+string(prelude)+";\n"), script.Data...)
	asset := pack(worker, data)
	assets[key] = asset
	return asset
}

// Open finds an asset by its name below the assets' address: the page's own
// files, and the emulator's under roomette/. It answers nil for a name that
// is none.
func Open(name string) *Asset {
	if name == "" || path.Clean(name) != name || strings.HasPrefix(name, ".") || strings.Contains(name, "/.") {
		return nil
	}
	mu.Lock()
	defer mu.Unlock()
	if asset, ok := assets[name]; ok {
		return asset
	}
	var data []byte
	var err error
	if strings.HasPrefix(name, "roomette/") {
		data, err = emulator.ReadFile(name)
	} else {
		data, err = page.ReadFile("page/" + name)
	}
	if err != nil {
		return nil
	}
	asset := pack(name, data)
	assets[name] = asset
	return asset
}

// pack makes the asset a file's content is served as.
func pack(name string, data []byte) *Asset {
	sum := sha256.Sum256(data)
	asset := &Asset{Type: contentType(name), ETag: `"` + hex.EncodeToString(sum[:12]) + `"`, Data: data}
	if len(data) > 1<<10 {
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		_, _ = zw.Write(data)
		_ = zw.Close()
		if buf.Len() < len(data)*9/10 {
			asset.Gzip = buf.Bytes()
		}
	}
	return asset
}

func contentType(name string) string {
	switch path.Ext(name) {
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".wasm":
		// What WebAssembly.compileStreaming insists on.
		return "application/wasm"
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".json":
		return "application/json"
	}
	if kind := mime.TypeByExtension(path.Ext(name)); kind != "" {
		return kind
	}
	return "application/octet-stream"
}
