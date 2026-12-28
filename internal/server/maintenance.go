package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"time"

	"github.com/adrianliechti/donkey/internal/addons"
	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/pkg/runtime"
)

// Only the orchestrator observes maintenance conditions. Persisting their
// onset lets every gateway replica use the same deadline after a restart.
func (s *Server) maintenanceLoop(ctx context.Context) {
	store, ok := s.rt.(runtime.MaintenanceStore)
	if !ok {
		return
	}
	// Sweep once after a restart or a disable, then leave idle installations alone.
	cleared := false
	for {
		platform, err := s.rt.PlatformConfig(ctx)
		if err == nil {
			off := platform.GatewayMaintenance == (config.GatewayMaintenance{})
			if !off || !cleared {
				err = s.reconcileMaintenance(ctx, store, platform)
				cleared = off && err == nil
			}
		}
		if err != nil && !errors.Is(err, runtime.ErrPlatformNotFound) && ctx.Err() == nil {
			log.Printf("gateway maintenance: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}

func (s *Server) reconcileMaintenance(ctx context.Context, store runtime.MaintenanceStore, platform config.PlatformConfig) error {
	spaces, err := store.ListMaintenanceSpaces(ctx)
	if err != nil || len(spaces) == 0 {
		return err
	}
	rules := platform.GatewayMaintenance
	var apps map[runtime.AppRef]runtime.AppImage
	var appErr, policyErr error
	if rules.CriticalDays > 0 || rules.UnmaintainedDays > 0 {
		apps, appErr = store.ListAppImages(ctx)
	}
	bySpace := map[string]map[string]runtime.AppImage{}
	for ref, image := range apps {
		if bySpace[ref.Space] == nil {
			bySpace[ref.Space] = map[string]runtime.AppImage{}
		}
		bySpace[ref.Space][ref.App] = image
	}
	var violations map[string]bool
	if rules.NoncompliantDays > 0 && s.cfg.ServicePolicy != nil {
		violations, policyErr = s.maintenanceViolations(ctx, spaces)
	}
	now := time.Now()
	errs := []error{appErr, policyErr}
	for space, record := range spaces {
		if err := ctx.Err(); err != nil {
			return err
		}
		images := bySpace[space]
		if images == nil && appErr == nil {
			images = map[string]runtime.AppImage{}
		}
		violates, known := violations[space]
		if err := s.observeSpaceMaintenance(ctx, space, record, images, platform, now, violates, known || s.cfg.ServicePolicy == nil); err != nil && !errors.Is(err, runtime.ErrSpaceNotFound) {
			errs = append(errs, fmt.Errorf("%s: %w", space, err))
		}
	}
	return errors.Join(errs...)
}

// Absent decisions are unknown. A failed policy read never clears a confirmed violation.
func (s *Server) maintenanceViolations(ctx context.Context, spaces map[string]runtime.MaintenanceSpace) (map[string]bool, error) {
	var inventories map[string]runtime.ServiceInventory
	batch, canBatch := s.rt.(runtime.ServiceInventoryProvider)
	if canBatch {
		var err error
		inventories, err = batch.ListServiceInventories(ctx)
		if err != nil {
			return nil, err
		}
	}
	result := make(map[string]bool, len(spaces))
	var errs []error
	for space := range spaces {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		inv := inventories[space]
		if !canBatch {
			inv.Bindings, inv.Err = s.rt.ListServices(ctx, space, addons.AllOwners)
		}
		var reason string
		if inv.Err == nil {
			reason, inv.Err = runtime.EvaluateServicePolicy(ctx, s.cfg.ServicePolicy, space, inv.Bindings)
		}
		if inv.Err != nil {
			errs = append(errs, fmt.Errorf("%s service policy: %w", space, inv.Err))
			continue
		}
		result[space] = reason != ""
	}
	return result, errors.Join(errs...)
}

func (s *Server) observeSpaceMaintenance(ctx context.Context, space string, record runtime.MaintenanceSpace, apps map[string]runtime.AppImage, platform config.PlatformConfig, now time.Time, violates, policyKnown bool) error {
	if record.Err != nil {
		return record.Err
	}
	before := record.State
	rules := platform.GatewayMaintenance
	next := config.SpaceMaintenance{Apps: make(map[string]config.MaintenanceTimes)}
	// A failed workload list leaves existing observations in place.
	if apps == nil {
		apps = make(map[string]runtime.AppImage, len(before.Apps))
		for name := range before.Apps {
			apps[name] = runtime.AppImage{}
		}
	}
	for name, image := range apps {
		times := before.Apps[name]
		if rules.CriticalDays == 0 {
			times.CriticalSince = 0
		} else if scan := parseSecurity(image.Security); scan != nil {
			times.CriticalSince = conditionSince(times.CriticalSince, scan.Summary.Critical > 0, now)
		}
		if rules.UnmaintainedDays == 0 {
			times.UnmaintainedSince = 0
		} else if image.Image != "" {
			_, old := unmaintainedBuild(image.Image, platform.UnmaintainedAfter(), now)
			times.UnmaintainedSince = conditionSince(times.UnmaintainedSince, old, now)
		}
		if times != (config.MaintenanceTimes{}) {
			next.Apps[name] = times
		}
	}
	if rules.NoncompliantDays > 0 {
		next.NoncompliantSince = before.NoncompliantSince
		if policyKnown {
			next.NoncompliantSince = conditionSince(before.NoncompliantSince, violates, now)
		}
	}
	if next.NoncompliantSince == before.NoncompliantSince && maps.Equal(next.Apps, before.Apps) {
		return nil
	}
	// Serialize with space deletion. The store also checks the identity/version
	// captured by its bulk read before publishing the new record.
	mu := s.spaceLock(space)
	mu.RLock()
	defer mu.RUnlock()
	return record.Save(ctx, next)
}

func conditionSince(previous int64, active bool, now time.Time) int64 {
	if !active {
		return 0
	}
	if previous != 0 {
		return previous
	}
	return now.Unix()
}
