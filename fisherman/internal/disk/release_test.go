package disk_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuna-os/fisherman/internal/disk"
)

func writeSwaps(t *testing.T, content string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "swaps")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	disk.SetProcSwapsPath(p)
	t.Cleanup(func() { disk.SetProcSwapsPath("/proc/swaps") })
}

const arrayLsblk = `{"blockdevices":[
 {"name":"sda","maj:min":"8:0","type":"disk","children":[
   {"name":"sda1","maj:min":"8:1","type":"part","children":[
     {"name":"md127","maj:min":"9:127","type":"raid1"}]},
   {"name":"sda2","maj:min":"8:2","type":"part"}]}]}`

// TestReleaseStopsArraysAndSwap: an erase must release a RAID array and an
// active swap area, and /proc/mounts names neither.
func TestReleaseStopsArraysAndSwap(t *testing.T) {
	rec := setupRecorder(t)
	rec.host.lsblk = arrayLsblk
	writeMounts(t, "")
	writeSwaps(t, "Filename Type Size Used Priority\n/dev/sda2 partition 1024 0 -2\n")

	// The fake host keeps reporting the array, so Release must refuse.
	err := disk.Release("/dev/sda")
	if err == nil || !strings.Contains(err.Error(), "md127 (raid1)") || !strings.Contains(err.Error(), "/dev/sda2") {
		t.Fatalf("Release = %v, want it to name what still holds the disk", err)
	}
	var cmds []string
	for _, c := range rec.calls {
		cmds = append(cmds, c.name+" "+strings.Join(c.args, " "))
	}
	got := strings.Join(cmds, "\n")
	for _, want := range []string{"swapoff /dev/sda2", "mdadm --stop /dev/md127"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// TestReleaseFreeDisk: a disk with plain partitions and nothing on them.
func TestReleaseFreeDisk(t *testing.T) {
	setupRecorder(t)
	writeMounts(t, "")
	writeSwaps(t, "Filename Type Size Used Priority\n")
	if err := disk.Release("/dev/sda"); err != nil {
		t.Fatalf("Release = %v", err)
	}
}
