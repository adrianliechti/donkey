package kubernetes

import (
	"context"
	"net/netip"
	"time"

	"golang.org/x/sync/singleflight"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/adrianliechti/donkey/internal/addons"
	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/pkg/runtime/kubernetes/manifests"
)

// ServiceProxyAccess uses current pod and binding records, never forwarded
// headers or an IP-to-space cache that could outlive an IP's previous owner.
func (r *Runtime) ServiceProxyAccess(ctx context.Context, sourceIP, offering string) (bool, error) {
	ip, err := netip.ParseAddr(sourceIP)
	if err != nil {
		return false, nil
	}
	callers, err := liveProxyRead(ctx, &r.proxyReads, "pods", r.proxyCallers)
	if err != nil {
		return false, err
	}
	if caller := callers[ip.Unmap()]; caller != nil {
		return r.ServiceProxySpaceAccess(ctx, caller.Labels[manifests.LabelSpace], offering)
	}
	return false, nil
}

func (r *Runtime) proxyCallers(ctx context.Context) (map[netip.Addr]*corev1.Pod, error) {
	ns := r.opts.Placement.SharedNamespace // empty means NamespaceAll
	selector := labels.Set(map[string]string{manifests.LabelInstallation: r.opts.SystemNamespace, manifests.LabelRole: manifests.RoleWorkload}).String()
	pods, err := r.c.Clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, err
	}
	callers := make(map[netip.Addr]*corev1.Pod, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.HostNetwork || pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		space, app := pod.Labels[manifests.LabelSpace], pod.Labels[manifests.LabelApp]
		if config.ValidateSpaceName(space) != nil || config.ValidateAppName(app) != nil || pod.Namespace != r.ns(space) {
			continue
		}
		if r.c.requireOwnedObject("Pod", pod.Namespace, pod.Name, pod.Labels, manifests.Labels(space, app, manifests.RoleWorkload)) != nil {
			continue
		}
		ips := append([]corev1.PodIP{{IP: pod.Status.PodIP}}, pod.Status.PodIPs...)
		for _, value := range ips {
			address, err := netip.ParseAddr(value.IP)
			if err != nil {
				continue
			}
			ip := address.Unmap()
			if previous, seen := callers[ip]; seen && previous != pod {
				callers[ip] = nil // ambiguous identity
			} else {
				callers[ip] = pod
			}
		}
	}
	return callers, nil
}

func (r *Runtime) ServiceProxySpaceAccess(ctx context.Context, space, offering string) (bool, error) {
	if config.ValidateSpaceName(space) != nil {
		return false, nil
	}
	bindings, err := liveProxyRead(ctx, &r.proxyReads, "bindings/"+space, func(ctx context.Context) (*corev1.SecretList, error) {
		selector := labels.Set(map[string]string{manifests.LabelInstallation: r.opts.SystemNamespace, manifests.LabelSpace: space, manifests.LabelRole: manifests.RoleBinding}).String()
		return r.c.Clientset.CoreV1().Secrets(r.ns(space)).List(ctx, metav1.ListOptions{LabelSelector: selector})
	})
	if err != nil {
		return false, err
	}
	for _, binding := range bindings.Items {
		name := binding.Labels[manifests.LabelAddon]
		if name == "" || binding.DeletionTimestamp != nil || r.c.requireOwnedObject("Secret", binding.Namespace, binding.Name, binding.Labels, manifests.AddonLabels(space, name, manifests.RoleBinding)) != nil {
			continue
		}
		if string(binding.Data[addons.ProxyEnvKey(offering)]) == addons.ProxyBindingURL(r.serviceProxyURL(), offering) {
			return true, nil
		}
	}
	return false, nil
}

// Share only an in-flight read. The next non-overlapping request must see
// pod IP reassignment and binding removal immediately.
func liveProxyRead[T any](ctx context.Context, group *singleflight.Group, key string, read func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	result := group.DoChan(key, func() (any, error) {
		shared, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return read(shared)
	})
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return zero, r.Err
		}
		return r.Val.(T), nil
	}
}
