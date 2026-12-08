package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/adrianliechti/donkey/internal/config"
	rt "github.com/adrianliechti/donkey/pkg/runtime"
	"github.com/adrianliechti/donkey/pkg/runtime/kubernetes/manifests"
)

// Personal machines on Kubernetes — see manifests/machine.go for what one is
// made of. A stopped machine is its disk and nothing else: the Deployment,
// the Service, the route and the Secret holding its credentials go, so there
// is nothing left to reach and nothing left to present. The address machines
// answer on is not a machine's: it is the installation's, and stays.

var _ rt.MachineProvider = (*Runtime)(nil)

// machines is the runtime's machine half. A type of its own, not more
// methods on Runtime: Status and Logs already mean an app's there.
type machines struct{ r *Runtime }

func (r *Runtime) Machines() rt.Machines { return machines{r} }

// machineNamespace is where machines live: the namespace of the one space
// name nobody can take, or the installation's single namespace.
func (r *Runtime) machineNamespace() string { return r.ns(config.MachineSpace) }

func (r *Runtime) machineName(id string) string { return r.name(config.MachineSpace, id) }

func (r *Runtime) machineAPIURL() string {
	return fmt.Sprintf("http://%s.%s.svc", manifests.ServerName, r.opts.SystemNamespace)
}

// machinePackagesURL is the package mirror as a machine reaches it — the
// Service builds use, named in full because a machine lives in a namespace
// of its own.
func (r *Runtime) machinePackagesURL() string {
	return fmt.Sprintf("http://%s.%s.svc", manifests.PackagesAppName, r.opts.SystemNamespace)
}

func (r *Runtime) machineInput(spec rt.MachineSpec) (manifests.MachineInput, error) {
	owner := spec.Email
	if owner == "" {
		owner = spec.Name
	}
	in := manifests.MachineInput{
		ID:               spec.ID,
		Namespace:        r.machineNamespace(),
		SharedNamespace:  r.opts.Placement.Shared(),
		SystemNamespace:  r.opts.SystemNamespace,
		ObjectName:       r.machineName(spec.ID),
		Image:            spec.Image,
		Host:             spec.Host,
		Owner:            spec.Owner,
		OwnerLabel:       owner,
		Env:              rt.MachineEnv(spec, r.machineAPIURL(), r.aiProxyURL(), r.machinePackagesURL()),
		Settings:         spec.Settings,
		RestrictEgress:   spec.Settings.RestrictEgress(),
		ImagePullSecrets: r.opts.AddonImagePullSecrets,
	}
	if !spec.SignInExpires.IsZero() {
		in.SignInExpires = spec.SignInExpires.UTC().Format(time.RFC3339)
	}
	// The same rule every runtime pull follows: the installation's own
	// credential opens its own registry and no other, and an image from
	// elsewhere uses that host's entry in the mounted Docker config, if any.
	host, username, password, err := r.opts.Registry.ImageCredentials(spec.Image)
	if err != nil {
		return in, err
	}
	in.RegistryHost, in.RegistryUsername, in.RegistryPassword = host, username, password
	return in, nil
}

func (m machines) Start(ctx context.Context, spec rt.MachineSpec) error {
	r := m.r
	if !config.ValidMachineID(spec.ID) {
		return fmt.Errorf("%q is not a machine", spec.ID)
	}
	in, err := r.machineInput(spec)
	if err != nil {
		return err
	}
	if in.Skills, err = r.machineSkills(ctx, spec.Settings.SkillsConfigMap); err != nil {
		return err
	}
	objs, err := manifests.MachineObjects(in)
	if err != nil {
		return err
	}
	if err := r.awaitMachineDisk(ctx, in.Namespace, manifests.MachineDataClaimName(in.ObjectName)); err != nil {
		return err
	}
	if err := r.c.Apply(ctx, objs); err != nil {
		return fmt.Errorf("the cluster refused the machine: %v", err)
	}
	return r.retractMachineAddress(ctx, spec.ID)
}

// machineSkills reads the skills the installation hands every machine
// (machines.skillsConfigMap) from the control plane's namespace, where its
// administrators keep them — by hand, with Helm or with GitOps. Each key is
// one skill's SKILL.md, named <skill>.md. A start that cannot hand a machine
// what the installation promised says so instead of starting without it.
func (r *Runtime) machineSkills(ctx context.Context, name string) (map[string]string, error) {
	if name == "" {
		return nil, nil
	}
	ns := r.opts.SystemNamespace
	cm, err := r.c.Clientset.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("the installation's machine skills are missing: there is no ConfigMap %s in %s (machines.skillsConfigMap)", name, ns)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the installation's machine skills (ConfigMap %s in %s): %w", name, ns, err)
	}
	for key := range cm.BinaryData {
		return nil, fmt.Errorf("the ConfigMap %s in %s holds binary data under %q — machine skills are text, one <skill>.md per key", name, ns, key)
	}
	skills := make(map[string]string, len(cm.Data))
	for key, skill := range cm.Data {
		skillName, ok := strings.CutSuffix(key, ".md")
		if !ok || !config.ValidSkillName(skillName) {
			return nil, fmt.Errorf("%q in the ConfigMap %s in %s is not a machine skill — each key is one skill's SKILL.md, named <skill>.md in lowercase letters, digits and hyphens", key, name, ns)
		}
		skills[skillName] = skill
	}
	return skills, nil
}

// retractMachineAddress removes the certificate and DNS record a machine was
// given while each still had a hostname of its own. Server-side apply never
// removes what a new set leaves out, so a machine that is started or stopped
// again takes its old ones back; an installation that never made any has
// nothing here to find.
func (r *Runtime) retractMachineAddress(ctx context.Context, id string) error {
	return r.c.deleteKindsBySelector(ctx, r.opts.SystemNamespace,
		[]string{"Certificate", "DNSEndpoint", "Secret"}, machineEdgeSelector(id), false)
}

// machineDiskWait bounds how long a start waits for a deleted machine's disk
// to finish going. It goes once the pod that held it has — its grace period,
// at most.
const machineDiskWait = 2 * time.Minute

// awaitMachineDisk waits for a disk that is on its way out. A machine that
// was deleted a moment ago still has its claim, held until its pod is gone;
// a new machine applied onto that claim would see its disk vanish with it
// and wait for a volume that never comes. So a start that finds the old
// disk leaving lets it leave, and makes a new one after.
func (r *Runtime) awaitMachineDisk(ctx context.Context, namespace, name string) error {
	ctx, cancel := context.WithTimeout(ctx, machineDiskWait)
	defer cancel()
	claims := r.c.Clientset.CoreV1().PersistentVolumeClaims(namespace)
	for {
		claim, err := claims.Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			return nil
		case err != nil && ctx.Err() == nil:
			return err
		case err == nil && claim.DeletionTimestamp == nil:
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the disk of the machine that was deleted is still being removed — try again in a moment")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func machineEdgeSelector(id string) map[string]string {
	return map[string]string{manifests.LabelMachine: id, manifests.LabelRole: manifests.RoleEdge}
}

func (m machines) Stop(ctx context.Context, id string) error {
	r := m.r
	if !config.ValidMachineID(id) {
		return fmt.Errorf("%q is not a machine", id)
	}
	ns := r.machineNamespace()
	// The route first, so the gateway stops sending visitors; then the
	// workload; the Secret with the credentials last, once nothing uses it.
	for _, step := range []struct {
		kind string
		role string
	}{
		{"ConfigMap", manifests.RoleMachineRoute},
		{"Service", manifests.RoleMachine},
		{"Deployment", manifests.RoleMachine},
		{"ConfigMap", manifests.RoleMachineSkills},
		{"Secret", manifests.RoleMachineConfig},
		{"Secret", manifests.RoleRegistryAuth},
	} {
		if err := r.c.deleteKindsBySelector(ctx, ns, []string{step.kind},
			map[string]string{manifests.LabelMachine: id, manifests.LabelRole: step.role}, false); err != nil {
			return err
		}
	}
	if err := r.retractMachineAddress(ctx, id); err != nil {
		return fmt.Errorf("removing the address the machine used to have: %w", err)
	}
	return nil
}

func (m machines) Delete(ctx context.Context, id string) error {
	r := m.r
	if err := m.Stop(ctx, id); err != nil {
		return err
	}
	return r.c.deleteKindsBySelector(ctx, r.machineNamespace(), []string{"PersistentVolumeClaim"},
		map[string]string{manifests.LabelMachine: id, manifests.LabelRole: manifests.RoleMachineStorage}, false)
}

func (m machines) Status(ctx context.Context, id string) (*rt.MachineStatus, error) {
	r := m.r
	if !config.ValidMachineID(id) {
		return nil, fmt.Errorf("%q is not a machine", id)
	}
	ns, name := r.machineNamespace(), r.machineName(id)
	st := &rt.MachineStatus{State: rt.MachineAbsent}
	dep, err := r.c.Clientset.AppsV1().Deployments(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		claim, err := r.c.Clientset.CoreV1().PersistentVolumeClaims(ns).Get(ctx, manifests.MachineDataClaimName(name), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return st, nil
		}
		if err != nil {
			return nil, err
		}
		if r.c.requireOwnedObject("PersistentVolumeClaim", ns, claim.Name, claim.Labels,
			manifests.MachineLabels(id, manifests.RoleMachineStorage)) == nil && claim.DeletionTimestamp == nil {
			st.State = rt.MachineStopped
			// A note that does not read is no note; the machine says what it
			// holds once it runs.
			_ = json.Unmarshal([]byte(claim.Annotations[manifests.AnnotationMachineFolders]), &st.Folders)
		}
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	identity := manifests.MachineLabels(id, manifests.RoleMachine)
	if err := r.c.requireOwnedObject("Deployment", ns, name, dep.Labels, identity); err != nil {
		return nil, err
	}
	st.State = rt.MachineStarting
	st.Image = dep.Annotations[manifests.AnnotationImage]
	st.Host = dep.Annotations[manifests.AnnotationHost]
	st.Backend = manifests.MachineBackendURL(name, ns)
	if t, err := time.Parse(time.RFC3339, dep.Annotations[manifests.AnnotationSignInExpires]); err == nil {
		st.SignInExpires = t
	}
	if dep.DeletionTimestamp != nil {
		st.State = rt.MachineStopped
		return st, nil
	}

	pods := r.machinePods(ctx, ns, id)
	for i := range pods {
		pod := &pods[i]
		for _, cs := range pod.Status.ContainerStatuses {
			st.Restarts += cs.RestartCount
		}
		if podReady(pod) {
			st.State = rt.MachineRunning
			if pod.Status.StartTime != nil {
				st.StartedAt = pod.Status.StartTime.Time
			}
		}
	}
	if st.State == rt.MachineRunning {
		return st, nil
	}
	if reason := machineStuckReason(pods); reason != "" {
		st.State = rt.MachineFailed
		st.Message = reason
		if pod := newestProblemPod(pods); pod != "" {
			if tail := strings.TrimSpace(r.c.podLogs(ctx, ns, pod, 20)); tail != "" {
				st.Message += "\n" + tail
			}
		}
		return st, nil
	}
	// A pod that cannot be placed says why in its conditions: no node with
	// room, or a disk that is still being made.
	for i := range pods {
		for _, cond := range pods[i].Status.Conditions {
			if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse && cond.Message != "" {
				st.Message = cond.Message
			}
		}
	}
	return st, nil
}

// Remember writes the folders onto the machine's disk — the one object of a
// machine that is still there when it is stopped.
func (m machines) Remember(ctx context.Context, id string, folders []rt.MachineFolder) error {
	r := m.r
	if !config.ValidMachineID(id) {
		return fmt.Errorf("%q is not a machine", id)
	}
	ns, name := r.machineNamespace(), manifests.MachineDataClaimName(r.machineName(id))
	claims := r.c.Clientset.CoreV1().PersistentVolumeClaims(ns)
	claim, err := claims.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := r.c.requireOwnedObject("PersistentVolumeClaim", ns, name, claim.Labels,
		manifests.MachineLabels(id, manifests.RoleMachineStorage)); err != nil {
		return err
	}
	if len(folders) > rt.MaxMachineFolders {
		folders = folders[:rt.MaxMachineFolders]
	}
	note, err := json.Marshal(folders)
	if err != nil {
		return err
	}
	if claim.Annotations[manifests.AnnotationMachineFolders] == string(note) {
		return nil
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"annotations": map[string]string{manifests.AnnotationMachineFolders: string(note)},
	}})
	if err != nil {
		return err
	}
	// A field manager of its own: the apply that starts a machine never
	// owned this annotation, so it never takes it away.
	_, err = claims.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: "donkey-machine-folders"})
	return err
}

// machinePods are the live pods of one machine, newest first.
func (r *Runtime) machinePods(ctx context.Context, namespace, id string) []corev1.Pod {
	identity := manifests.MachineLabels(id, manifests.RoleMachine)
	selector := labels.Set(r.c.expectedObjectIdentity(manifests.MachineSelector(id))).String()
	list, err := r.c.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil
	}
	var pods []corev1.Pod
	for _, pod := range list.Items {
		if pod.DeletionTimestamp == nil && r.c.requireOwnedObject("Pod", namespace, pod.Name, pod.Labels, identity) == nil {
			pods = append(pods, pod)
		}
	}
	sort.Slice(pods, func(i, j int) bool {
		return pods[j].CreationTimestamp.Before(&pods[i].CreationTimestamp)
	})
	return pods
}

// machineStuckReason says, in the owner's words, why a machine will not come
// up on its own.
func machineStuckReason(pods []corev1.Pod) string {
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if w := cs.State.Waiting; w != nil {
				switch w.Reason {
				case "CrashLoopBackOff":
					return "the machine keeps stopping right after it starts"
				case "ImagePullBackOff", "ErrImagePull", "InvalidImageName":
					return "the cluster couldn't download the machine image"
				case "CreateContainerConfigError", "CreateContainerError":
					return "the cluster couldn't create the machine's container: " + w.Message
				}
			}
		}
	}
	return ""
}

func (m machines) Logs(ctx context.Context, id string, opts rt.LogOptions, out io.Writer) error {
	r := m.r
	if !config.ValidMachineID(id) {
		return fmt.Errorf("%q is not a machine", id)
	}
	ns := r.machineNamespace()
	pods := r.machinePods(ctx, ns, id)
	if len(pods) == 0 {
		return fmt.Errorf("the machine isn't running")
	}
	plo := &corev1.PodLogOptions{Follow: opts.Follow, TailLines: &opts.TailLines}
	if opts.Since > 0 {
		secs := int64(opts.Since.Seconds())
		plo.SinceSeconds = &secs
	}
	rc, err := r.c.Clientset.CoreV1().Pods(ns).GetLogs(pods[0].Name, plo).Stream(ctx)
	if err != nil {
		fmt.Fprintf(out, "no logs yet (%s)\n", podSummary(&pods[0]))
		return nil
	}
	defer rc.Close()
	_, err = io.Copy(out, rc)
	if ctx.Err() != nil {
		return nil // a cancelled follow is a normal hang-up
	}
	return err
}

// AIProxyTokens are the model tokens of the machines that are running:
// the ones their environment Secrets hold for this installation's endpoint.
func (r *Runtime) AIProxyTokens(ctx context.Context) ([]string, error) {
	selector := fmt.Sprintf("%s=%s,%s=%s,%s",
		manifests.LabelInstallation, r.c.installation(),
		manifests.LabelRole, manifests.RoleMachineConfig, manifests.LabelMachine)
	secrets, err := r.c.Clientset.CoreV1().Secrets(r.machineNamespace()).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		// No machines namespace yet, or an installation that predates
		// machines and was never granted it: nobody has a token to check.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var tokens []string
	for _, secret := range secrets.Items {
		id := secret.Labels[manifests.LabelMachine]
		if !config.ValidMachineID(id) || secret.DeletionTimestamp != nil ||
			r.c.requireOwnedObject("Secret", secret.Namespace, secret.Name, secret.Labels,
				manifests.MachineLabels(id, manifests.RoleMachineConfig)) != nil {
			continue
		}
		if !rt.MachineAIAdmitted(string(secret.Data[rt.MachineAIExpiresKey]), time.Now()) {
			continue
		}
		if token := secret.Data[rt.MachineAIKey]; len(token) > 0 && string(secret.Data["OPENAI_BASE_URL"]) == r.aiProxyURL() {
			tokens = append(tokens, string(token))
		}
	}
	return tokens, nil
}
