package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	_ "github.com/duckdb/duckdb-go/v2"

	"github.com/adrianliechti/donkey/internal/addons"
	"github.com/adrianliechti/donkey/internal/aiproxy"
	"github.com/adrianliechti/donkey/internal/bootstrap"
	"github.com/adrianliechti/donkey/internal/gateway"
	"github.com/adrianliechti/donkey/internal/packages"
	"github.com/adrianliechti/donkey/internal/server"
	"github.com/adrianliechti/donkey/internal/serviceproxy"
	"github.com/adrianliechti/donkey/internal/storage"
	"github.com/adrianliechti/donkey/internal/telemetry"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	var role string
	if len(os.Args) > 1 {
		role = os.Args[1]
	}
	if err := run(ctx, role); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// Each role runs in a separate process with its own credentials and lifecycle.
func run(ctx context.Context, role string) error {
	switch role {
	case "packages":
		cfg, err := packages.ConfigFromEnv()
		if err != nil {
			return fmt.Errorf("configuration error: %w", err)
		}
		return packages.Run(ctx, cfg)
	case "telemetry":
		cfg, err := telemetry.ConfigFromEnv()
		if err != nil {
			return fmt.Errorf("configuration error: %w", err)
		}
		return telemetry.Run(ctx, cfg)
	}

	backend, err := bootstrap.OpenRuntime()
	if err != nil {
		return fmt.Errorf("opening runtime: %w", err)
	}
	switch role {
	case "gateway":
		cfg, err := gateway.FromEnv()
		if err != nil {
			return fmt.Errorf("configuration error: %w", err)
		}
		gw, err := gateway.New(cfg, backend.Gateway(cfg.StateDir), &storage.File{Path: filepath.Join(cfg.StateDir, "oidc", "state.json")})
		if err != nil {
			return fmt.Errorf("starting gateway: %w", err)
		}
		return gw.Run(ctx)
	case "ai":
		cfg, err := aiproxy.ConfigFromEnv()
		if err != nil {
			return fmt.Errorf("configuration error: %w", err)
		}
		bindings, err := backend.Bindings()
		if err != nil {
			return fmt.Errorf("opening AI proxy bindings: %w", err)
		}
		return aiproxy.Run(ctx, cfg, bindings.AIProxyTokens)
	case "proxy":
		cfg, err := serviceproxy.FromEnv()
		if err != nil {
			return fmt.Errorf("configuration error: %w", err)
		}
		bindings, err := backend.Bindings()
		if err != nil {
			return fmt.Errorf("opening service proxy bindings: %w", err)
		}
		return serviceproxy.Run(ctx, cfg, bindings.ServiceProxyAccess, bindings.ServiceProxySpaceAccess)
	default:
		return runControlPlane(ctx, backend, role == "orchestrator")
	}
}

func runControlPlane(ctx context.Context, backend bootstrap.Backend, orchestrator bool) error {
	cfg, err := server.FromEnv()
	if err != nil {
		return fmt.Errorf("configuration error: %w", err)
	}
	if orchestrator && os.Getenv("DONKEY_LISTEN") == "" {
		cfg.Listen = ":8087"
	}
	closeProxyServices, err := addons.RegisterProxyServices(cfg.ProxyServices)
	if err != nil {
		return fmt.Errorf("proxy configuration error: %w", err)
	}
	defer closeProxyServices()
	closePlugins, err := addons.ConnectPlugins(cfg.AddonPlugins)
	if err != nil {
		return fmt.Errorf("addon plugin startup error: %w", err)
	}
	defer closePlugins()

	provider, err := backend.ControlPlane(ctx, cfg, orchestrator)
	if err != nil {
		return fmt.Errorf("opening control plane runtime: %w", err)
	}
	// Only the single orchestrator migrates state before accepting mutations.
	if orchestrator {
		if cfg.DataDir == "" {
			return fmt.Errorf("donkey-orchestrator needs its data volume: DONKEY_DATA_DIR is not set")
		}
		if err := provider.EnsureSpaceConfigs(ctx); err != nil {
			return fmt.Errorf("migrating space settings: %w", err)
		}
		if err := runtime.ReconcileAccess(ctx, provider, ""); err != nil {
			return fmt.Errorf("reconciling space access: %w", err)
		}
	}
	srv, err := server.New(cfg, provider)
	if err != nil {
		return fmt.Errorf("startup error: %w", err)
	}
	if orchestrator {
		return srv.RunOrchestrator(ctx)
	}
	return srv.Run(ctx)
}
