package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/storage"
	rt "github.com/adrianliechti/donkey/pkg/runtime"
	"golang.org/x/crypto/acme/autocert"
)

type GatewayAdapter struct{ StateDir string }

func (g *GatewayAdapter) GatewaySnapshot(ctx context.Context) (rt.GatewaySnapshot, error) {
	routes, err := ReadRoutes(g.StateDir)
	if err != nil {
		return rt.GatewaySnapshot{}, err
	}
	spaces, platform, err := ReadGatewayPolicies(g.StateDir)
	if err != nil {
		return rt.GatewaySnapshot{}, err
	}
	snapshot := rt.GatewaySnapshot{Routes: routes, Spaces: spaces, Platform: platform, Maintenance: map[string]config.SpaceMaintenance{}}
	if platform.GatewayMaintenance != (config.GatewayMaintenance{}) {
		for space := range spaces {
			state, err := (state{dir: g.StateDir}).spaceMaintenance(space)
			if err != nil {
				return rt.GatewaySnapshot{}, err
			}
			snapshot.Maintenance[space] = state
		}
	}
	return snapshot, nil
}

func (g *GatewayAdapter) PrepareGateway(context.Context) error { return nil }

func (g *GatewayAdapter) GatewayCertificateCache() autocert.Cache {
	return autocert.DirCache(filepath.Join(g.StateDir, "certs"))
}

func (g *GatewayAdapter) GatewayCA(ctx context.Context, create func() ([]byte, []byte, error)) ([]byte, []byte, error) {
	dir := filepath.Join(g.StateDir, "ca")
	store := &storage.File{Path: filepath.Join(dir, "ca.json")}
	var pair rt.GatewayCertificate
	err := store.Update(ctx, func(raw []byte) ([]byte, error) {
		if len(raw) != 0 {
			if err := json.Unmarshal(raw, &pair); err != nil {
				return nil, err
			}
			if len(pair.Certificate) == 0 || len(pair.PrivateKey) == 0 {
				return nil, fmt.Errorf("incomplete stored CA")
			}
			return raw, nil
		}
		// Preserve the CA already trusted by installations using the old pair.
		cert, err := os.ReadFile(filepath.Join(dir, "ca.crt"))
		if err == nil {
			key, err := os.ReadFile(filepath.Join(dir, "ca.key"))
			if err != nil {
				return nil, err
			}
			pair.Certificate, pair.PrivateKey = cert, key
		} else if errors.Is(err, os.ErrNotExist) {
			pair.Certificate, pair.PrivateKey, err = create()
			if err != nil {
				return nil, err
			}
		} else {
			return nil, err
		}
		return json.Marshal(pair)
	})
	if err != nil {
		return nil, nil, err
	}
	// Keep the operator's existing CA export paths available.
	for name, data := range map[string][]byte{"ca.crt": pair.Certificate, "ca.key": pair.PrivateKey} {
		if err := (&storage.File{Path: filepath.Join(dir, name)}).Update(ctx, func([]byte) ([]byte, error) { return data, nil }); err != nil {
			return nil, nil, err
		}
	}
	return pair.Certificate, pair.PrivateKey, nil
}

var _ rt.GatewayBackend = (*GatewayAdapter)(nil)

func (s state) spaceMaintenance(space string) (config.SpaceMaintenance, error) {
	var state config.SpaceMaintenance
	_, err := s.readRecord(&state, "spaces", space, "gateway-maintenance")
	return state, err
}

func (r *Runtime) SpaceMaintenance(ctx context.Context, space string) (config.SpaceMaintenance, error) {
	ok, err := r.state.exists("spaces", space, "config")
	if err != nil {
		return config.SpaceMaintenance{}, err
	}
	if !ok {
		return config.SpaceMaintenance{}, rt.ErrSpaceNotFound
	}
	return r.state.spaceMaintenance(space)
}

func (r *Runtime) SetSpaceMaintenance(ctx context.Context, space string, state config.SpaceMaintenance) error {
	return r.state.writeRecord(state, "spaces", space, "gateway-maintenance")
}

func (r *Runtime) ListMaintenanceSpaces(ctx context.Context) (map[string]rt.MaintenanceSpace, error) {
	spaces, err := r.ListSpaces(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]rt.MaintenanceSpace, len(spaces))
	for _, space := range spaces {
		path := r.state.path("spaces", space)
		dir, err := os.Stat(path)
		record := rt.MaintenanceSpace{Err: err}
		if err == nil {
			record.State, record.Err = r.SpaceMaintenance(ctx, space)
			record.Save = func(ctx context.Context, next config.SpaceMaintenance) error {
				current, err := os.Stat(path)
				if err != nil {
					return err
				}
				if !os.SameFile(dir, current) {
					return rt.ErrSpaceNotFound
				}
				return r.SetSpaceMaintenance(ctx, space, next)
			}
		}
		out[space] = record
	}
	return out, nil
}
