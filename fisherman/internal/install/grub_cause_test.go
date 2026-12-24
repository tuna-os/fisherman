package install

import (
	"os/exec"
	"strings"
	"testing"
)

// tuna-os/fisherman#565: bootupctl dumps its command after grub2-install
// fails, which pushed the grub2-install line out of the retained tail.
func TestFailureNamesGrubInstallError(t *testing.T) {
	cmd := exec.Command("sh", "-c", `
echo 'grub2-install: warning: Embedding is not possible.'
echo 'grub2-install: error: will not proceed with blocklists.'
i=0; while [ $i -lt 40 ]; do echo "    dump line $i"; i=$((i+1)); done
exit 1`)
	err := runWithSubsteps(cmd)
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	cause := strings.Index(msg, "grub2-install: error: will not proceed with blocklists.")
	tail := strings.Index(msg, "last output:")
	// Before the tail: the error event cuts a long message at its end.
	if cause < 0 || tail < 0 || cause > tail {
		t.Errorf("grub2-install error not named ahead of the tail:\n%s", msg)
	}
}
