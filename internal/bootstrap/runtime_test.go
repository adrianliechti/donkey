package bootstrap

import (
	"errors"
	"slices"
	"testing"

	"github.com/adrianliechti/donkey/internal/addons"
	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/internal/server"
	"github.com/adrianliechti/donkey/pkg/runtime/docker"
	"github.com/adrianliechti/donkey/pkg/runtime/kubernetes"
	"github.com/adrianliechti/donkey/pkg/runtime/kubernetes/manifests"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
)

func TestRuntimeSelection(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	for _, name := range []string{"", "kubernetes"} {
		t.Setenv("DONKEY_RUNTIME", name)
		if backend, err := OpenRuntime(); backend != nil || !errors.Is(err, rest.ErrNotInCluster) {
			t.Fatalf("DONKEY_RUNTIME=%q did not select the in-cluster backend: %v", name, err)
		}
	}
	t.Setenv("DONKEY_RUNTIME", "misspelled")
	if _, err := OpenRuntime(); err == nil || errors.Is(err, rest.ErrNotInCluster) {
		t.Fatalf("invalid backend was accepted or attempted cluster access: %v", err)
	}
	t.Setenv("DONKEY_RUNTIME", "docker")
	t.Setenv("DOCKER_HOST", "not-a-valid-docker-endpoint")
	backend, err := OpenRuntime()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := docker.WriteSystemRoute(dir, "console", config.GatewayRoute{Host: "console.example", Path: "/", Backend: "http://console", Token: true}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := backend.Gateway(dir).GatewaySnapshot(t.Context())
	if err != nil || len(snapshot.Routes) != 1 || snapshot.Routes[0].Host != "console.example" {
		t.Fatalf("Docker gateway could not read its routes without an engine: %+v %v", snapshot, err)
	}
}

func TestSplitCommaSeparated(t *testing.T) {
	got := splitCommaSeparated("oci-mirror-registry-example-com, shared-registry, ,oci-mirror-registry-example-com")
	want := []string{"oci-mirror-registry-example-com", "shared-registry"}
	if !slices.Equal(got, want) {
		t.Fatalf("splitCommaSeparated() = %v, want %v", got, want)
	}
}

func TestKubernetesControlPlaneValidatesItsSettings(t *testing.T) {
	for key, value := range map[string]string{
		"DONKEY_ADDON_IMAGE_PULL_SECRETS": "invalid secret name",
		"DONKEY_TLS_MODE":                 "invalid",
		"DONKEY_EXTERNAL_DNS_RECORD_TYPE": "invalid",
	} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, value)
			b := kubernetesBackend{client: &kubernetes.Client{Clientset: fake.NewClientset()}}
			if _, err := b.ControlPlane(t.Context(), &server.Config{}, true); err == nil {
				t.Fatalf("accepted %s=%s", key, value)
			}
			if _, err := b.Bindings(); err != nil {
				t.Fatalf("proxy loaded control-plane settings: %v", err)
			}
		})
	}
}

func TestKubernetesRolesUseInstallationPlacement(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, shared, namespace string
		sweep                           []string
	}{
		{"legacy", "", "", "donkey-team", []string{""}},
		{"dedicated", "apps-", "", "apps-team", []string{""}},
		{"shared", "", "workloads", "workloads", []string{"system", "workloads"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fake.NewClientset()
			b := kubernetesBackend{client: &kubernetes.Client{Clientset: client}, namespace: "system",
				placement: manifests.Placement{SharedNamespace: tc.shared, NamespacePrefix: tc.prefix}}
			if _, err := b.Gateway("").GatewaySnapshot(t.Context()); err != nil {
				t.Fatal(err)
			}
			var namespaces []string
			for _, action := range client.Actions() {
				namespaces = append(namespaces, action.GetNamespace())
			}
			if !slices.Equal(namespaces, tc.sweep) {
				t.Fatalf("gateway read namespaces %v, want %v", namespaces, tc.sweep)
			}
			client.ClearActions()
			bindings, err := b.Bindings()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := bindings.ServiceProxySpaceAccess(t.Context(), "team", "example"); err != nil {
				t.Fatal(err)
			}
			provider, err := b.ControlPlane(t.Context(), &server.Config{}, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := provider.ListServices(t.Context(), "team", addons.AllOwners); err != nil {
				t.Fatal(err)
			}
			actions := client.Actions()
			if len(actions) != 2 {
				t.Fatalf("expected the binding and inventory reads, got %d", len(actions))
			}
			for _, action := range actions {
				if !action.Matches("list", "secrets") || action.GetNamespace() != tc.namespace {
					t.Fatalf("unexpected workload access: %v", action)
				}
			}
		})
	}
}
