package varlinkapi

// PlannedSteps returns the steps an install of plan runs, in order. The
// service and every Executor use it, so the step list a frontend sees is
// the same whatever the backend.
func PlannedSteps(plan InstallPlan) []string {
	var out []string
	for _, s := range StepIDs {
		switch s {
		case StepLUKS:
			if plan.Encryption.Type == "" || plan.Encryption.Type == "none" {
				continue
			}
		case StepTPM2Enroll:
			if plan.Encryption.Type != "tpm2_luks" && plan.Encryption.Type != "tpm2_luks_passphrase" {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

// The weights are each step's share of the whole install, in percent. They
// are estimates that shape the bar, like the weights of the legacy pipeline.
// The bytes move in partition when the medium is copied (systemd-repart), and
// in install_os when the running system moves to the disk.
var (
	copyWeights = map[string]int{
		StepValidateDevice: 1,
		StepPartition:      72,
		StepLUKS:           4,
		StepTPM2Enroll:     1,
		StepMount:          5,
		StepInstallOS:      1, // the copy is only checked
		StepConfigure:      3,
		StepPostFixups:     6,
		StepBootloader:     2,
		StepFinalize:       5,
		StepCleanup:        0,
	}
	migrateWeights = map[string]int{
		StepValidateDevice: 2,
		StepPartition:      5,
		StepLUKS:           5,
		StepTPM2Enroll:     3,
		StepMount:          2,
		StepInstallOS:      65,
		StepConfigure:      5,
		StepPostFixups:     5,
		StepBootloader:     6,
		StepFinalize:       2,
		StepCleanup:        0,
	}
)
