package install

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func put(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func get(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// shimImage is an image root with a distro shim and a signed systemd-boot.
func shimImage(t *testing.T, osRelease string) string {
	t.Helper()
	root := t.TempDir()
	put(t, filepath.Join(root, DistroShimDir, "shimx64.efi.signed"), "shim")
	put(t, filepath.Join(root, "usr/lib/systemd/boot/efi/systemd-bootx64.efi.signed"), "signed-sdboot")
	put(t, filepath.Join(root, "usr/lib/os-release"), osRelease)
	return root
}

func TestShimChain_Present(t *testing.T) {
	for _, tc := range []struct{ osRelease, second string }{
		{"ID=debian\n", "grubx64.efi"},
		{"ID=\"opensuse-tumbleweed\"\nID_LIKE=\"opensuse suse\"\n", "grub.efi"},
	} {
		root := shimImage(t, tc.osRelease)
		efi := t.TempDir()
		put(t, filepath.Join(efi, "EFI/BOOT/BOOTX64.EFI"), "unsigned-sdboot")
		empty := t.TempDir()

		loader, from, err := installShimChain(efi, "amd64", []string{empty, root})
		if err != nil {
			t.Fatal(err)
		}
		if loader != `\EFI\BOOT\BOOTX64.EFI` || from != root {
			t.Errorf("loader, root = %q, %q", loader, from)
		}
		if got := get(filepath.Join(efi, "EFI/BOOT/BOOTX64.EFI")); got != "shim" {
			t.Errorf("BOOTX64.EFI = %q, want shim", got)
		}
		if got := get(filepath.Join(efi, "EFI/BOOT", tc.second)); got != "signed-sdboot" {
			t.Errorf("%s = %q", tc.second, got)
		}
		if _, err := os.Stat(filepath.Join(efi, "loader/keys")); err == nil {
			t.Error("loader/keys was added")
		}
	}
}

func TestShimChain_Absent(t *testing.T) {
	noShim := shimImage(t, "ID=debian\n")
	if err := os.RemoveAll(filepath.Join(noShim, DistroShimDir)); err != nil {
		t.Fatal(err)
	}
	unsigned := shimImage(t, "ID=debian\n")
	if err := os.Remove(filepath.Join(unsigned, "usr/lib/systemd/boot/efi/systemd-bootx64.efi.signed")); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{noShim, unsigned} {
		efi := t.TempDir()
		put(t, filepath.Join(efi, "EFI/BOOT/BOOTX64.EFI"), "sdboot")
		loader, _, err := installShimChain(efi, "amd64", []string{root})
		if err != nil || loader != "" {
			t.Fatalf("loader, err = %q, %v", loader, err)
		}
		if got := get(filepath.Join(efi, "EFI/BOOT/BOOTX64.EFI")); got != "sdboot" {
			t.Errorf("BOOTX64.EFI = %q, want it unchanged", got)
		}
	}
}

func TestShimChain_CopyFails(t *testing.T) {
	root := shimImage(t, "ID=debian\n")
	efi := t.TempDir()
	// A directory where the loader goes: the copy cannot open it.
	if err := os.MkdirAll(filepath.Join(efi, "EFI/BOOT/BOOTX64.EFI"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := installShimChain(efi, "amd64", []string{root})
	if err == nil || !strings.Contains(err.Error(), "copying shim chain") {
		t.Fatalf("err = %v", err)
	}
}
