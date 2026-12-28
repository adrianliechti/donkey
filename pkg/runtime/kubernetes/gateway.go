package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/adrianliechti/donkey/internal/config"
	rt "github.com/adrianliechti/donkey/pkg/runtime"
	"github.com/adrianliechti/donkey/pkg/runtime/kubernetes/manifests"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// GatewayAdapter confines all edge access to this installation's runtime.
type GatewayAdapter struct {
	Client    *Client
	Namespace string
	Placement manifests.Placement
}

func (g *GatewayAdapter) GatewaySnapshot(ctx context.Context) (rt.GatewaySnapshot, error) {
	cms, err := g.Client.ListGatewayConfigMaps(ctx)
	if err != nil {
		return rt.GatewaySnapshot{}, err
	}
	platform, err := g.gatewayPlatform(cms)
	if err != nil {
		return rt.GatewaySnapshot{}, err
	}
	snapshot := rt.GatewaySnapshot{Spaces: map[string]config.SpaceConfig{}, Platform: platform, Maintenance: map[string]config.SpaceMaintenance{}}
	enabled := platform.GatewayMaintenance != (config.GatewayMaintenance{})
	for _, cm := range cms {
		if cm.DeletionTimestamp != nil {
			continue
		}
		space := cm.Labels[manifests.LabelSpace]
		if cm.Labels[manifests.LabelRole] == manifests.RoleSpace && config.ValidName(space) && cm.Name == manifests.SpaceMarkerName(space) &&
			g.Client.requireOwnedObject("ConfigMap", cm.Namespace, cm.Name, cm.Labels, manifests.SpaceLabels(space)) == nil {
			// Older per-space manifests acquire the prefix on their next render.
			if g.Placement != (manifests.Placement{}) && cm.Namespace != g.Placement.Namespace(space) {
				continue
			}
			policy, err := decodeSpaceConfig(&cm)
			if err != nil {
				return rt.GatewaySnapshot{}, fmt.Errorf("space %s membership: %w", space, err)
			}
			snapshot.Spaces[space] = policy
			if raw := cm.Data[maintenanceKey]; enabled && raw != "" {
				var state config.SpaceMaintenance
				if err := json.Unmarshal([]byte(raw), &state); err != nil {
					return rt.GatewaySnapshot{}, fmt.Errorf("reading maintenance state for %s: %w", space, err)
				}
				snapshot.Maintenance[space] = state
			}
		}
		if record, ok := routeFromConfigMap(cm); ok && (!record.Token || cm.Namespace == g.Namespace) {
			snapshot.Routes = append(snapshot.Routes, record)
		}
	}
	return snapshot, nil
}

func routeFromConfigMap(cm corev1.ConfigMap) (config.GatewayRoute, bool) {
	settings, err := manifests.ReadRoute(&cm)
	if err != nil || settings.Host == "" || settings.Backend == "" {
		return config.GatewayRoute{}, false
	}
	target, err := url.Parse(settings.Backend)
	if err != nil || target.Host == "" || target.Scheme != "http" {
		return config.GatewayRoute{}, false
	}
	// Identity comes from ownership labels, never editable routing fields.
	space, app := cm.Labels[manifests.LabelSpace], cm.Labels[manifests.LabelApp]
	if machine := cm.Labels[manifests.LabelMachine]; machine != "" || settings.Machine != "" {
		// A machine's route is nobody's app: it names its machine in a label
		// that has to agree with the record, and admits one owner.
		if !config.ValidMachineID(machine) || settings.Machine != machine || settings.Owner == "" ||
			space != "" || app != "" || cm.Labels[manifests.LabelRole] != manifests.RoleMachineRoute {
			return config.GatewayRoute{}, false
		}
		return config.MachineRoute(machine, settings.Owner, settings.Host, settings.Backend), true
	}
	systemRoute := space == "" && app == "" &&
		cm.Labels[manifests.LabelRole] == manifests.SystemRole(manifests.ServerName) && settings.Token
	if (!config.ValidName(space) || !config.ValidName(app)) && !systemRoute {
		return config.GatewayRoute{}, false
	}
	settings.Space, settings.App = space, app
	settings.Token = systemRoute
	return settings, true
}

func (g *GatewayAdapter) gatewayPlatform(cms []corev1.ConfigMap) (config.PlatformConfig, error) {
	var platform config.PlatformConfig
	for _, cm := range cms {
		if cm.DeletionTimestamp != nil || cm.Namespace != g.Namespace || cm.Name != manifests.SystemConfigMapName ||
			g.Client.requireOwnedObject("ConfigMap", cm.Namespace, cm.Name, cm.Labels, manifests.SystemLabels(manifests.ServerName)) != nil {
			continue
		}
		raw := cm.Data[platformConfigKey]
		if raw == "" {
			raw = cm.Data["platform.json"]
		}
		if raw != "" {
			if err := config.DecodeYAML([]byte(raw), &platform); err != nil {
				return platform, err
			}
			return platform, platform.Validate()
		}
	}
	return platform, nil
}

const maintenanceKey = "gateway-maintenance.json"

func (r *Runtime) SpaceMaintenance(ctx context.Context, space string) (config.SpaceMaintenance, error) {
	var state config.SpaceMaintenance
	cm, err := r.spaceConfigMap(ctx, space)
	if err == nil && cm.Data[maintenanceKey] != "" {
		err = json.Unmarshal([]byte(cm.Data[maintenanceKey]), &state)
	}
	return state, err
}

func (r *Runtime) SetSpaceMaintenance(ctx context.Context, space string, state config.SpaceMaintenance) error {
	cm, err := r.spaceConfigMap(ctx, space)
	if err != nil {
		return err
	}
	return r.patchSpaceMaintenance(ctx, cm, state)
}

func (r *Runtime) ListMaintenanceSpaces(ctx context.Context) (map[string]rt.MaintenanceSpace, error) {
	markers, err := r.listSpaceMarkers(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]rt.MaintenanceSpace, len(markers))
	for space, cm := range markers {
		var record rt.MaintenanceSpace
		if cm == nil {
			// A legacy space has no published timers. Only migrate its marker
			// when a condition first needs saving. The next pass observes the
			// new marker's identity before writing any timestamps.
			record.Save = func(ctx context.Context, _ config.SpaceMaintenance) error {
				_, err := r.spaceConfigMap(ctx, space)
				if apierrors.IsNotFound(err) && !r.opts.Placement.Shared() {
					err = r.createSpaceConfig(ctx, space, config.SpaceConfig{Domains: []string{}})
					if apierrors.IsAlreadyExists(err) {
						return nil
					}
				}
				return err
			}
		} else {
			if raw := cm.Data[maintenanceKey]; raw != "" {
				record.Err = json.Unmarshal([]byte(raw), &record.State)
			}
			record.Save = func(ctx context.Context, state config.SpaceMaintenance) error {
				return r.patchSpaceMaintenance(ctx, cm, state)
			}
		}
		out[space] = record
	}
	return out, nil
}

func (r *Runtime) patchSpaceMaintenance(ctx context.Context, cm *corev1.ConfigMap, state config.SpaceMaintenance) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]string{"uid": string(cm.UID), "resourceVersion": cm.ResourceVersion},
		"data":     map[string]string{maintenanceKey: string(raw)},
	})
	if err != nil {
		return err
	}
	_, err = r.c.Clientset.CoreV1().ConfigMaps(cm.Namespace).Patch(ctx, cm.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "donkey-maintenance"})
	return err
}
