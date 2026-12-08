package manifests

import (
	"fmt"
	"maps"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/adrianliechti/donkey/internal/config"
)

// Personal machines. A machine is one person's development container: it
// belongs to a user, never to a space, so its objects carry donkey.local/machine
// where an app's carry donkey.local/space and donkey.local/app — which is
// also what keeps them out of every list and sweep written for apps.
//
// Machines live in a namespace of their own, named after the one space name
// nobody can take (<prefix>platform), or beside the apps where the
// installation was given a single namespace. Either way one NetworkPolicy
// fences all of them: nothing reaches a machine except the gateway.
const (
	// LabelMachine is a machine's ID (config.MachineID).
	LabelMachine = "donkey.local/machine"

	// RoleMachine is the machine's Deployment, Service and pods.
	RoleMachine = "machine"
	// RoleMachineHome is the namespace machines live in and the fence around
	// them.
	RoleMachineHome    = "machines"
	RoleMachineConfig  = "machine-config"
	RoleMachineStorage = "machine-storage"
	RoleMachineRoute   = "machine-route"
	// RoleMachineSkills is the machine's copy of the installation's skills.
	RoleMachineSkills = "machine-skills"

	// MachineContainerName is the one container of a machine's pod.
	MachineContainerName = "machine"
	// MachinePolicyName is the NetworkPolicy fencing every machine of the
	// namespace.
	MachinePolicyName = "donkey-machines"

	// AnnotationMachineOwner says whose machine it is, for the people who
	// run the cluster. Access is never decided from it.
	AnnotationMachineOwner = "donkey.local/machine-owner"
	// AnnotationSignInExpires is when the sign-in the machine holds runs out
	// (RFC 3339).
	AnnotationSignInExpires = "donkey.local/sign-in-expires"
	// AnnotationMachineFolders is, on a machine's disk, the folders it held
	// when the control plane last looked (JSON) — what a stopped machine can
	// still offer to open.
	AnnotationMachineFolders = "donkey.local/machine-folders"
)

// MachineInput is everything needed to render one machine.
type MachineInput struct {
	ID string
	// Namespace is where machines live; SharedNamespace says donkey was given
	// it rather than made it.
	Namespace       string
	SharedNamespace bool
	SystemNamespace string
	// ObjectName is what the machine's objects are called: the ID, qualified
	// where one namespace holds everything.
	ObjectName string
	Image      string
	Host       string
	// Owner is the IdP subject the route admits; OwnerLabel what operators
	// read.
	Owner      string
	OwnerLabel string
	// SignInExpires (RFC 3339) is recorded for the console; empty omits it.
	SignInExpires string
	// Env is the machine's whole environment, credentials included. It only
	// ever exists as a Secret.
	Env      map[string]string
	Settings config.MachineSettings
	// Skills are the installation's skills (machines.skillsConfigMap), each
	// name's SKILL.md. Empty mounts none.
	Skills map[string]string
	// RestrictEgress confines machines to DNS and the control plane — the
	// machines' own setting (machines.egress), not the one for spaces.
	RestrictEgress bool
	// ImagePullSecrets are existing secrets of the namespace; the Registry
	// fields add one for the installation's own registry.
	ImagePullSecrets []string
	RegistryHost     string
	RegistryUsername string
	RegistryPassword string
}

// MachineLabels marks one object of one machine.
func MachineLabels(id, role string) map[string]string {
	l := baseLabels("", id, role)
	l[LabelPartOf] = ManagedByValue
	l[LabelMachine] = id
	return l
}

// MachineSelector is the immutable identity a machine's Deployment and
// Service share.
func MachineSelector(id string) map[string]string {
	return map[string]string{LabelMachine: id, LabelRole: RoleMachine}
}

func machineHomeLabels() map[string]string {
	l := baseLabels("", RoleMachineHome, RoleMachineHome)
	l[LabelPartOf] = ManagedByValue
	return l
}

func MachineEnvSecretName(name string) string  { return name + "-machine" }
func MachineDataClaimName(name string) string  { return name + "-data" }
func MachineRouteName(name string) string      { return name + "-route" }
func MachinePullSecretName(name string) string { return name + "-registry" }
func MachineSkillsName(name string) string     { return name + "-skills" }

// MachineBackendURL is where the gateway forwards a machine's traffic.
func MachineBackendURL(name, namespace string) string {
	return fmt.Sprintf("http://%s.%s.svc:80", name, namespace)
}

// MachineNamespace is the home of every machine where donkey makes its own
// namespaces. Pod Security is enforced at "restricted" — one level tighter
// than a space's: a machine runs whatever its owner asks an agent to run, and
// its image is donkey's own, so nothing in it needs more.
func MachineNamespace(name string) *corev1.Namespace {
	labels := machineHomeLabels()
	labels["pod-security.kubernetes.io/enforce"] = "restricted"
	labels["pod-security.kubernetes.io/warn"] = "restricted"
	return &corev1.Namespace{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Labels:      labels,
			Annotations: map[string]string{AnnotationManaged: "true"},
		},
	}
}

// MachinePolicy fences every machine of the namespace, whether or not the
// installation isolates its spaces: a machine holds its owner's sign-in.
//
// In: the gateway, on the machine's front door, and donkey-server, which asks
// a machine for its folders and to open one — each with a credential of its
// own that the door checks. Nothing else: no app, no other machine. Out: DNS, the API its CLI calls, the AI endpoint its
// agent uses and the package mirror its package managers install from, named
// explicitly because some network plugins do not count in-cluster pods as
// part of an address range. That is all a machine gets unless the
// installation opens it (restrictEgress false, machines.egress: open): an
// agent that can install packages, ask its model and deploy, and reach
// nothing else. Opened, it also gets the rest of the network, except the
// link-local range where cloud metadata services hand out node credentials.
func MachinePolicy(namespace, installation string, restrictEgress bool) *networkPolicy {
	tcp, udp := corev1.ProtocolTCP, corev1.ProtocolUDP
	door := intstr.FromInt32(config.MachinePort)
	dns := intstr.FromInt32(dnsPort)
	api := intstr.FromInt32(serverPort)
	ai := intstr.FromInt32(aiPort)
	mirror := intstr.FromInt32(packagesPort)
	policy := &networkingv1.NetworkPolicy{
		TypeMeta: metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      MachinePolicyName,
			Namespace: namespace,
			Labels:    machineHomeLabels(),
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{LabelRole: RoleMachine}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				From: []networkingv1.NetworkPolicyPeer{
					systemPeer(installation, GatewayAppName),
					systemPeer(installation, ServerName),
				},
				Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &door}},
			}},
			Egress: []networkingv1.NetworkPolicyEgressRule{
				{Ports: []networkingv1.NetworkPolicyPort{
					{Protocol: &udp, Port: &dns},
					{Protocol: &tcp, Port: &dns},
				}},
				{
					To:    []networkingv1.NetworkPolicyPeer{systemPeer(installation, ServerName)},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &api}},
				},
				{
					To:    []networkingv1.NetworkPolicyPeer{systemPeer(installation, AIAppName)},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &ai}},
				},
				{
					To:    []networkingv1.NetworkPolicyPeer{systemPeer(installation, PackagesAppName)},
					Ports: []networkingv1.NetworkPolicyPort{{Protocol: &tcp, Port: &mirror}},
				},
			},
		},
	}
	if !restrictEgress {
		policy.Spec.Egress = append(policy.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
			To: []networkingv1.NetworkPolicyPeer{
				{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0", Except: []string{"169.254.0.0/16"}}},
				{IPBlock: &networkingv1.IPBlock{CIDR: "::/0", Except: []string{"fe80::/10"}}},
			},
		})
	}
	return policy
}

// MachineHomeObjects is what has to exist before any machine does.
func MachineHomeObjects(in MachineInput) []runtime.Object {
	var objs []runtime.Object
	if !in.SharedNamespace {
		objs = append(objs, MachineNamespace(in.Namespace))
	}
	return append(objs, MachinePolicy(in.Namespace, in.SystemNamespace, in.RestrictEgress))
}

// BrowserMachineObjects is all the cluster holds for a machine that runs in
// its owner's browser: the namespace machines live in, and the Secret
// donkey-ai reads the machine's model token from. No pod ever mounts it.
func BrowserMachineObjects(in MachineInput) []runtime.Object {
	var objs []runtime.Object
	if !in.SharedNamespace {
		objs = append(objs, MachineNamespace(in.Namespace))
	}
	return append(objs, machineEnvSecret(in))
}

// MachineObjects renders one machine in apply order: what the pod needs
// first, the route that makes it reachable last. Nothing here is a
// certificate or a DNS record: machines answer on one address the
// installation set up for all of them (systemTrafficObjects), so a start
// has nothing to wait for but its own pod.
func MachineObjects(in MachineInput) ([]runtime.Object, error) {
	objs := MachineHomeObjects(in)
	if in.RegistryUsername != "" && in.RegistryPassword != "" {
		objs = append(objs, RegistryPullSecret(MachinePullSecretName(in.ObjectName), in.Namespace,
			MachineLabels(in.ID, RoleRegistryAuth), in.RegistryHost, in.RegistryUsername, in.RegistryPassword))
	}
	claim, err := machineClaim(in)
	if err != nil {
		return nil, err
	}
	deployment, err := machineDeployment(in)
	if err != nil {
		return nil, err
	}
	objs = append(objs, machineEnvSecret(in))
	if len(in.Skills) > 0 {
		objs = append(objs, machineSkills(in))
	}
	objs = append(objs, claim, deployment, machineService(in))
	return append(objs, machineRoute(in)), nil
}

// machineSkills is the machine's own copy of the installation's skills: a
// pod mounts ConfigMaps of its own namespace only, and the one the
// installation keeps is in the control plane's. It goes when the machine
// stops, and every start copies what the installation has then.
func machineSkills(in MachineInput) *corev1.ConfigMap {
	data := make(map[string]string, len(in.Skills))
	for name, skill := range in.Skills {
		data[name+".md"] = skill
	}
	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      MachineSkillsName(in.ObjectName),
			Namespace: in.Namespace,
			Labels:    MachineLabels(in.ID, RoleMachineSkills),
		},
		Data: data,
	}
}

// machineSkillsVolume lays the skills out the way agents take them, one
// folder per skill, at the path the machine looks for them. It is mounted
// whole, not file by file, so it stays read only and outside the owner's
// disk; the machine links each skill into the owner's home when it starts.
func machineSkillsVolume(in MachineInput) (corev1.Volume, corev1.VolumeMount) {
	mode := int32(0o444)
	var items []corev1.KeyToPath
	for _, name := range slices.Sorted(maps.Keys(in.Skills)) {
		items = append(items, corev1.KeyToPath{Key: name + ".md", Path: name + "/SKILL.md"})
	}
	volume := corev1.Volume{
		Name: "skills",
		VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: MachineSkillsName(in.ObjectName)},
			Items:                items,
			DefaultMode:          &mode,
		}},
	}
	return volume, corev1.VolumeMount{Name: "skills", MountPath: config.MachineSkillsPath, ReadOnly: true}
}

func machineEnvSecret(in MachineInput) *corev1.Secret {
	data := map[string][]byte{}
	for key, value := range in.Env {
		data[key] = []byte(value)
	}
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      MachineEnvSecretName(in.ObjectName),
			Namespace: in.Namespace,
			Labels:    MachineLabels(in.ID, RoleMachineConfig),
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
}

func machineClaim(in MachineInput) (*corev1.PersistentVolumeClaim, error) {
	size, err := resource.ParseQuantity(in.Settings.StorageSize())
	if err != nil {
		return nil, fmt.Errorf("machines.storage %q is not a valid size (try 10Gi)", in.Settings.StorageSize())
	}
	claim := &corev1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      MachineDataClaimName(in.ObjectName),
			Namespace: in.Namespace,
			Labels:    MachineLabels(in.ID, RoleMachineStorage),
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: size},
			},
		},
	}
	if class := in.Settings.StorageClass; class != "" {
		claim.Spec.StorageClassName = &class
	}
	return claim, nil
}

func machineDeployment(in MachineInput) (*appsv1.Deployment, error) {
	limits, err := quantities(map[string]string{
		"cpu":    in.Settings.CPULimit(),
		"memory": in.Settings.MemoryLimit(),
	})
	if err != nil {
		return nil, fmt.Errorf("machines: %w", err)
	}
	// A machine mostly waits for its owner. It asks for little and may use
	// what the installation allows.
	requests := corev1.ResourceList{
		corev1.ResourceCPU:    resource.MustParse("100m"),
		corev1.ResourceMemory: resource.MustParse("256Mi"),
	}
	for name, limit := range limits {
		if request, ok := requests[name]; ok && limit.Cmp(request) < 0 {
			requests[name] = limit
		}
	}
	health := corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path: machineHealthPath,
		Port: intstr.FromInt32(config.MachinePort),
	}}
	user, onMismatch := config.MachineUser, corev1.FSGroupChangeOnRootMismatch
	container := corev1.Container{
		Name:  MachineContainerName,
		Image: in.Image,
		// A machine image is named by a tag that moves (:1, :latest), and a
		// restart is promised to come back on the installation's current
		// one. Asking the registry each start costs a digest check, not a
		// download, and keeps a node's cached copy from deciding otherwise.
		ImagePullPolicy: corev1.PullAlways,
		Ports:           []corev1.ContainerPort{{ContainerPort: config.MachinePort, Name: "http"}},
		EnvFrom: []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: MachineEnvSecretName(in.ObjectName)},
		}}},
		// No liveness probe: a machine that is busy is not one to restart.
		// The front door exits with the agent, which restarts the container.
		ReadinessProbe: &corev1.Probe{ProbeHandler: health, PeriodSeconds: 5},
		StartupProbe:   &corev1.Probe{ProbeHandler: health, PeriodSeconds: 2, FailureThreshold: 150},
		Resources:      corev1.ResourceRequirements{Requests: requests, Limits: limits},
		VolumeMounts:   []corev1.VolumeMount{{Name: "data", MountPath: config.MachineDataPath}},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
	spec := corev1.PodSpec{
		Containers: []corev1.Container{container},
		// What the owner's prompt says, instead of the pod's name.
		Hostname: config.MachineHostname,
		// A machine never talks to the cluster it runs on.
		AutomountServiceAccountToken: new(false),
		EnableServiceLinks:           new(false),
		// Whatever the image says: its own unprivileged user, who owns the
		// disk.
		SecurityContext: &corev1.PodSecurityContext{
			RunAsNonRoot:        new(true),
			RunAsUser:           &user,
			RunAsGroup:          &user,
			FSGroup:             &user,
			FSGroupChangePolicy: &onMismatch,
			SeccompProfile:      &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Volumes: []corev1.Volume{{
			Name: "data",
			VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: MachineDataClaimName(in.ObjectName),
			}},
		}},
	}
	if len(in.Skills) > 0 {
		volume, mount := machineSkillsVolume(in)
		spec.Volumes = append(spec.Volumes, volume)
		spec.Containers[0].VolumeMounts = append(spec.Containers[0].VolumeMounts, mount)
	}
	for _, name := range in.ImagePullSecrets {
		spec.ImagePullSecrets = append(spec.ImagePullSecrets, corev1.LocalObjectReference{Name: name})
	}
	if in.RegistryUsername != "" && in.RegistryPassword != "" {
		spec.ImagePullSecrets = append(spec.ImagePullSecrets, corev1.LocalObjectReference{Name: MachinePullSecretName(in.ObjectName)})
	}
	labels := withVersion(MachineLabels(in.ID, RoleMachine), in.Image)
	annotations := map[string]string{AnnotationImage: in.Image, AnnotationHost: in.Host}
	if in.OwnerLabel != "" {
		annotations[AnnotationMachineOwner] = in.OwnerLabel
	}
	if in.SignInExpires != "" {
		annotations[AnnotationSignInExpires] = in.SignInExpires
	}
	// The pods roll whenever the environment does: a start hands the machine
	// fresh credentials, and a Secret alone would not restart anything.
	podAnnotations := map[string]string{AnnotationConfigHash: machineEnvHash(in.Env)}
	one := int32(1)
	return &appsv1.Deployment{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "Deployment"},
		ObjectMeta: metav1.ObjectMeta{
			Name:        in.ObjectName,
			Namespace:   in.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &one,
			// The disk attaches to one node at a time.
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: MachineSelector(in.ID)},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: podAnnotations},
				Spec:       spec,
			},
		},
	}, nil
}

// machineHealthPath mirrors runtime.MachineHealthPath; this package cannot
// import the one that defines it.
const machineHealthPath = "/.donkey/healthz"

func machineEnvHash(env map[string]string) string {
	var parts []string
	for _, key := range slices.Sorted(maps.Keys(env)) {
		parts = append(parts, key+"="+env[key])
	}
	return configHash(parts...)
}

func machineService(in MachineInput) *corev1.Service {
	return &corev1.Service{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      in.ObjectName,
			Namespace: in.Namespace,
			Labels:    MachineLabels(in.ID, RoleMachine),
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: MachineSelector(in.ID),
			Ports: []corev1.ServicePort{{
				Name:       "http",
				Port:       80,
				TargetPort: intstr.FromInt32(config.MachinePort),
			}},
		},
	}
}

func machineRoute(in MachineInput) *corev1.ConfigMap {
	return routeConfigMap(MachineRouteName(in.ObjectName), in.Namespace, MachineLabels(in.ID, RoleMachineRoute),
		config.MachineRoute(in.ID, in.Owner, in.Host, MachineBackendURL(in.ObjectName, in.Namespace)))
}
