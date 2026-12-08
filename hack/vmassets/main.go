// Command vmassets writes the files a browser runs a machine with: roomette's
// browser SDK, its kernel and its guest CPU, into the folder donkey-server
// embeds them from (internal/browservm/roomette).
//
// It is a module of its own, so that the emulator — and the toolchain it is
// built with — is this command's dependency and not donkey's: nothing of it
// is linked into a donkey binary, only its output is embedded.
//
//	cd hack/vmassets && go run . -out ../../internal/browservm/roomette
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/adrianliechti/roomette/browser"
)

func main() {
	out := flag.String("out", "../../internal/browservm/roomette", "the folder to write the files into")
	flag.Parse()
	if err := run(*out); err != nil {
		fmt.Fprintln(os.Stderr, "vmassets:", err)
		os.Exit(1)
	}
}

func run(out string) error {
	assets, err := browser.Assets()
	if err != nil {
		return err
	}
	names := make([]string, 0, len(assets))
	for name := range assets {
		names = append(names, name)
	}
	sort.Strings(names)
	var total int
	for _, name := range names {
		target := filepath.Join(out, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, assets[name], 0o644); err != nil {
			return err
		}
		total += len(assets[name])
	}
	fmt.Printf("vmassets: %d files, %d MiB, in %s\n", len(names), total>>20, out)
	return nil
}
