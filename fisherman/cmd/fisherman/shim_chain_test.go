package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tuna-os/fisherman/internal/install"
	"github.com/tuna-os/fisherman/internal/recipe"
)

// The files of an ostree target's deployment are the source image's: they
// provide the shim chain without help from the host.
func TestInstallTargetShimFromDeployment(t *testing.T) {
	target := t.TempDir()
	dep := filepath.Join(target, "ostree/deploy/default/deploy/abc.0")
	for p, body := range map[string]string{
		filepath.Join(dep, install.DistroShimDir, "shimx64.efi.signed"):         "shim",
		filepath.Join(dep, install.DistroShimDir, "systemd-bootx64.efi.signed"): "signed-sdboot",
		// The origin file beside a deployment is not a tree.
		dep + ".origin": "[origin]\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var entry []string
	orig := addShimBootEntry
	t.Cleanup(func() { addShimBootEntry = orig })
	addShimBootEntry = func(disk, efiPart, label, loader string) error {
		entry = []string{disk, efiPart, label, loader}
		return nil
	}

	if err := installTargetShim(&recipe.Recipe{Disk: "/dev/sda"}, target, false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(target, "boot/efi/EFI/BOOT/BOOTX64.EFI"))
	if err != nil || string(b) != "shim" {
		t.Fatalf("BOOTX64.EFI = %q, %v", b, err)
	}
	want := []string{"/dev/sda", "/dev/sda1", "Linux", `\EFI\BOOT\BOOTX64.EFI`}
	if len(entry) != 4 || entry[0] != want[0] || entry[1] != want[1] || entry[2] != want[2] || entry[3] != want[3] {
		t.Errorf("boot entry = %q, want %q", entry, want)
	}
}
