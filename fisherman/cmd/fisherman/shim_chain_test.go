package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/tuna-os/fisherman/internal/install"
	"github.com/tuna-os/fisherman/internal/recipe"
)

// shimImage writes the shim chain files of this host's architecture under root.
func shimImage(t *testing.T, root string) {
	t.Helper()
	arch := "x64"
	if runtime.GOARCH == "arm64" {
		arch = "aa64"
	}
	for name, body := range map[string]string{
		"shim" + arch + ".efi.signed":         "shim",
		"systemd-boot" + arch + ".efi.signed": "signed-sdboot",
	} {
		p := filepath.Join(root, install.DistroShimDir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// runTargetShim runs installTargetShim and checks that shim is the fallback
// loader and has the firmware boot entry.
func runTargetShim(t *testing.T, target, imageCopy string, sourceIsHost bool) {
	t.Helper()
	var entry []string
	orig := addShimBootEntry
	t.Cleanup(func() { addShimBootEntry = orig })
	addShimBootEntry = func(disk, efiPart, label, loader string) error {
		entry = []string{disk, efiPart, label, loader}
		return nil
	}

	if err := installTargetShim(&recipe.Recipe{Disk: "/dev/sda"}, target, imageCopy, sourceIsHost); err != nil {
		t.Fatal(err)
	}
	fallback := "BOOTX64.EFI"
	if runtime.GOARCH == "arm64" {
		fallback = "BOOTAA64.EFI"
	}
	b, err := os.ReadFile(filepath.Join(target, "boot/efi/EFI/BOOT", fallback))
	if err != nil || string(b) != "shim" {
		t.Fatalf("%s = %q, %v", fallback, b, err)
	}
	want := []string{"/dev/sda", "/dev/sda1", "Linux", `\EFI\BOOT\` + fallback}
	if !slices.Equal(entry, want) {
		t.Errorf("boot entry = %q, want %q", entry, want)
	}
}

// The files of an ostree target's deployment are the source image's: they
// provide the shim chain without help from the host.
func TestInstallTargetShimFromDeployment(t *testing.T) {
	target := t.TempDir()
	dep := filepath.Join(target, "ostree/deploy/default/deploy/abc.0")
	shimImage(t, dep)
	// The origin file beside a deployment is not a tree.
	if err := os.WriteFile(dep+".origin", []byte("[origin]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTargetShim(t, target, "", false)
}

// A composefs target has no tree: the files copied out of the source image
// provide the chain.
func TestInstallTargetShimFromImageCopy(t *testing.T) {
	imageCopy := t.TempDir()
	shimImage(t, imageCopy)
	runTargetShim(t, t.TempDir(), imageCopy, false)
}

// When bootc installed the running system, its files provide the chain.
func TestInstallTargetShimFromHost(t *testing.T) {
	host := t.TempDir()
	shimImage(t, host)
	orig := hostImageRoot
	t.Cleanup(func() { hostImageRoot = orig })
	hostImageRoot = func() string { return host }
	runTargetShim(t, t.TempDir(), "", true)

	// Another source never takes the host's shim.
	target := t.TempDir()
	if err := installTargetShim(&recipe.Recipe{Disk: "/dev/sda"}, target, "", false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "boot/efi/EFI")); !os.IsNotExist(err) {
		t.Errorf("the host's shim reached the target of another source: %v", err)
	}
}

// The install phase asks bootc for the source image's shim files, hands
// the same directory to the shim step, and offers the host's files only when
// the source is the running system.
func TestInstallPhaseShimSource(t *testing.T) {
	for _, tt := range []struct {
		name, source string
		established  bool
		host         string
	}{
		{"the live root", "", false, "source-is-host=true"},
		{"a registry tag", "ghcr.io/example/os:stable", false, "source-is-host=false"},
		{"a registry tag the host booted", "ghcr.io/example/os:stable", true, "source-is-host=false"},
		{"a media input", "oci:/run/media/layout", false, "source-is-host=false"},
		{"a reused source", "containers-storage:localhost/fisherman-reuse:1111", false, "source-is-host=false"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, in := installVariant(t, "systemd-boot composefs")
			in.sourceImgref = tt.source
			in.sourceRoot = install.SourceRoot{Established: tt.established}
			p := &installRecorder{}
			var asked string
			ops := p.ops()
			boot := ops.bootcInstall
			ops.bootcInstall = func(o install.Options) error { asked = o.ShimSourceDir; return boot(o) }
			if _, err := installPhase(r, p.sequencerAt(r, in.imageCheck.NeedsPull, stepInstallOS), in, ops); err != nil {
				t.Fatal(err)
			}
			if asked != "/var/fisherman-tmp/shim-source" {
				t.Errorf("ShimSourceDir = %q", asked)
			}
			want := "shimChain /mnt/fisherman-target image-copy=" + asked + " " + tt.host
			if !slices.Contains(p.log, want) {
				t.Errorf("log %q, want the line %q", p.log, want)
			}
		})
	}
}

// A source image whose shim cannot be read stops the install as a
// bootloader failure.
func TestInstallPhaseShimSourceUnreadable(t *testing.T) {
	r, in := installVariant(t, "systemd-boot composefs")
	p := &installRecorder{}
	ops := p.ops()
	ops.bootcInstall = func(install.Options) error { return install.ErrShimSource }
	_, err := installPhase(r, p.sequencerAt(r, in.imageCheck.NeedsPull, stepInstallOS), in, ops)
	if err == nil || !strings.Contains(err.Error(), "Secure Boot shim") {
		t.Fatalf("err = %v", err)
	}
}
