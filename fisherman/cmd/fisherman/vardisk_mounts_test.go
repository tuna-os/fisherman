package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tuna-os/fisherman/internal/probe"
	"github.com/tuna-os/fisherman/internal/recipe"
	"github.com/tuna-os/fisherman/internal/runner"
)

// tuna-os/fisherman#606: a manual layout has no `disk`, so nothing compared
// varDisk.disk with the disks under customMounts, and the install wiped the
// disk that held the new root. Plain files stand in for the devices.
func TestInstallProblemsVarDiskHoldsCustomMounts(t *testing.T) {
	stubTPM(t, false)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	node := func(name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link := func(to, name string) string {
		p := filepath.Join(dir, name)
		if err := os.Symlink(to, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sda, sdb, sdc := node("sda"), node("sdb"), node("sdc")
	esp, boot, root := node("sda1"), node("sda2"), node("sda3")
	raidPart, md, lv := node("sdc1"), node("md0"), node("dm-0")
	unlisted := node("sdz1")
	diskLink := link(sda, "by-id-disk")
	rootLink := link(root, "by-id-root")
	lvLink := link(lv, "vg-root")

	// sdc1 → RAID → LVM: the logical volume's whole disk is sdc.
	tree := fmt.Sprintf(`{"blockdevices":[
	 {"name":%q,"type":"disk","children":[{"name":%q,"type":"part"},{"name":%q,"type":"part"},{"name":%q,"type":"part"}]},
	 {"name":%q,"type":"disk"},
	 {"name":%q,"type":"disk","children":[{"name":%q,"type":"part",
	   "children":[{"name":%q,"type":"raid1","children":[{"name":%q,"type":"lvm"}]}]}]}]}`,
		sda, esp, boot, root, sdb, sdc, raidPart, md, lvLink)
	var lsblkErr error
	oldOutput := runner.OutputFn
	t.Cleanup(func() { runner.OutputFn = oldOutput })
	runner.OutputFn = func(name string, args ...string) ([]byte, error) {
		if name != "lsblk" {
			t.Errorf("unexpected host command %s %v", name, args)
		}
		return []byte(tree), lsblkErr
	}
	oldTarget, oldUEFI := hostTarget, hostUEFI
	t.Cleanup(func() { hostTarget, hostUEFI = oldTarget, oldUEFI })
	// Like the real probe, Device is the resolved node.
	hostTarget = func(path string) (probe.Target, error) {
		return probe.Target{Path: path, Device: resolveDevice(path), SizeBytes: probe.MinDiskBytes}, nil
	}
	hostUEFI = func() bool { return true }

	base := func(varDisk string, mounts ...string) *recipe.Recipe {
		r := &recipe.Recipe{Hostname: "h", Image: "ghcr.io/example/os:stable",
			VarDisk: &recipe.VarDiskSpec{Disk: varDisk},
			CustomMounts: []recipe.CustomMount{
				{Partition: esp, Target: "/boot/efi", Fstype: "fat32"},
				{Partition: boot, Target: "/boot", Fstype: "ext4"},
				{Partition: root, Target: "/", Fstype: "xfs"},
			}}
		for i, m := range mounts {
			r.CustomMounts[i].Partition = m
		}
		return r
	}
	same := []string{"varDisk.disk:var_disk_same_as_disk"}
	tests := []struct {
		name string
		r    *recipe.Recipe
		want []string
	}{
		{"parent disk", base(sda), same},
		{"parent disk by symlink", base(diskLink), same},
		{"partition by symlink", base(sda, esp, boot, rootLink), same},
		{"one partition on the disk", base(sdc, esp, boot, raidPart), same},
		{"through RAID and LVM", base(sdc, esp, boot, lv), same},
		{"a whole disk as a partition", base(sdb, esp, boot, sdb), same},
		{"different disk", base(sdb), nil},
		{"partition lsblk does not list", base(sdb, esp, boot, unlisted), []string{"varDisk.disk:var_disk_unverified"}},
		{"/var twice", func() *recipe.Recipe {
			r := base(sdb)
			r.CustomMounts = append(r.CustomMounts, recipe.CustomMount{Partition: raidPart, Target: "/var/", Fstype: "ext4"})
			return r
		}(), []string{"customMounts[3].target:custom_mount_target_duplicate"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := problemCodes(installProblems(tt.r)); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("installProblems = %v, want %v", got, tt.want)
			}
		})
	}

	lsblkErr = errors.New("lsblk failed")
	want := []string{"varDisk.disk:var_disk_unverified"}
	if got := problemCodes(installProblems(base(sdb))); !reflect.DeepEqual(got, want) {
		t.Errorf("installProblems without lsblk = %v, want %v", got, want)
	}
}
