package varlinkapi

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	fsinstall "github.com/tuna-os/fisherman/internal/install"
)

// efiArch is the architecture part of this host's EFI file names.
func efiArch() string {
	if runtime.GOARCH == "arm64" {
		return "aa64"
	}
	return "x64"
}

// bootloaderRun is an installRun at the bootloader step, with a copied ESP
// that holds espFile and a medium that ships a distro shim.
func bootloaderRun(t *testing.T, espFile string) (*installRun, *installFixture, string) {
	t.Helper()
	fx := newInstallFixture(t, false)
	image := t.TempDir()
	for p, body := range map[string]string{
		filepath.Join(fsinstall.DistroShimDir, "shim"+efiArch()+".efi.signed"):         "shim",
		filepath.Join(fsinstall.DistroShimDir, "systemd-boot"+efiArch()+".efi.signed"): "signed-sdboot",
	} {
		writeTree(t, filepath.Join(image, p), body)
	}
	fx.real.ImageRoot = image
	c := &installRun{r: fx.real, rep: &recReporter{}, work: filepath.Join(fx.work, "install-1"),
		step: StepBootloader, espPartNo: 1, plan: InstallPlan{Disk: Disk{Path: "/dev/fake1"}}}
	writeTree(t, filepath.Join(c.mnt("efi"), espFile), "copied")
	return c, fx, c.mnt("efi")
}

func writeTree(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBootloaderInstallsShimOnSystemdBootTarget(t *testing.T) {
	c, fx, efi := bootloaderRun(t, "EFI/systemd/systemd-boot"+efiArch()+".efi")
	fallback := "BOOT" + strings.ToUpper(efiArch()) + ".EFI"
	if err := c.bootloader(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(efi, "EFI/BOOT", fallback)); got != "shim" {
		t.Errorf("%s = %q", fallback, got)
	}
	if got := fx.cmd.normalized(); !strings.Contains(got, "efibootmgr") || !strings.Contains(got, `\EFI\BOOT\`+fallback) {
		t.Errorf("no firmware entry for shim:\n%s", got)
	}
}

func TestBootloaderLeavesGrubTargetAlone(t *testing.T) {
	c, _, efi := bootloaderRun(t, "EFI/fedora/grub.cfg")
	c.boot = "/dev/fake1p2"
	if err := c.bootloader(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(efi, "EFI/BOOT")); !os.IsNotExist(err) {
		t.Errorf("EFI/BOOT was written on a GRUB target: %v", err)
	}
}

func TestBootloaderShimCopyFailureStopsTheInstall(t *testing.T) {
	c, _, _ := bootloaderRun(t, "EFI/BOOT/BOOT"+strings.ToUpper(efiArch())+".EFI/in-the-way")
	writeTree(t, filepath.Join(c.mnt("efi"), "loader/entries/a.conf"), "title a\n")
	err := c.bootloader(context.Background())
	if err == nil || !strings.Contains(err.Error(), "shim") {
		t.Fatalf("err = %v", err)
	}
}
