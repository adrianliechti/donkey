package docker

import (
	"context"
	"fmt"
	"time"

	"github.com/adrianliechti/donkey/internal/config"

	rt "github.com/adrianliechti/donkey/pkg/runtime"
)

// Machines that run in their owners' browsers (machines.kind: browser). The
// engine runs nothing for one. What is kept is its record — the one a
// container machine has too — which is where donkey-ai reads the model
// tokens it accepts, and only while the machine is there.

var _ rt.BrowserMachineProvider = (*Runtime)(nil)

type browserMachines struct{ r *Runtime }

func (r *Runtime) BrowserMachines() rt.BrowserMachines { return browserMachines{r} }

func (m browserMachines) Endpoints() rt.MachineEndpoints {
	return rt.MachineEndpoints{API: m.r.machineAPIURL(), AI: m.r.aiProxyURL(), Packages: m.r.machinePackagesURL()}
}

func (m browserMachines) Admit(_ context.Context, id, aiToken string, until time.Time) error {
	if !config.ValidMachineID(id) {
		return fmt.Errorf("%q is not a machine", id)
	}
	record := machineRecord{Env: map[string]string{
		rt.MachineAIKey:        aiToken,
		"OPENAI_BASE_URL":      m.r.aiProxyURL(),
		rt.MachineAIExpiresKey: until.UTC().Format(time.RFC3339),
	}}
	return m.r.state.writeRecord(record, machineRecords, id)
}

// admitted is the token the machine's record holds, while it still counts.
func (m browserMachines) admitted(id string) (string, error) {
	if !config.ValidMachineID(id) {
		return "", fmt.Errorf("%q is not a machine", id)
	}
	var record machineRecord
	found, err := m.r.state.readRecord(&record, machineRecords, id)
	if err != nil || !found {
		return "", err
	}
	if !rt.MachineAIAdmitted(record.Env[rt.MachineAIExpiresKey], time.Now()) {
		return "", nil
	}
	return record.Env[rt.MachineAIKey], nil
}

func (m browserMachines) Renew(ctx context.Context, id, aiToken string, until time.Time) error {
	current, err := m.admitted(id)
	if err != nil {
		return err
	}
	if current != "" && current != aiToken {
		return rt.ErrMachineSuperseded
	}
	return m.Admit(ctx, id, aiToken, until)
}

func (m browserMachines) Withdraw(_ context.Context, id, aiToken string) error {
	current, err := m.admitted(id)
	if err != nil {
		return err
	}
	if current != "" && current != aiToken {
		return nil
	}
	return m.r.state.remove(machineRecords, id)
}
