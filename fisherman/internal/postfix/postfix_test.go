package postfix

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	oldRoot = "aaaaaaaa-1111-2222-3333-444444444444"
	newRoot = "bbbbbbbb-1111-2222-3333-444444444444"
	oldBoot = "cccccccc-1111-2222-3333-444444444444"
	newBoot = "dddddddd-1111-2222-3333-444444444444"
	oldESP  = "1234-ABCD"
	newESP  = "5678-EF01"
	luks    = "99999999-aaaa-bbbb-cccc-dddddddddddd"
)

// copyTree duplicates a fixture tree into a temp dir for tests that mutate.
func copyTree(t *testing.T, name string) string {
	t.Helper()
	dst := t.TempDir()
	out, err := runCopy("testdata/"+name, dst)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func runCopy(src, dst string) (string, error) {
	root := filepath.Join(dst, "root")
	if err := filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(root, rel)
		if fi.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, fi.Mode().Perm())
	}); err != nil {
		return "", err
	}
	return root, nil
}

type recorded struct {
	name string
	args []string
}

type fakeRunner struct {
	calls []recorded
	err   error
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) error {
	f.calls = append(f.calls, recorded{name, args})
	return f.err
}

func (f *fakeRunner) argv(name string) []string {
	for _, c := range f.calls {
		if c.name == name {
			return c.args
		}
	}
	return nil
}

// mountTree maps the copied fixture at root to a Target: the grub tree has
// a separate /boot, the systemd tree is ESP-only.
func mountTree(root, layout string) Target {
	if layout == "grub" {
		return Target{Root: root, Boot: filepath.Join(root, "boot"), EFI: filepath.Join(root, "efi")}
	}
	return Target{Root: root, EFI: filepath.Join(root, "efi")}
}

func uuidMap() map[string]string {
	return map[string]string{oldRoot: newRoot, oldBoot: newBoot, oldESP: newESP}
}

func TestApplyGrubLayout(t *testing.T) {
	root := copyTree(t, "grub")
	fake := &fakeRunner{}
	rep, err := Apply(context.Background(), Options{
		Target:   mountTree(root, "grub"),
		UUIDMap:  uuidMap(),
		LUKSUUID: luks,
		TPM2:     true,
		Disk:     "/dev/vda",
		ESPPArt:  "1",
		Grow:     true,
	}, fake.Run)
	if err != nil {
		t.Fatal(err)
	}

	entry := filepath.Join(root, "boot", "loader", "entries", "ostree-1-grub.conf")
	b, err := os.ReadFile(entry)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"root=UUID=" + newRoot,
		"rd.luks.name=" + luks + "=root",
		"rd.luks.options=" + luks + "=tpm2-device=auto,discard",
	} {
		if !strings.Contains(string(b), want) {
			t.Errorf("entry misses %q:\n%s", want, b)
		}
	}
	if strings.Contains(string(b), oldRoot) {
		t.Errorf("entry still names the old root:\n%s", b)
	}

	// The live entry is gone, and no entry keeps the live karg.
	if _, err := os.Stat(filepath.Join(root, "boot", "loader", "entries", "utah-live.conf")); !os.IsNotExist(err) {
		t.Error("live entry was not removed")
	}
	grubenv, err := os.ReadFile(filepath.Join(root, "boot", "grub2", "grubenv"))
	if err != nil {
		t.Fatal(err)
	}
	if len(grubenv) != 1024 || strings.Contains(string(grubenv), "saved_entry=utah-live") {
		t.Errorf("grubenv not scrubbed to 1024 bytes")
	}
	if !strings.Contains(string(grubenv), "boot_success=0") {
		t.Errorf("grubenv lost unrelated lines:\n%s", grubenv)
	}

	// GRUB configs and fstab name the fresh UUIDs.
	grubcfg, _ := os.ReadFile(filepath.Join(root, "boot", "grub2", "grub.cfg"))
	if !strings.Contains(string(grubcfg), newESP) || strings.Contains(string(grubcfg), oldESP) {
		t.Errorf("grub.cfg not rewritten:\n%s", grubcfg)
	}
	fstab, _ := os.ReadFile(filepath.Join(root, "ostree", "deploy", "fedora", "deploy", "abc123.0", "etc", "fstab"))
	for _, want := range []string{newRoot, newBoot, newESP} {
		if !strings.Contains(string(fstab), want) {
			t.Errorf("fstab misses %q:\n%s", want, fstab)
		}
	}

	crypttab, err := os.ReadFile(filepath.Join(root, "ostree", "deploy", "fedora", "deploy", "abc123.0", "etc", "crypttab"))
	if err != nil {
		t.Fatal(err)
	}
	want := "root UUID=" + luks + " none tpm2-device=auto,discard\n"
	if string(crypttab) != want {
		t.Errorf("crypttab = %q, want %q", crypttab, want)
	}

	// Privileged steps went through the runner with Utah's arguments.
	resize := fake.argv("btrfs")
	if len(resize) != 4 || resize[0] != "filesystem" || resize[3] != root {
		t.Errorf("btrfs resize argv = %v", resize)
	}
	boot := fake.argv("efibootmgr")
	joined := strings.Join(boot, " ")
	for _, want := range []string{"--create", "--disk /dev/vda", "--part 1", "--label TunaOS", `--loader \EFI\fedora\shimx64.efi`} {
		if !strings.Contains(joined, want) {
			t.Errorf("efibootmgr argv misses %q: %v", want, boot)
		}
	}

	if len(rep.Rewrote) == 0 || len(rep.Entries) == 0 || len(rep.Crypttabs) == 0 || rep.Loader == "" {
		t.Errorf("report is empty: %+v", rep)
	}
}

func TestApplySystemdLayout(t *testing.T) {
	root := copyTree(t, "systemd")
	fake := &fakeRunner{}
	rep, err := Apply(context.Background(), Options{
		Target:   mountTree(root, "systemd"),
		UUIDMap:  uuidMap(),
		LUKSUUID: luks,
		Disk:     "/dev/vda",
		ESPPArt:  "1",
	}, fake.Run)
	if err != nil {
		t.Fatal(err)
	}

	// gpt-auto entries carry no root= karg (dakota#1920): they still gain
	// rd.luks.name, and the entry is otherwise untouched.
	entry := filepath.Join(root, "efi", "loader", "entries", "ostree-1-sd.conf")
	b, err := os.ReadFile(entry)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "root=") {
		t.Errorf("gpt-auto entry gained a root= karg:\n%s", b)
	}
	if !strings.Contains(string(b), "rd.luks.name="+luks+"=root") {
		t.Errorf("gpt-auto entry misses rd.luks.name:\n%s", b)
	}
	if !strings.Contains(string(b), "rd.luks.options="+luks+"=discard") {
		t.Errorf("no-TPM entry wants plain discard:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(root, "efi", "loader", "entries", "utah-live.conf")); !os.IsNotExist(err) {
		t.Error("live entry was not removed")
	}

	// No shim on the ESP-only layout: no firmware entry, no efibootmgr call.
	if rep.Loader != "" {
		t.Errorf("loader = %q, want empty (no shim)", rep.Loader)
	}
	if fake.argv("efibootmgr") != nil {
		t.Errorf("efibootmgr must not run without shim: %v", fake.calls)
	}
	if fake.argv("btrfs") != nil {
		t.Errorf("grow is off: %v", fake.calls)
	}
}

func TestEnsureLUKSOptsIdempotent(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "test.conf")
	if err := os.WriteFile(entry, []byte("title T\noptions rw quiet\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureLUKSOpts(dir, luks, "", false); err != nil {
		t.Fatal(err)
	}
	touched, err := EnsureLUKSOpts(dir, luks, "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(touched) != 0 {
		t.Errorf("second run touched %v", touched)
	}
	b, _ := os.ReadFile(entry)
	if n := strings.Count(string(b), "rd.luks.name="); n != 1 {
		t.Errorf("rd.luks.name appears %d times:\n%s", n, b)
	}
}

func TestCheckMachineID(t *testing.T) {
	dir := t.TempDir()
	deploy := filepath.Join(dir, "d")
	if err := os.MkdirAll(filepath.Join(deploy, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CheckMachineID(deploy); err != nil {
		t.Errorf("missing machine-id is pristine: %v", err)
	}
	if err := os.WriteFile(filepath.Join(deploy, "etc", "machine-id"), []byte("uninitialized\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckMachineID(deploy); err != nil {
		t.Errorf("uninitialized is pristine: %v", err)
	}
	if err := os.WriteFile(filepath.Join(deploy, "etc", "machine-id"), []byte("9f3a2c1d\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CheckMachineID(deploy); err == nil {
		t.Error("a baked-in machine-id must fail")
	}
}

func TestFindDeployments(t *testing.T) {
	root := copyTree(t, "grub")
	deploys, err := FindDeployments(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(deploys) != 1 || !strings.HasSuffix(deploys[0], "abc123.0") {
		t.Errorf("deployments = %v", deploys)
	}
	if _, err := FindDeployments(t.TempDir()); err == nil {
		t.Error("no deployment must fail")
	}
}

func TestShimLoader(t *testing.T) {
	root := copyTree(t, "grub")
	loader, err := ShimLoader(filepath.Join(root, "efi"))
	if err != nil {
		t.Fatal(err)
	}
	if loader != `\EFI\fedora\shimx64.efi` {
		t.Errorf("loader = %q", loader)
	}
	loader, err = ShimLoader(filepath.Join(copyTree(t, "systemd"), "efi"))
	if err != nil {
		t.Fatal(err)
	}
	if loader != "" {
		t.Errorf("systemd-boot layout has no shim, got %q", loader)
	}
}

func TestRemoveMediumExtras(t *testing.T) {
	root, efi := t.TempDir(), t.TempDir()
	mk := func(p string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk(filepath.Join(efi, "EFI", "tunaos-live", "vmlinuz"))
	mk(filepath.Join(efi, "EFI", "fedora", "shimx64.efi"))
	mk(filepath.Join(root, "ostree/deploy/default/var/lib/extensions/medium-sysinstall.raw"))
	mk(filepath.Join(root, "ostree/deploy/default/var/lib/extensions/keep-me.raw"))
	mk(filepath.Join(root, "state/os/default/var/lib/extensions/medium-sysinstall.raw"))
	gone, err := RemoveMediumExtras(root, efi)
	if err != nil {
		t.Fatal(err)
	}
	if len(gone) != 3 {
		t.Errorf("removed %v, want the live dir and two sysexts", gone)
	}
	// paths under root are reported relative to it; the ESP is outside it here
	for _, want := range []string{
		filepath.Join(efi, "EFI", "tunaos-live"),
		"ostree/deploy/default/var/lib/extensions/medium-sysinstall.raw",
		"state/os/default/var/lib/extensions/medium-sysinstall.raw",
	} {
		if !slices.Contains(gone, want) {
			t.Errorf("removed %v, want it to list %s", gone, want)
		}
	}
	for _, p := range []string{
		filepath.Join(efi, "EFI", "tunaos-live"),
		filepath.Join(root, "ostree/deploy/default/var/lib/extensions/medium-sysinstall.raw"),
		filepath.Join(root, "state/os/default/var/lib/extensions/medium-sysinstall.raw"),
	} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("%s survived", p)
		}
	}
	for _, p := range []string{
		filepath.Join(efi, "EFI", "fedora", "shimx64.efi"),
		filepath.Join(root, "ostree/deploy/default/var/lib/extensions/keep-me.raw"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed: %v", p, err)
		}
	}
	// a second run finds nothing and does not fail
	if gone, err := RemoveMediumExtras(root, efi); err != nil || len(gone) != 0 {
		t.Errorf("second run = %v, %v", gone, err)
	}
}

func TestGrowRoot(t *testing.T) {
	for _, c := range []struct {
		fs, dev, want string
		wantErr       bool
	}{
		{"", "", "btrfs filesystem resize max /mnt", false},
		{"btrfs", "", "btrfs filesystem resize max /mnt", false},
		{"xfs", "", "xfs_growfs /mnt", false},
		{"ext4", "/dev/mapper/r", "resize2fs /dev/mapper/r", false},
		{"ext4", "", "", true},
		{"zfs", "", "", true},
	} {
		var got string
		err := growRoot(context.Background(), Options{Target: Target{Root: "/mnt"}, RootFS: c.fs, RootDev: c.dev},
			func(_ context.Context, name string, args ...string) error {
				got = name + " " + strings.Join(args, " ")
				return nil
			})
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("fs %q: ran %q, err %v; want %q (err %v)", c.fs, got, err, c.want, c.wantErr)
		}
	}
}

// TestEnsureLUKSOptsAddsRootWhenAbsent: an entry with no root= (composefs on
// Ubuntu, ext4 root in LUKS) gets root=UUID= of the unlocked filesystem, so
// the initramfs mounts it after the unlock; an existing root= stays; a second
// run changes nothing; no root UUID adds nothing.
func TestEnsureLUKSOptsAddsRootWhenAbsent(t *testing.T) {
	const root = "bffd2f69-0000-4000-8000-000000000001"
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	none := write("a.conf", "title A\noptions rw rhgb quiet composefs=abc rootflags=noatime\n")
	has := write("b.conf", "title B\noptions rw root=UUID=keep-me composefs=abc\n")
	if _, err := EnsureLUKSOpts(dir, luks, "", false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(none); strings.Contains(string(b), "root=UUID") {
		t.Errorf("root= added with no root UUID:\n%s", b)
	}
	// reset a.conf to the state before the LUKS karg
	write("a.conf", "title A\noptions rw rhgb quiet composefs=abc rootflags=noatime\n")
	write("b.conf", "title B\noptions rw root=UUID=keep-me composefs=abc\n")
	if _, err := EnsureLUKSOpts(dir, luks, root, true); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(none)
	if !strings.Contains(string(a), " root=UUID="+root) || strings.Count(string(a), "root=UUID=") != 1 {
		t.Errorf("entry without root=:\n%s", a)
	}
	b, _ := os.ReadFile(has)
	if !strings.Contains(string(b), "root=UUID=keep-me") || strings.Contains(string(b), root) {
		t.Errorf("an existing root= was changed:\n%s", b)
	}
	touched, err := EnsureLUKSOpts(dir, luks, root, true)
	if err != nil || len(touched) != 0 {
		t.Errorf("second run: %v %v", touched, err)
	}
	// An entry that has the LUKS kargs but no root= (an earlier run) gets it too.
	late := write("c.conf", "title C\noptions rw rd.luks.name="+luks+"=root composefs=abc\n")
	if touched, _ := EnsureLUKSOpts(dir, luks, root, true); len(touched) != 1 || touched[0] != late {
		t.Errorf("touched = %v", touched)
	}
	if c, _ := os.ReadFile(late); !strings.Contains(string(c), "root=UUID="+root) || strings.Count(string(c), "rd.luks.name=") != 1 {
		t.Errorf("late entry:\n%s", c)
	}
}

// A leftover entry that still boots live must be refused and named, both when
// called directly and through Apply with the tunaOS medium's argument.
func TestRemoveLiveEntryRefusesLeftover(t *testing.T) {
	dir := t.TempDir()
	leftover := filepath.Join(dir, "leftover.conf")
	if err := os.WriteFile(leftover, []byte("options rw "+LiveKarg+" quiet\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := RemoveLiveEntry(dir, LiveEntry, LiveKarg)
	if err == nil || !strings.Contains(err.Error(), leftover) {
		t.Errorf("err = %v, want a refusal naming %s", err, leftover)
	}
}

func TestApplyRefusesLeftoverMediumKarg(t *testing.T) {
	root := copyTree(t, "systemd")
	leftover := filepath.Join(root, "efi", "loader", "entries", "leftover.conf")
	if err := os.WriteFile(leftover, []byte("options rw "+MediumLiveKarg+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Apply(context.Background(), Options{
		Target:    mountTree(root, "systemd"),
		LUKSUUID:  luks,
		LiveEntry: MediumLiveEntry,
		LiveKarg:  MediumLiveKarg,
	}, (&fakeRunner{}).Run)
	if err == nil || !strings.Contains(err.Error(), MediumLiveKarg) || !strings.Contains(err.Error(), leftover) {
		t.Errorf("err = %v, want a refusal of %s naming %s", err, MediumLiveKarg, leftover)
	}
}

func TestApplyReportsTargetRelativePaths(t *testing.T) {
	root := copyTree(t, "grub")
	rep, err := Apply(context.Background(), Options{
		Target:   mountTree(root, "grub"),
		UUIDMap:  uuidMap(),
		LUKSUUID: luks,
	}, (&fakeRunner{}).Run)
	if err != nil {
		t.Fatal(err)
	}
	const deploy = "ostree/deploy/fedora/deploy/abc123.0/etc/"
	for _, c := range []struct {
		name string
		got  []string
		want string
	}{
		{"Rewrote", rep.Rewrote, deploy + "fstab"},
		{"Entries", rep.Entries, "boot/loader/entries/ostree-1-grub.conf"},
		{"Crypttabs", rep.Crypttabs, deploy + "crypttab"},
	} {
		if !slices.Contains(c.got, c.want) {
			t.Errorf("%s = %v, want it to list %s", c.name, c.got, c.want)
		}
		for _, p := range c.got {
			if filepath.IsAbs(p) {
				t.Errorf("%s lists an absolute path: %s", c.name, p)
			}
		}
	}
}

func TestIsUKIOnlyESP(t *testing.T) {
	mkFile := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("boot partition present is not UKI-only", func(t *testing.T) {
		root := copyTree(t, "grub")
		got, err := IsUKIOnlyESP(mountTree(root, "grub"))
		if err != nil || got {
			t.Fatalf("got = %v, err = %v; want false, nil", got, err)
		}
	})

	t.Run("type 1 systemd-boot is not UKI-only", func(t *testing.T) {
		root := copyTree(t, "systemd")
		got, err := IsUKIOnlyESP(mountTree(root, "systemd"))
		if err != nil || got {
			t.Fatalf("got = %v, err = %v; want false, nil", got, err)
		}
	})

	t.Run("sealed UKI with efi loader entry", func(t *testing.T) {
		efi := t.TempDir()
		mkFile(filepath.Join(efi, "EFI/Linux/bootc/bootc_composefs-1234.efi"), "uki")
		mkFile(filepath.Join(efi, "loader/entries/bootc_composefs-1234.conf"),
			"title Icefish\nefi /EFI/Linux/bootc/bootc_composefs-1234.efi\nversion 1\n")
		got, err := IsUKIOnlyESP(Target{EFI: efi})
		if err != nil || !got {
			t.Fatalf("got = %v, err = %v; want true, nil", got, err)
		}
	})

	t.Run("auto-discovered UKI with no entries", func(t *testing.T) {
		efi := t.TempDir()
		mkFile(filepath.Join(efi, "EFI/Linux/icefish.efi"), "uki")
		got, err := IsUKIOnlyESP(Target{EFI: efi})
		if err != nil || !got {
			t.Fatalf("got = %v, err = %v; want true, nil", got, err)
		}
	})

	t.Run("mixed UKI and Type 1 linux entry", func(t *testing.T) {
		efi := t.TempDir()
		mkFile(filepath.Join(efi, "EFI/Linux/bootc/bootc_composefs-1234.efi"), "uki")
		mkFile(filepath.Join(efi, "loader/entries/bootc_composefs-1234.conf"),
			"title Icefish\nefi /EFI/Linux/bootc/bootc_composefs-1234.efi\n")
		mkFile(filepath.Join(efi, "loader/entries/fallback.conf"),
			"title Fallback\nlinux /vmlinuz\noptions root=UUID=abc\n")
		got, err := IsUKIOnlyESP(Target{EFI: efi})
		if err != nil || got {
			t.Fatalf("got = %v, err = %v; want false, nil", got, err)
		}
	})

	t.Run("medium-live UKI alone does not count", func(t *testing.T) {
		efi := t.TempDir()
		mkFile(filepath.Join(efi, "EFI/Linux/medium-live/boot.efi"), "live-uki")
		got, err := IsUKIOnlyESP(Target{EFI: efi})
		if err != nil || got {
			t.Fatalf("got = %v, err = %v; want false, nil", got, err)
		}
	})
}

func TestApplyUKIOnlyESP(t *testing.T) {
	root := t.TempDir()
	efi := filepath.Join(root, "efi")
	mk := func(rel, body string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const ukiEntry = "title Icefish\nefi /EFI/Linux/bootc/bootc_composefs-1234.efi\nsort-key icefish\nversion 1\n"
	mk("efi/EFI/systemd/systemd-bootx64.efi", "sd-boot")
	mk("efi/EFI/Linux/bootc/bootc_composefs-1234.efi", "sealed-uki-bytes")
	mk("efi/EFI/Linux/medium-live/boot.efi", "live-uki-copy")
	mk("efi/EFI/Linux/medium-live/boot.efi.d/live.addon.efi", "live-addon")
	mk("efi/loader/entries/bootc_composefs-1234.conf", ukiEntry)
	mk("efi/loader/entries/medium-live.conf", "title TunaOS Live\nefi /EFI/Linux/medium-live/boot.efi\n")
	mk("state/deploy/1234/etc/containers/policy.json", "{}\n")
	if err := os.Symlink("/var/lib/icefish/machine-id", filepath.Join(root, "state/deploy/1234/etc/machine-id")); err != nil {
		t.Fatal(err)
	}

	fake := &fakeRunner{}
	rep, err := Apply(context.Background(), Options{
		Target:    Target{Root: root, EFI: efi},
		UUIDMap:   uuidMap(),
		LUKSUUID:  luks,
		TPM2:      true,
		LiveEntry: MediumLiveEntry,
		LiveKarg:  MediumLiveKarg,
		Grow:      true,
		RootFS:    "ext4",
		RootDev:   "/dev/mapper/r",
	}, fake.Run)
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if len(rep.Entries) != 0 {
		t.Errorf("UKI-only ESP must not edit BLS entries, got %v", rep.Entries)
	}
	if len(rep.Crypttabs) != 0 {
		t.Errorf("UKI-only ESP must not write crypttab, got %v", rep.Crypttabs)
	}
	gotEntry, err := os.ReadFile(filepath.Join(efi, "loader/entries/bootc_composefs-1234.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotEntry) != ukiEntry {
		t.Errorf("UKI entry was modified:\n%s", gotEntry)
	}
	gotUKI, err := os.ReadFile(filepath.Join(efi, "EFI/Linux/bootc/bootc_composefs-1234.efi"))
	if err != nil || string(gotUKI) != "sealed-uki-bytes" {
		t.Errorf("UKI binary changed or missing: %q, %v", gotUKI, err)
	}
	if _, err := os.Stat(filepath.Join(root, "state/deploy/1234/etc/crypttab")); !os.IsNotExist(err) {
		t.Errorf("crypttab must not be written on UKI-only ESP")
	}
	for _, gone := range []string{
		filepath.Join(efi, "loader/entries/medium-live.conf"),
		filepath.Join(efi, "EFI/Linux/medium-live"),
	} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("medium-only artifact %s survived", gone)
		}
	}
	if got := fake.argv("resize2fs"); len(got) != 1 || got[0] != "/dev/mapper/r" {
		t.Errorf("resize2fs argv = %v", got)
	}
}

func TestEnsureLUKSOptsSkipsUKIEntry(t *testing.T) {
	dir := t.TempDir()
	uki := filepath.Join(dir, "uki.conf")
	const body = "title Signed UKI\nefi /EFI/Linux/bootc/test.efi\noptions quiet\n"
	if err := os.WriteFile(uki, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	touched, err := EnsureLUKSOpts(dir, luks, "some-root", true)
	if err != nil {
		t.Fatal(err)
	}
	if len(touched) != 0 {
		t.Errorf("touched = %v, want empty", touched)
	}
	got, _ := os.ReadFile(uki)
	if string(got) != body {
		t.Errorf("UKI entry modified:\n%s", got)
	}
}

func TestCheckMachineIDSymlink(t *testing.T) {
	dir := t.TempDir()
	deploy := filepath.Join(dir, "d")
	if err := os.MkdirAll(filepath.Join(deploy, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	hostTarget := filepath.Join(dir, "host-machine-id")
	if err := os.WriteFile(hostTarget, []byte("0123456789abcdef0123456789abcdef\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(hostTarget, filepath.Join(deploy, "etc", "machine-id")); err != nil {
		t.Fatal(err)
	}
	if err := CheckMachineID(deploy); err != nil {
		t.Errorf("symlink machine-id must be treated as pristine, got %v", err)
	}
}

// The unlock prompt runs in the initramfs, before the installed
// /etc/vconsole.conf can be read: the keymap the passphrase was typed with
// must be on the kernel command line (tuna-os/fisherman#634).
func TestApplyCarriesVconsoleKeymapToEntries(t *testing.T) {
	root := copyTree(t, "systemd")
	dep := filepath.Join(root, "ostree", "deploy", "fedora", "deploy", "def456.0")
	if err := os.WriteFile(filepath.Join(dep, "etc", "vconsole.conf"), []byte("KEYMAP=\"fr\"\nXKBLAYOUT=fr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := Options{Target: mountTree(root, "systemd"), UUIDMap: uuidMap(), LUKSUUID: luks, Disk: "/dev/vda", ESPPArt: "1"}
	for i := 0; i < 2; i++ {
		if _, err := Apply(context.Background(), opts, (&fakeRunner{}).Run); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(filepath.Join(root, "efi", "loader", "entries", "ostree-1-sd.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "rd.vconsole.keymap=fr"); n != 1 {
		t.Errorf("rd.vconsole.keymap=fr appears %d times, want 1:\n%s", n, b)
	}
}

// A keymap that changes between runs replaces the old one, and the entry that
// got only that edit (LUKS args already there) is still reported.
func TestApplyReplacesVconsoleKeymapAndReportsEntry(t *testing.T) {
	root := copyTree(t, "systemd")
	vc := filepath.Join(root, "ostree", "deploy", "fedora", "deploy", "def456.0", "etc", "vconsole.conf")
	opts := Options{Target: mountTree(root, "systemd"), UUIDMap: uuidMap(), LUKSUUID: luks, Disk: "/dev/vda", ESPPArt: "1"}
	for _, km := range []string{"us", "fr"} {
		if err := os.WriteFile(vc, []byte("KEYMAP="+km+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		rep, err := Apply(context.Background(), opts, (&fakeRunner{}).Run)
		if err != nil {
			t.Fatal(err)
		}
		if km == "fr" && !slices.Equal(rep.Entries, []string{"efi/loader/entries/ostree-1-sd.conf"}) {
			t.Errorf("Entries = %v, want the keymap-only entry", rep.Entries)
		}
	}
	b, err := os.ReadFile(filepath.Join(root, "efi", "loader", "entries", "ostree-1-sd.conf"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "rd.vconsole.keymap=us") || strings.Count(string(b), "rd.vconsole.keymap=") != 1 || !strings.Contains(string(b), "rd.vconsole.keymap=fr") {
		t.Errorf("want exactly rd.vconsole.keymap=fr:\n%s", b)
	}
}

func TestApplyLeavesEntriesWithoutKeymap(t *testing.T) {
	for name, conf := range map[string]string{"absent": "", "empty": "KEYMAP=\n", "spaced": "KEYMAP=a b\n"} {
		t.Run(name, func(t *testing.T) {
			root := copyTree(t, "systemd")
			if conf != "" {
				vc := filepath.Join(root, "ostree", "deploy", "fedora", "deploy", "def456.0", "etc", "vconsole.conf")
				if err := os.WriteFile(vc, []byte(conf), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			opts := Options{Target: mountTree(root, "systemd"), UUIDMap: uuidMap(), LUKSUUID: luks, Disk: "/dev/vda", ESPPArt: "1"}
			if _, err := Apply(context.Background(), opts, (&fakeRunner{}).Run); err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(filepath.Join(root, "efi", "loader", "entries", "ostree-1-sd.conf"))
			if strings.Contains(string(b), "rd.vconsole.keymap") {
				t.Errorf("keymap karg added:\n%s", b)
			}
		})
	}
}
