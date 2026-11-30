package bootstrap

import (
	"cmp"
	"context"
	"os"
	"strconv"
	"strings"

	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/server"
	"github.com/adrianliechti/donkey/pkg/runtime"
	"github.com/adrianliechti/donkey/pkg/runtime/kubernetes"
	"github.com/adrianliechti/donkey/pkg/runtime/kubernetes/manifests"
)

type kubernetesBackend struct {
	client    *kubernetes.Client
	namespace string
	placement manifests.Placement
}

func openKubernetes() (Backend, error) {
	client, err := kubernetes.NewInCluster()
	if err != nil {
		return nil, err
	}
	return kubernetesBackend{
		client:    client,
		namespace: cmp.Or(os.Getenv("DONKEY_SYSTEM_NAMESPACE"), config.DefaultSystemNamespace),
		placement: manifests.Placement{
			SharedNamespace: os.Getenv("DONKEY_WORKLOAD_NAMESPACE"),
			NamespacePrefix: os.Getenv("DONKEY_NAMESPACE_PREFIX"),
		},
	}, nil
}

func (k kubernetesBackend) Gateway(_ string) runtime.GatewayBackend {
	return &kubernetes.GatewayAdapter{
		Client:    k.client.ForInstallation(k.namespace, k.placement.SharedNamespace),
		Namespace: k.namespace,
		Placement: k.placement,
	}
}

func (k kubernetesBackend) Bindings() (runtime.ProxyBindings, error) {
	return k.provider(kubernetes.Options{}), nil
}

func (k kubernetesBackend) ControlPlane(_ context.Context, cfg *server.Config, _ bool) (runtime.Provider, error) {
	ttl, err := strconv.ParseInt(os.Getenv("DONKEY_EXTERNAL_DNS_TTL"), 10, 64)
	if err != nil {
		ttl = 0
	}
	opts := kubernetes.Options{
		Domain:                cfg.Domain,
		Registry:              cfg.Registry,
		AddonImages:           cfg.AddonImages,
		CommonOfferings:       cfg.CommonOfferings,
		ServicePolicy:         cfg.ServicePolicy,
		BusyboxImage:          cfg.BusyboxImage,
		TelemetryKey:          cfg.TelemetryKey,
		IsolateSpaces:         os.Getenv("DONKEY_SPACE_ISOLATION") != "false",
		RestrictEgress:        os.Getenv("DONKEY_RESTRICT_EGRESS") == "true",
		AddonImagePullSecrets: splitCommaSeparated(os.Getenv("DONKEY_ADDON_IMAGE_PULL_SECRETS")),
		TLS: config.InstallTLS{
			Mode:        os.Getenv("DONKEY_TLS_MODE"),
			IssuerName:  os.Getenv("DONKEY_TLS_ISSUER_NAME"),
			IssuerKind:  os.Getenv("DONKEY_TLS_ISSUER_KIND"),
			IssuerGroup: os.Getenv("DONKEY_TLS_ISSUER_GROUP"),
		},
		ExternalDNS: config.InstallExternalDNS{
			Targets:    splitCommaSeparated(os.Getenv("DONKEY_EXTERNAL_DNS_TARGETS")),
			RecordType: os.Getenv("DONKEY_EXTERNAL_DNS_RECORD_TYPE"),
			TTL:        max(0, ttl),
		},
	}
	if err := config.ValidateAddonImagePullSecrets(opts.AddonImagePullSecrets); err != nil {
		return nil, err
	}
	if err := opts.TLS.Validate(); err != nil {
		return nil, err
	}
	if err := opts.ExternalDNS.Validate(); err != nil {
		return nil, err
	}
	return k.provider(opts), nil
}

func (k kubernetesBackend) provider(opts kubernetes.Options) *kubernetes.Runtime {
	opts.SystemNamespace, opts.Placement = k.namespace, k.placement
	opts.Placement.NamespacePrefix = cmp.Or(opts.Placement.NamespacePrefix, config.DefaultNamespacePrefix)
	return kubernetes.NewRuntime(k.client, opts)
}

func splitCommaSeparated(raw string) []string {
	var values []string
	seen := make(map[string]bool)
	for value := range strings.SplitSeq(raw, ",") {
		if value = strings.TrimSpace(value); value != "" && !seen[value] {
			values = append(values, value)
			seen[value] = true
		}
	}
	return values
}
