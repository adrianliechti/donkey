package kubernetes

import (
	"context"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/adrianliechti/donkey/internal/config"
	"github.com/adrianliechti/donkey/pkg/runtime/kubernetes/manifests"

	rt "github.com/adrianliechti/donkey/pkg/runtime"
)

// Machines that run in their owners' browsers (machines.kind: browser). The
// cluster holds one object for one of them, and only while it is there: the
// Secret donkey-ai reads its model token from — the same Secret a container
// machine has, without the pod that would mount it.

var _ rt.BrowserMachineProvider = (*Runtime)(nil)

type browserMachines struct{ r *Runtime }

func (r *Runtime) BrowserMachines() rt.BrowserMachines { return browserMachines{r} }

func (m browserMachines) Endpoints() rt.MachineEndpoints {
	return rt.MachineEndpoints{API: m.r.machineAPIURL(), AI: m.r.aiProxyURL(), Packages: m.r.machinePackagesURL()}
}

func (m browserMachines) Admit(ctx context.Context, id, aiToken string, until time.Time) error {
	r := m.r
	if !config.ValidMachineID(id) {
		return fmt.Errorf("%q is not a machine", id)
	}
	in := manifests.MachineInput{
		ID:              id,
		Namespace:       r.machineNamespace(),
		SharedNamespace: r.opts.Placement.Shared(),
		SystemNamespace: r.opts.SystemNamespace,
		ObjectName:      r.machineName(id),
		Env: map[string]string{
			rt.MachineAIKey:        aiToken,
			"OPENAI_BASE_URL":      r.aiProxyURL(),
			rt.MachineAIExpiresKey: until.UTC().Format(time.RFC3339),
		},
	}
	if err := r.c.Apply(ctx, manifests.BrowserMachineObjects(in)); err != nil {
		return fmt.Errorf("the cluster refused the machine's model token: %v", err)
	}
	return nil
}

// admitted is the token the machine's Secret holds, while it still counts.
func (m browserMachines) admitted(ctx context.Context, id string) (string, error) {
	r := m.r
	if !config.ValidMachineID(id) {
		return "", fmt.Errorf("%q is not a machine", id)
	}
	secret, err := r.c.Clientset.CoreV1().Secrets(r.machineNamespace()).
		Get(ctx, manifests.MachineEnvSecretName(r.machineName(id)), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if secret.DeletionTimestamp != nil ||
		!rt.MachineAIAdmitted(string(secret.Data[rt.MachineAIExpiresKey]), time.Now()) {
		return "", nil
	}
	return string(secret.Data[rt.MachineAIKey]), nil
}

func (m browserMachines) Renew(ctx context.Context, id, aiToken string, until time.Time) error {
	current, err := m.admitted(ctx, id)
	if err != nil {
		return err
	}
	if current != "" && current != aiToken {
		return rt.ErrMachineSuperseded
	}
	return m.Admit(ctx, id, aiToken, until)
}

func (m browserMachines) Withdraw(ctx context.Context, id, aiToken string) error {
	r := m.r
	current, err := m.admitted(ctx, id)
	if err != nil {
		return err
	}
	if current != "" && current != aiToken {
		return nil
	}
	return r.c.deleteKindsBySelector(ctx, r.machineNamespace(), []string{"Secret"},
		map[string]string{manifests.LabelMachine: id, manifests.LabelRole: manifests.RoleMachineConfig}, false)
}
