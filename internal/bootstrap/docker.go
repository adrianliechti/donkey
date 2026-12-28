package bootstrap

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"time"

	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/server"
	"github.com/adrianliechti/donkey/pkg/runtime"
	"github.com/adrianliechti/donkey/pkg/runtime/docker"
)

type dockerBackend struct{}

func (dockerBackend) Gateway(stateDir string) runtime.GatewayBackend {
	return &docker.GatewayAdapter{StateDir: stateDir}
}

func (dockerBackend) Bindings() (runtime.ProxyBindings, error) {
	return docker.New(docker.Options{StateDir: os.Getenv("DONKEY_STATE_DIR")})
}

func (dockerBackend) ControlPlane(ctx context.Context, cfg *server.Config, orchestrator bool) (runtime.Provider, error) {
	dir := cmp.Or(os.Getenv("DONKEY_STATE_DIR"), config.DefaultStateDir)
	provider, err := docker.New(docker.Options{
		StateDir:        dir,
		Domain:          cfg.Domain,
		Registry:        cfg.Registry,
		PullRegistry:    os.Getenv("DONKEY_PULL_REGISTRY"),
		AddonImages:     cfg.AddonImages,
		CommonOfferings: cfg.CommonOfferings,
		ServicePolicy:   cfg.ServicePolicy,
		BusyboxImage:    cfg.BusyboxImage,
		TelemetryKey:    cfg.TelemetryKey,
	})
	if err != nil {
		return nil, err
	}
	if err := provider.SetProxyServices(cfg.ProxyServices); err != nil {
		return nil, fmt.Errorf("configuring proxy services: %w", err)
	}
	if !orchestrator {
		host := cmp.Or(os.Getenv("DONKEY_SERVER_HOST"), cfg.Domain)
		err := docker.WriteSystemRoute(dir, "console", docker.Route{
			Host: host, Path: "/", Backend: "http://donkey-server:8088", Login: true, Token: true,
		})
		if err != nil {
			return nil, err
		}
		// Restoring the control-plane containers' space networks is the API's job.
		go provider.ReconcileOwnNetworks(ctx, time.Minute)
		go provider.ReconcileProxyNetworks(ctx)
	}
	return provider, nil
}
