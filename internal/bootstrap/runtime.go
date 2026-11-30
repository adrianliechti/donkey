// Package bootstrap wires server roles to the installed runtime at startup.
package bootstrap

import (
	"context"
	"fmt"
	"os"

	"github.com/adrianliechti/donkey/internal/server"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

// Backend opens only the capabilities each server role consumes.
type Backend interface {
	Gateway(stateDir string) runtime.GatewayBackend
	Bindings() (runtime.ProxyBindings, error)
	ControlPlane(ctx context.Context, cfg *server.Config, orchestrator bool) (runtime.Provider, error)
}

// OpenRuntime selects the installed backend once at process startup.
func OpenRuntime() (Backend, error) {
	switch name := os.Getenv("DONKEY_RUNTIME"); name {
	case "docker":
		return dockerBackend{}, nil
	case "", "kubernetes":
		return openKubernetes()
	default:
		return nil, fmt.Errorf("unknown DONKEY_RUNTIME %q (expected docker or kubernetes)", name)
	}
}
