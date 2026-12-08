package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/adrianliechti/donkey/internal/config"
)

// The disk image of machines in browsers (machines.image with machines.kind:
// browser): one file, the read-only root every such machine boots —
// hack/Dockerfile.machine-disk builds it. A browser fetches it once and
// keeps it, and fetches it again when it changed.
//
// The setting names a file this process can read, or an http(s) address it
// fetches the file from, once, when it starts. The file is the image as the
// machine's kernel reads it, or that compressed with zstd, which is how it is
// kept and sent: the image is a gigabyte and more of toolchains, and a third
// of that compressed. A browser that takes zstd gets the file as it is; any
// other client gets it unpacked on the way.

// browserImageWindow is the largest zstd window a browser unpacks (RFC 9659).
// An image compressed with a larger one (zstd --long, --ultra) would be
// refused by the browser halfway through, so it is refused here, by name.
const browserImageWindow = 8 << 20

// browserImageFetchTimeout bounds fetching the image from its address.
const browserImageFetchTimeout = 30 * time.Minute

// zstdMagic begins a zstd frame.
var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// browserImageFile is the image as it is on this process's disk right now.
type browserImageFile struct {
	path string
	// version names the content: the browser keeps the image under it.
	version string
	// size is the image's size unpacked, or 0 where a compressed file does
	// not say; stored is the file's own.
	size    int64
	stored  int64
	zstd    bool
	modTime time.Time
}

// browserImageStore finds the image, and fetches it first where the setting
// names an address.
type browserImageStore struct {
	source string
	client *http.Client

	mu sync.Mutex
	// What was last seen of a local file, so it is read again only when it
	// changed.
	seen *browserImageFile
	// A fetched image: where it was put, what named it upstream, and what
	// came of fetching it.
	fetching bool
	fetched  *browserImageFile
	fetchErr error
	retry    time.Time
	progress func() (int64, int64)
}

func (s *Server) browserImage() *browserImageStore {
	s.browserImageOnce.Do(func() {
		s.browserImages = &browserImageStore{
			source: s.cfg.Machines.Image,
			// The image is fetched like everything else this process fetches
			// from outside: through the installation's proxy, if it has one.
			client: &http.Client{Timeout: browserImageFetchTimeout},
		}
	})
	return s.browserImages
}

// current is the image as it can be served now. While an image is still
// being fetched from its address it answers an error that says how far that
// is, and the page asks again.
func (b *browserImageStore) current(ctx context.Context) (*browserImageFile, error) {
	if !config.BrowserMachineImage(b.source) {
		return nil, fmt.Errorf("machines.image %q is not a disk image for machines in browsers", b.source)
	}
	if filepath.IsAbs(b.source) {
		return b.local(b.source, "")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.fetched != nil:
		return b.fetched, nil
	case b.fetching:
		done, total := b.progress()
		if total > 0 {
			return nil, fmt.Errorf("the machine image is being fetched: %d of %d MiB so far", done>>20, total>>20)
		}
		return nil, fmt.Errorf("the machine image is being fetched: %d MiB so far", done>>20)
	case b.fetchErr != nil && time.Now().Before(b.retry):
		return nil, b.fetchErr
	}
	b.fetching = true
	var done, total int64
	var count sync.Mutex
	b.progress = func() (int64, int64) {
		count.Lock()
		defer count.Unlock()
		return done, total
	}
	go func() {
		// Not the request's: the next one finds it done.
		ctx, cancel := context.WithTimeout(context.Background(), browserImageFetchTimeout)
		defer cancel()
		image, err := b.fetch(ctx, func(n, of int64) {
			count.Lock()
			done, total = n, of
			count.Unlock()
		})
		b.mu.Lock()
		defer b.mu.Unlock()
		b.fetching, b.fetched, b.fetchErr = false, image, err
		if err != nil {
			log.Printf("machines: the disk image could not be fetched from %s: %v", b.source, err)
			b.fetchErr = fmt.Errorf("the machine image could not be fetched: %v", err)
			b.retry = time.Now().Add(30 * time.Second)
		}
	}()
	return nil, errors.New("the machine image is being fetched")
}

// local describes the image file at path. named is what tells one version of
// a fetched image from the next; a local file is named by where it is, how
// large it is and when it was written.
func (b *browserImageStore) local(path, named string) (*browserImageFile, error) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("the machine image (machines.image) is not a file donkey-server can read: %s", b.source)
	}
	b.mu.Lock()
	seen := b.seen
	b.mu.Unlock()
	if named == "" && seen != nil && seen.path == path && seen.stored == info.Size() && seen.modTime.Equal(info.ModTime()) {
		return seen, nil
	}
	image := &browserImageFile{path: path, stored: info.Size(), modTime: info.ModTime()}
	own := named == ""
	if own {
		named = fmt.Sprintf("%s\x00%d\x00%d", path, info.Size(), info.ModTime().UnixNano())
	}
	sum := sha256.Sum256([]byte(named))
	image.version = hex.EncodeToString(sum[:8])

	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the machine image (machines.image) is not a file donkey-server can read: %s", b.source)
	}
	defer file.Close()
	head := make([]byte, zstd.HeaderMaxSize)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	if len(head) >= 4 && string(head[:4]) == string(zstdMagic) {
		var header zstd.Header
		if err := header.Decode(head); err != nil {
			return nil, fmt.Errorf("the machine image is not a zstd file a browser can read: %v", err)
		}
		if header.WindowSize > browserImageWindow {
			return nil, fmt.Errorf("the machine image was compressed with a %d MiB window, and browsers unpack 8 MiB at most: compress it without --long and --ultra", header.WindowSize>>20)
		}
		image.zstd = true
		if header.HasFCS {
			image.size = int64(header.FrameContentSize)
		}
	} else {
		image.size = info.Size()
	}
	if own {
		b.mu.Lock()
		b.seen = image
		b.mu.Unlock()
	}
	return image, nil
}

// fetch brings the image from its address to a file of this process's own.
func (b *browserImageStore) fetch(ctx context.Context, progress func(done, total int64)) (*browserImageFile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.source, nil)
	if err != nil {
		return nil, err
	}
	// The file as it is stored: a transfer coding would only be undone here.
	req.Header.Set("Accept-Encoding", "identity")
	res, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("its address answered %s", res.Status)
	}
	sum := sha256.Sum256([]byte(b.source))
	target := filepath.Join(os.TempDir(), "donkey-machine-image-"+hex.EncodeToString(sum[:8]))
	part, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+".*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(part.Name())
	defer part.Close()
	var done int64
	buf := make([]byte, 1<<20)
	for {
		n, rerr := res.Body.Read(buf)
		if n > 0 {
			if _, err := part.Write(buf[:n]); err != nil {
				return nil, err
			}
			done += int64(n)
			progress(done, res.ContentLength)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	if res.ContentLength >= 0 && done != res.ContentLength {
		return nil, fmt.Errorf("it ended after %d of %d bytes", done, res.ContentLength)
	}
	if err := part.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(part.Name(), target); err != nil {
		return nil, err
	}
	// What the address itself says about the content names the version, so
	// that every replica calls the same image the same.
	named := b.source + "\x00" + res.Header.Get("ETag") + "\x00" + res.Header.Get("Last-Modified") + "\x00" + strconv.FormatInt(done, 10)
	return b.local(target, named)
}

// handleBrowserMachineImage: GET /.donkey/vm/image?v=<version> — the disk
// image, as bytes the machine's kernel reads.
func (s *Server) handleBrowserMachineImage(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.browserMachine(w, r); !ok {
		return
	}
	image, err := s.browserImage().current(r.Context())
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, err)
		return
	}
	// The page asks for the version it was told about. Another replica may
	// hold another for a moment, while the installation is being updated.
	if want := r.URL.Query().Get("v"); want != "" && want != image.version {
		writeErr(w, http.StatusConflict, fmt.Errorf("the machine image changed — ask again"))
		return
	}
	file, err := os.Open(image.path)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, fmt.Errorf("the machine image can't be read"))
		return
	}
	defer file.Close()
	header := w.Header()
	header.Set("Content-Type", "application/octet-stream")
	// The browser keeps the image itself, where the machine reads it; a
	// second copy in its cache would be a gigabyte for nothing.
	header.Set("Cache-Control", "no-store")
	header.Set("ETag", `"`+image.version+`"`)
	switch {
	case !image.zstd:
		http.ServeContent(w, r, "", image.modTime, file)
	case acceptsEncoding(r, "zstd"):
		header.Set("Content-Encoding", "zstd")
		header.Set("Content-Length", strconv.FormatInt(image.stored, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, file)
		}
	default:
		decoder, err := zstd.NewReader(file, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(browserImageWindow))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		defer decoder.Close()
		if image.size > 0 {
			header.Set("Content-Length", strconv.FormatInt(image.size, 10))
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = io.Copy(w, decoder)
		}
	}
}
