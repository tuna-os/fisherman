package install

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/tuna-os/fisherman/internal/progress"
)

// The shim chain of a systemd-boot target (#617). `bootctl install` and bootc
// put only systemd-boot on the ESP, which firmware with the Microsoft keys
// refuses with Secure Boot on. An image that ships a distro-signed shim and a
// signed systemd-boot gets shim as the fallback loader, with systemd-boot
// beside it under the name shim starts. No key or certificate is enrolled.
// Later updates of shim on the installed system are not covered.

// DistroShimDir is where an image ships its distro-signed shim. It is the
// path tunaOS plans for tuna-os/tunaOS#4955.
const DistroShimDir = "/usr/lib/tunaos/secure-boot/distro"

// ErrShimSource: the source image's shim files could not be copied out of it.
var ErrShimSource = errors.New("reading the source image's Secure Boot shim")

// shimSourceScript runs in the source image's container. It copies the files
// InstallShimChain reads from the image root $1 into the directory $2,
// following symlinks, and nothing from an image without a distro shim.
const shimSourceScript = `set -e
[ -d "$1` + DistroShimDir + `" ] || exit 0
for p in ` + DistroShimDir + ` /usr/lib/systemd/boot/efi /etc/os-release /usr/lib/os-release; do
	[ -e "$1$p" ] || continue
	mkdir -p "$2$(dirname "$p")"
	cp -rL "$1$p" "$2$p"
done
`

// InstallShimChain puts the shim chain of the first image root that has one
// on the ESP at efiDir. It returns the loader path for a firmware boot entry
// and the image root used. Both are empty, and the ESP is unchanged, when no
// root provides a shim and a signed systemd-boot.
func InstallShimChain(efiDir string, imageRoots []string) (loader, root string, err error) {
	return installShimChain(efiDir, runtime.GOARCH, imageRoots)
}

// DeploymentRoots returns the ostree deployment trees of an installed target:
// the files of the source image. A composefs target has none; its shim files
// are copied out of the source image (Options.ShimSourceDir).
func DeploymentRoots(targetMount string) []string {
	var roots []string
	for _, ostree := range []string{"ostree", "sysroot/ostree"} {
		m, _ := filepath.Glob(filepath.Join(targetMount, ostree, "deploy", "*", "deploy", "*"))
		for _, d := range m {
			// The <deployment>.origin files sit beside the trees.
			if fi, err := os.Stat(d); err == nil && fi.IsDir() {
				roots = append(roots, d)
			}
		}
	}
	return roots
}

// OSRelease returns one key of the os-release of the image at root, unquoted;
// "" when absent.
func OSRelease(root, key string) string {
	for _, rel := range []string{"etc/os-release", "usr/lib/os-release"} {
		data, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
			if !ok || k != key {
				continue
			}
			if unq, err := strconv.Unquote(v); err == nil && strings.HasPrefix(v, `"`) {
				return unq
			}
			return strings.Trim(v, "'")
		}
	}
	return ""
}

// firstFile returns the first of the paths that exists, "" when none does.
func firstFile(paths ...string) (string, error) {
	for _, p := range paths {
		switch _, err := os.Stat(p); {
		case err == nil:
			return p, nil
		case !errors.Is(err, fs.ErrNotExist):
			return "", err
		}
	}
	return "", nil
}

func installShimChain(efiDir, goarch string, imageRoots []string) (string, string, error) {
	arch := "x64"
	if goarch == "arm64" {
		arch = "aa64"
	}
	vendorName, fallbackName := systemdBootNames(goarch)
	for _, root := range imageRoots {
		distro := filepath.Join(root, DistroShimDir)
		shim, err := firstFile(
			filepath.Join(distro, "shim"+arch+".efi.signed"),
			filepath.Join(distro, "shim"+arch+".efi"))
		if err != nil {
			return "", "", fmt.Errorf("looking for the distro shim: %w", err)
		}
		if shim == "" {
			continue
		}
		// Shim starts only a signed second stage, so the unsigned
		// systemd-boot of /usr/lib/systemd is never a candidate.
		sdboot, err := firstFile(
			filepath.Join(distro, vendorName+".signed"),
			filepath.Join(distro, vendorName),
			filepath.Join(root, "usr/lib/systemd/boot/efi", vendorName+".signed"))
		if err != nil {
			return "", "", fmt.Errorf("looking for the signed systemd-boot: %w", err)
		}
		if sdboot == "" {
			progress.Info(fmt.Sprintf("Warning: %s has no signed systemd-boot beside it; the shim is not installed", shim))
			continue
		}

		// The file name shim starts: grub.efi on openSUSE, grub<arch>.efi
		// on Debian and the others.
		second := "grub" + arch + ".efi"
		if strings.Contains(OSRelease(root, "ID")+" "+OSRelease(root, "ID_LIKE"), "suse") {
			second = "grub.efi"
		}
		bootDir := filepath.Join(efiDir, "EFI", "BOOT")
		if err := os.MkdirAll(bootDir, 0o755); err != nil {
			return "", "", fmt.Errorf("copying shim to the ESP: %w", err)
		}
		// The second stage first: shim never lands without what it starts.
		for _, f := range []struct{ src, name string }{{sdboot, second}, {shim, fallbackName}} {
			if err := copyFile(f.src, filepath.Join(bootDir, f.name)); err != nil {
				return "", "", fmt.Errorf("copying shim chain: %s to EFI/BOOT/%s: %w", f.src, f.name, err)
			}
		}
		progress.Info(fmt.Sprintf("Secure Boot: installed shim from %s with systemd-boot as %s", shim, second))
		return `\EFI\BOOT\` + fallbackName, root, nil
	}
	return "", "", nil
}
