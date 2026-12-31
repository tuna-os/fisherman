package install

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A composefs install from a registry tag copies the shim files out of the
// source image with a second run of its container.
func TestBootcInstallReadsShimFromSourceImage(t *testing.T) {
	for _, fail := range []bool{false, true} {
		oldCmd, oldExport, oldDriver := CommandFn, SkopeoExportOCIFn, selectStorageDriverFn
		t.Cleanup(func() { CommandFn, SkopeoExportOCIFn, selectStorageDriverFn = oldCmd, oldExport, oldDriver })
		SkopeoExportOCIFn = func(string, string, string) error { return nil }
		selectStorageDriverFn = func(string) (string, string) { return "overlay", "fixture" }
		var runs [][]string
		CommandFn = func(name string, args ...string) *exec.Cmd {
			all := append([]string{name}, args...)
			if slices.Contains(all, "run") {
				runs = append(runs, all)
				if fail && slices.Contains(all, "--entrypoint") {
					return exec.Command("false")
				}
			}
			return exec.Command("true")
		}
		dir := t.TempDir()
		shimDir := filepath.Join(dir, "scratch", "shim-source")
		// A copy an earlier install left behind is not this image's.
		stale := filepath.Join(shimDir, "stale")
		if err := os.MkdirAll(stale, 0o755); err != nil {
			t.Fatal(err)
		}
		err := BootcInstall(Options{SourceImgref: "ghcr.io/example/os:stable", ComposeFsBackend: true,
			Bootloader: "systemd", Target: filepath.Join(dir, "target"),
			ScratchDir: filepath.Join(dir, "scratch"), ShimSourceDir: shimDir})
		if fail != errors.Is(err, ErrShimSource) || (!fail && err != nil) {
			t.Fatalf("fail=%v: err = %v", fail, err)
		}
		if _, err := os.Stat(stale); !os.IsNotExist(err) {
			t.Errorf("the earlier copy is still there: %v", err)
		}
		if len(runs) != 2 {
			t.Fatalf("podman runs = %q", runs)
		}
		got := strings.Join(runs[1], " ")
		for _, want := range []string{"--root " + filepath.Join(dir, "scratch", "containers-root"),
			"-v " + shimDir + ":/fisherman-shim", "--entrypoint /bin/sh oci:" + filepath.Join(dir, "scratch", "oci-cache")} {
			if !strings.Contains(got, want) {
				t.Errorf("second run lacks %q: %s", want, got)
			}
		}
	}
}

// The script that runs in the source image copies what InstallShimChain reads,
// following symlinks, and nothing from an image without a shim.
func TestShimSourceScript(t *testing.T) {
	image, out := t.TempDir(), t.TempDir()
	run := func() {
		t.Helper()
		if b, err := exec.Command("sh", "-c", shimSourceScript, "sh", image, out).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, b)
		}
	}
	write := func(p, body string) {
		t.Helper()
		p = filepath.Join(image, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("usr/lib/os-release", "ID=opensuse\n")
	run()
	if got, _ := os.ReadDir(out); len(got) != 0 {
		t.Fatalf("copied from an image without a shim: %v", got)
	}

	write(filepath.Join(DistroShimDir, "shimx64.efi"), "shim")
	write("usr/lib/systemd/boot/efi/systemd-bootx64.efi.signed", "sdboot")
	if err := os.MkdirAll(filepath.Join(image, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../usr/lib/os-release", filepath.Join(image, "etc/os-release")); err != nil {
		t.Fatal(err)
	}
	run()
	efi := t.TempDir()
	if _, _, err := installShimChain(efi, "amd64", []string{out}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"BOOTX64.EFI": "shim", "grub.efi": "sdboot"} {
		if b, err := os.ReadFile(filepath.Join(efi, "EFI/BOOT", name)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v", name, b, err)
		}
	}
}
