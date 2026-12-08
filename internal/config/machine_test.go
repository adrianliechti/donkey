package config

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

// A machine's name ends up in a hostname, so it has to be a DNS label that is
// the same for the same person every time and says nothing about them.
func TestMachineID(t *testing.T) {
	a, b := MachineID("auth0|ada@example.com"), MachineID("auth0|grace@example.com")
	if a != MachineID("auth0|ada@example.com") {
		t.Fatal("the same subject produced two names")
	}
	if a == b {
		t.Fatal("two subjects share a machine")
	}
	for _, id := range []string{a, b, MachineID("")} {
		if !ValidMachineID(id) || !ValidName(id) {
			t.Errorf("%q is not a usable name", id)
		}
		if strings.Contains(id, "ada") || strings.Contains(id, "grace") {
			t.Errorf("%q gives its owner away", id)
		}
	}
	for _, id := range []string{"", "web", "m0123", "M0123456789ABCDEF", "m0123456789abcdeg", "m0123456789abcdef0", "../m0123456789abcdef"} {
		if ValidMachineID(id) {
			t.Errorf("%q passes as a machine", id)
		}
	}
}

// Machines answer on one address for the whole installation: nothing about a
// machine or its owner is in it, so a start has no name to set up. It has one
// label under the domain, where the rules that hand out app addresses always
// write two, and machines live under the one name no space can take.
func TestMachineHostIsOneForTheInstallation(t *testing.T) {
	if got, want := MachineHost("example.com"), "machine.example.com"; got != want {
		t.Fatalf("host = %q, want %q", got, want)
	}
	if strings.Contains(MachineHost("example.com"), MachineID("u1")) {
		t.Fatal("the address names a machine")
	}
	if err := ValidateSpaceName(MachineSpace); err == nil {
		t.Fatalf("%q can be taken as a space name — an app there would sit beside the machines", MachineSpace)
	}
}

// One credential opens one machine, under one session key.
func TestMachineGuardToken(t *testing.T) {
	key, other := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	a := MachineGuardToken(key, "m0000000000000001")
	if a != MachineGuardToken(key, "m0000000000000001") {
		t.Fatal("the credential is not stable")
	}
	if a == MachineGuardToken(key, "m0000000000000002") {
		t.Fatal("two machines share a credential")
	}
	if a == MachineGuardToken(other, "m0000000000000001") {
		t.Fatal("the credential survives a new session key")
	}
	if len(a) != 64 {
		t.Fatalf("credential length = %d", len(a))
	}
}

func TestMachineSettings(t *testing.T) {
	if (MachineSettings{}).Enabled() {
		t.Fatal("machines are on without an image")
	}
	if err := (MachineSettings{}).Validate(); err != nil {
		t.Fatal(err)
	}
	on := MachineSettings{Image: "ghcr.io/acme/donkey-machine:1.2.3"}
	if err := on.Validate(); err != nil {
		t.Fatal(err)
	}
	if on.StorageSize() != DefaultMachineStorage || on.CPULimit() != DefaultMachineCPU || on.MemoryLimit() != DefaultMachineMemory {
		t.Fatalf("defaults: %s %s %s", on.StorageSize(), on.CPULimit(), on.MemoryLimit())
	}
	for name, bad := range map[string]MachineSettings{
		"settings without an image": {Storage: "20Gi"},
		"image":                     {Image: "Not An Image"},
		"storage":                   {Image: "machine:1", Storage: "lots"},
		"memory":                    {Image: "machine:1", Memory: "4 gigs"},
		"cpu":                       {Image: "machine:1", CPU: "two"},
		"egress":                    {Image: "machine:1", Egress: "internet"},
		"egress without an image":   {Egress: "open"},
		"idle":                      {Image: "machine:1", Idle: "an hour"},
		"idle in seconds":           {Image: "machine:1", Idle: "30s"},
		"idle as a bare number":     {Image: "machine:1", Idle: "60"},
		"idle without an image":     {Idle: "2h"},
		"skills without an image":   {SkillsConfigMap: "company-skills"},
		"skills ConfigMap name":     {Image: "machine:1", SkillsConfigMap: "Company Skills"},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, bad)
		}
	}
	// A machine reaches the control plane and nothing beyond it unless the
	// installation says otherwise — and says so in so many words.
	if !on.RestrictEgress() || on.EgressMode() != MachineEgressRestricted {
		t.Fatalf("a machine is open by default: %q", on.EgressMode())
	}
	for egress, restricted := range map[string]bool{"": true, "restricted": true, "open": false} {
		m := MachineSettings{Image: "machine:1", Egress: egress}
		if err := m.Validate(); err != nil || m.RestrictEgress() != restricted {
			t.Errorf("egress %q: restricted = %v (%v)", egress, m.RestrictEgress(), err)
		}
	}
	// What the installer writes is what the control plane reads.
	// A machine nobody uses stops after an hour unless the installation
	// names another time — or says, in so many words, never.
	for idle, want := range map[string]time.Duration{"": time.Hour, "60m": time.Hour, "2h": 2 * time.Hour, "90m": 90 * time.Minute, "never": 0} {
		m := MachineSettings{Image: "machine:1", Idle: idle}
		if err := m.Validate(); err != nil || m.IdleTimeout() != want {
			t.Errorf("idle %q: %s (%v), want %s", idle, m.IdleTimeout(), err, want)
		}
	}
	full := MachineSettings{Image: "machine:1", Storage: "20Gi", StorageClass: "fast", CPU: "500m", Memory: "2Gi", Egress: "open", Idle: "2h",
		SkillsConfigMap: "company-skills", SkillsDir: "/srv/donkey/skills"}
	if err := full.Validate(); err != nil {
		t.Fatal(err)
	}
	env := full.Env()
	if got := MachineSettingsFromEnv(func(key string) string { return env[key] }); got != full {
		t.Fatalf("round trip = %+v, want %+v", got, full)
	}
}

// Each runtime takes the installation's skills its own way, and says which
// when given the other's.
func TestMachineSkillsSettings(t *testing.T) {
	for _, tc := range []struct {
		runtime string
		m       MachineSettings
		ok      bool
	}{
		{"kubernetes", MachineSettings{Image: "machine:1"}, true},
		{"kubernetes", MachineSettings{Image: "machine:1", SkillsConfigMap: "company-skills"}, true},
		{"kubernetes", MachineSettings{Image: "machine:1", SkillsDir: "/srv/donkey/skills"}, false},
		{"docker", MachineSettings{Image: "machine:1", SkillsDir: "/srv/donkey/skills"}, true},
		{"docker", MachineSettings{Image: "machine:1", SkillsDir: "skills"}, false},
		{"docker", MachineSettings{Image: "machine:1", SkillsConfigMap: "company-skills"}, false},
	} {
		if err := tc.m.ValidateRuntime(tc.runtime); (err == nil) != tc.ok {
			t.Errorf("%s %+v: %v", tc.runtime, tc.m, err)
		}
	}
	for name, ok := range map[string]bool{
		"donkey": true, "donkey-azure": true, "pdf2text": true,
		"": false, "Donkey": false, "-donkey": false, "donkey-": false, "donkey--azure": false,
		"..data": false, "donkey.md": false, "a/b": false, strings.Repeat("a", 65): false,
	} {
		if ValidSkillName(name) != ok {
			t.Errorf("ValidSkillName(%q) = %v", name, !ok)
		}
	}
}

// The control plane's credential at a machine is its own: neither derivable
// from the gateway's nor the same for two machines.
func TestMachineControlToken(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	control := MachineControlToken(key, "m0000000000000001")
	if control != MachineControlToken(key, "m0000000000000001") || len(control) != 64 {
		t.Fatalf("credential = %q", control)
	}
	if control == MachineGuardToken(key, "m0000000000000001") {
		t.Fatal("the control plane and the gateway present the same credential")
	}
	if control == MachineControlToken(key, "m0000000000000002") {
		t.Fatal("two machines share a credential")
	}
}

func TestMachineFolderNames(t *testing.T) {
	for _, name := range []string{"shop", "shop-2", "My.App_v2", "0", strings.Repeat("a", 63)} {
		if !ValidMachineFolder(name) || !SafeMachineFolder(name) {
			t.Errorf("%q refused", name)
		}
	}
	for _, name := range []string{"", ".", "..", ".git", "-shop", "my shop", "shop/src", `shop\src`, "söp", strings.Repeat("a", 64)} {
		if ValidMachineFolder(name) {
			t.Errorf("%q accepted for a new folder", name)
		}
	}
	// A folder that is already there only has to stay inside the workspace
	// and in sight.
	for _, name := range []string{"my shop", "söp", "Shop (old)", "-shop"} {
		if !SafeMachineFolder(name) {
			t.Errorf("%q refused for a folder that exists", name)
		}
	}
	for _, name := range []string{"", ".", "..", ".git", "shop/src", `shop\src`, "a\x00b", "a\nb", strings.Repeat("a", 256)} {
		if SafeMachineFolder(name) {
			t.Errorf("%q accepted", name)
		}
	}
}

// Machines that run in their owners' browsers take a disk image instead of a
// container image, and none of the settings that are a container's: one that
// would quietly do nothing is refused.
func TestBrowserMachineSettings(t *testing.T) {
	on := MachineSettings{Kind: MachineKindBrowser, Image: "/images/machine.erofs.zst"}
	if err := on.Validate(); err != nil {
		t.Fatal(err)
	}
	if !on.Enabled() || !on.Browser() || on.KindName() != MachineKindBrowser {
		t.Fatalf("settings = %+v", on)
	}
	if (MachineSettings{Image: "machine:1"}).Browser() || (MachineSettings{Image: "machine:1"}).KindName() != MachineKindContainer {
		t.Error("machines run in browsers without the installation saying so")
	}
	// The tab pays for the memory, and a WebAssembly guest has a ceiling.
	if on.MemoryLimit() != DefaultBrowserMachineMemory || on.BrowserMemoryMiB() != 2048 {
		t.Errorf("memory = %s, %d MiB", on.MemoryLimit(), on.BrowserMemoryMiB())
	}
	if on.BrowserStorageBytes() != 10<<30 {
		t.Errorf("storage = %d", on.BrowserStorageBytes())
	}
	for _, ok := range []MachineSettings{
		{Kind: MachineKindBrowser, Image: "https://downloads.example.com/donkey/machine.erofs.zst"},
		{Kind: MachineKindBrowser, Image: "http://files.internal/machine.erofs"},
		{Kind: MachineKindBrowser, Image: "/images/machine.erofs", Memory: "3968Mi", Storage: "40Gi", Egress: "open"},
		{Kind: MachineKindBrowser, Image: "/images/machine.erofs", Memory: "512Mi"},
		{Kind: MachineKindContainer, Image: "machine:1"},
	} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	for name, bad := range map[string]MachineSettings{
		"a kind there is none of":  {Kind: "vm", Image: "machine:1"},
		"a kind without an image":  {Kind: MachineKindBrowser},
		"a container image":        {Kind: MachineKindBrowser, Image: "ghcr.io/acme/donkey-machine:1"},
		"a relative path":          {Kind: MachineKindBrowser, Image: "images/machine.erofs"},
		"another scheme":           {Kind: MachineKindBrowser, Image: "oci://ghcr.io/acme/machine-disk:1"},
		"a disk image, containers": {Image: "/images/machine.erofs"},
		"too much memory":          {Kind: MachineKindBrowser, Image: "/m.erofs", Memory: "4Gi"},
		"too little memory":        {Kind: MachineKindBrowser, Image: "/m.erofs", Memory: "256Mi"},
		"cpu":                      {Kind: MachineKindBrowser, Image: "/m.erofs", CPU: "2"},
		"storage class":            {Kind: MachineKindBrowser, Image: "/m.erofs", StorageClass: "fast"},
		"idle":                     {Kind: MachineKindBrowser, Image: "/m.erofs", Idle: "2h"},
		"skills":                   {Kind: MachineKindBrowser, Image: "/m.erofs", SkillsConfigMap: "company-skills"},
		"skills directory":         {Kind: MachineKindBrowser, Image: "/m.erofs", SkillsDir: "/srv/skills"},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("%s: accepted %+v", name, bad)
		}
	}
	// What the installer writes is what the control plane reads.
	full := MachineSettings{Kind: MachineKindBrowser, Image: "https://example.com/machine.erofs.zst", Storage: "20Gi", Memory: "3Gi", Egress: "open"}
	env := full.Env()
	if got := MachineSettingsFromEnv(func(key string) string { return env[key] }); got != full {
		t.Fatalf("round trip = %+v, want %+v", got, full)
	}
	// donkey-server hands the image out. A Docker host's folder is mounted
	// into it; a pod has no such folder, so a cluster names an address.
	file := MachineSettings{Kind: MachineKindBrowser, Image: "/srv/donkey/images/machine.erofs.zst"}
	address := MachineSettings{Kind: MachineKindBrowser, Image: "https://example.com/machine.erofs.zst"}
	for _, tc := range []struct {
		runtime string
		m       MachineSettings
		ok      bool
	}{
		{"docker", file, true},
		{"docker", address, true},
		{"kubernetes", address, true},
		{"kubernetes", file, false},
		{"docker", MachineSettings{Kind: MachineKindBrowser, Image: "/machine.erofs.zst"}, false},
	} {
		if err := tc.m.ValidateRuntime(tc.runtime); (err == nil) != tc.ok {
			t.Errorf("%s %+v: %v", tc.runtime, tc.m, err)
		}
	}
	if image, dir := DockerBrowserMachineImage(file); image != DockerBrowserMachineImages+"/machine.erofs.zst" || dir != "/srv/donkey/images" {
		t.Errorf("a file on the host: served from %q, mounted from %q", image, dir)
	}
	if image, dir := DockerBrowserMachineImage(address); image != address.Image || dir != "" {
		t.Errorf("an address: %q, mounted from %q", image, dir)
	}
	if image, dir := DockerBrowserMachineImage(MachineSettings{Image: "machine:1"}); image != "machine:1" || dir != "" {
		t.Errorf("a container image: %q, mounted from %q", image, dir)
	}
	// The machines' address has one page that runs a machine, under a path
	// nothing a machine serves is expected at.
	if !strings.HasPrefix(BrowserMachineWorker, BrowserMachineAssets) || !strings.HasPrefix(BrowserMachineAssets, "/.donkey/") || !strings.HasSuffix(BrowserMachineAssets, "/") {
		t.Errorf("assets at %q, worker at %q", BrowserMachineAssets, BrowserMachineWorker)
	}
}
