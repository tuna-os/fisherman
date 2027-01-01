package varlinkapi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/tuna-os/fisherman/internal/crypt"
)

// fakeCmd is the Commander of the unit tests: it records every command line
// (stdin shows as its length, never its bytes) and answers the way the host
// tools would, enough for the whole install to run against a fixture tree.
type fakeCmd struct {
	t    *testing.T
	root string // fixture root: the probe root and the scratch tree parent

	mu    sync.Mutex
	lines []string
	// ctxErr records ctx.Err() at each command, to prove cleanup runs on a
	// context that survives a cancel.
	ctxErr map[string]error

	// hooks: return handled=true to take over a command.
	hook func(ctx context.Context, name string, args []string, o CmdOpts) (out []byte, err error, handled bool)

	uuidCalls map[string]int
	mounted   []string
	// emptyOpens makes the empty passphrase open the volume, as an empty
	// keyslot would.
	emptyOpens bool
	// tpmToken: the volume has a systemd-tpm2 token and the TPM unlocks it.
	// `cryptsetup open` tries tokens before the key file, so any key "opens"
	// unless the call keeps the token out: --disable-external-tokens (no
	// plugin) or a --token-type other than systemd-tpm2 (run 45820164130).
	tpmToken bool
	// noRootKarg: the copied boot entry has no root= karg (composefs on
	// Ubuntu).
	noRootKarg bool
	// the fixture gets populated on mount.
	oldUUID map[string]string
}

func newFakeCmd(t *testing.T, root string) *fakeCmd {
	return &fakeCmd{t: t, root: root, ctxErr: map[string]error{}, uuidCalls: map[string]int{},
		oldUUID: map[string]string{
			"/dev/fake1p1": "AAAA-0001",
			"/dev/fake1p2": "0b0b0b0b-0000-4000-8000-000000000002",
		}}
}

func (f *fakeCmd) record(name string, args []string, o CmdOpts) string {
	line := name + " " + strings.Join(args, " ")
	if o.Stdin != nil {
		line += fmt.Sprintf(" <stdin %d bytes>", len(o.Stdin))
	}
	f.mu.Lock()
	f.lines = append(f.lines, strings.TrimSpace(line))
	f.mu.Unlock()
	return line
}

var mapperRe = regexp.MustCompile(`fishermand-[0-9a-f]{8}`)
var installRe = regexp.MustCompile(`install-[0-9]+`)
var emptyKeyRe = regexp.MustCompile(`empty-key-[0-9]+`)

// normalized returns the command lines with the random parts fixed.
func (f *fakeCmd) normalized() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, l := range f.lines {
		l = strings.ReplaceAll(l, f.root, "$ROOT")
		l = mapperRe.ReplaceAllString(l, "$$MAPPER")
		l = installRe.ReplaceAllString(l, "install-$$N")
		l = emptyKeyRe.ReplaceAllString(l, "empty-key-$$N")
		b.WriteString(l + "\n")
	}
	return b.String()
}

func (f *fakeCmd) Run(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error) {
	f.record(name, args, o)
	key := name + " " + strings.Join(args, " ")
	f.mu.Lock()
	f.ctxErr[key] = ctx.Err()
	f.mu.Unlock()
	if f.hook != nil {
		if out, err, ok := f.hook(ctx, name, args, o); ok {
			return out, err
		}
	}
	switch name {
	case "lsblk":
		return f.lsblk(args)
	case "sfdisk":
		return f.sfdisk(args[len(args)-1])
	case "systemd-repart":
		return f.repart(args)
	case "cryptsetup":
		if args[0] == "luksUUID" {
			return []byte("99999999-aaaa-bbbb-cccc-dddddddddddd\n"), nil
		}
		if args[0] == "open" && len(args) > 2 && args[1] == "--test-passphrase" && f.tpmToken && tpmTokenTried(args) {
			return nil, nil
		}
		if args[0] == "open" && len(args) > 2 && args[1] == "--test-passphrase" && strings.Contains(args[2], "/empty-key-") && !f.emptyOpens {
			return nil, noKeyErr{}
		}
	case "blkid":
		return f.blkid(args)
	case "blockdev": // --getss: a 512-byte disk
		return []byte("512\n"), nil
	case "btrfs": // inspect-internal dump-super: a seed, like btrfstune -S 1 leaves it
		return []byte("flags\t\t\t0x100000001\n\t\t\t( WRITTEN |\n\t\t\t  SEEDING )\n"), nil
	case "mount":
		return nil, f.mount(args[0], args[1])
	}
	return nil, nil
}

func (f *fakeCmd) mediumNode(n int) string {
	return filepath.Join(f.root, "dev", fmt.Sprintf("fakemed%d", n))
}

func (f *fakeCmd) lsblk(args []string) ([]byte, error) {
	if len(args) > 0 && args[0] == "-rno" { // PKNAME of the medium root
		return []byte("fakemed\n"), nil
	}
	cols := args[len(args)-1]
	if strings.Contains(cols, "KNAME") { // probe.Prober: Disks and Target
		return []byte(`{"blockdevices":[
 {"name":"/dev/fake1","kname":"/dev/fake1","type":"disk","size":68719476736,"model":"Fake Disk","vendor":"Acme","tran":"nvme","rm":false,"hotplug":false,"ro":false,"serial":"S1","wwn":null,"mountpoint":null,"mountpoints":[null]},
 {"name":"/dev/fakemed","kname":"/dev/fakemed","type":"disk","size":3221225472,"model":"Medium","vendor":"Acme","tran":"usb","rm":true,"hotplug":true,"ro":false,"serial":null,"wwn":null,"mountpoint":null,"mountpoints":["/sysroot"]}
]}`), nil
	}
	return []byte(`{"blockdevices":[
 {"name":"/dev/fake1","type":"disk","size":68719476736,"fstype":null,"label":null,"children":[
   {"name":"/dev/fake1p1","type":"part","size":104857600,"fstype":"ntfs","label":"Windows"}]},
 {"name":"/dev/fakemed","type":"disk","size":3221225472,"fstype":null,"label":null}
]}`), nil
}

func (f *fakeCmd) sfdisk(disk string) ([]byte, error) {
	if strings.HasSuffix(disk, "fakemed") || strings.HasSuffix(disk, "/dev/fakemed") {
		return []byte(fmt.Sprintf(`{"partitiontable":{"label":"gpt","sectorsize":512,"firstlba":2048,"lastlba":6291422,"partitions":[
 {"node":%q,"start":2048,"size":204800,"type":"C12A7328-F81F-11D2-BA4B-00A0C93EC93B","uuid":"AAAAAAAA-0000-4000-8000-000000000001","name":"EFI-SYSTEM"},
 {"node":%q,"start":206848,"size":524288,"type":"BC13C2FF-59E6-4262-A352-B275FD6F7172","uuid":"AAAAAAAA-0000-4000-8000-000000000002","name":"boot"},
 {"node":%q,"start":731136,"size":5560000,"type":"4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709","uuid":"AAAAAAAA-0000-4000-8000-000000000003","name":"root"}]}}`,
			f.mediumNode(1), f.mediumNode(2), f.mediumNode(3))), nil
	}
	// the target: a 64 GiB GPT disk holding one 100 MiB partition
	return []byte(`{"partitiontable":{"label":"gpt","sectorsize":512,"firstlba":34,"lastlba":134217694,"partitions":[
 {"node":"/dev/fake1p1","start":2048,"size":204800,"type":"EBD0A0A2-B9E5-4433-87C0-68B6B72699C7"}]}}`), nil
}

func (f *fakeCmd) repart(args []string) ([]byte, error) {
	var defs string
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--definitions="); ok {
			defs = v
		}
	}
	// the three definitions must exist when repart runs
	for _, n := range []string{"01-copy.conf", "02-copy.conf", "03-copy.conf"} {
		if _, err := os.Stat(filepath.Join(defs, n)); err != nil {
			return nil, fmt.Errorf("systemd-repart: %w", err)
		}
	}
	return []byte(fmt.Sprintf(`[
{"type":"esp","label":"EFI-SYSTEM","uuid":"u1","partno":1,"file":"%[1]s/01-copy.conf","node":"/dev/fake1p2","activity":"create"},
{"type":"xbootldr","label":"boot","uuid":"u2","partno":2,"file":"%[1]s/02-copy.conf","node":"/dev/fake1p3","activity":"create"},
{"type":"root-x86-64","label":"root","uuid":"u3","partno":3,"file":"%[1]s/03-copy.conf","node":"/dev/fake1p4","activity":"create"}]`, defs)), nil
}

// the target partitions of the fixture, by role
const (
	fESP  = "/dev/fake1p2"
	fBoot = "/dev/fake1p3"
	fRoot = "/dev/fake1p4"
)

func (f *fakeCmd) blkid(args []string) ([]byte, error) {
	dev := args[len(args)-1]
	want := args[2]           // TYPE or UUID
	if want == "BLOCK_SIZE" { // the sector size the medium's filesystems were made with
		return []byte("512\n"), nil
	}
	if want == "TYPE" {
		switch dev {
		case fESP:
			return []byte("vfat\n"), nil
		case fBoot:
			return []byte("ext4\n"), nil
		default:
			return []byte("btrfs\n"), nil
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uuidCalls[dev]++
	suffix := map[bool]string{true: "OLD", false: "NEW"}[f.uuidCalls[dev]%2 == 1]
	base := map[string]string{fESP: "ABCD-", fBoot: "boot-", "other": "root-"}
	b, ok := base[dev]
	if !ok {
		b = base["other"]
	}
	return []byte(b + suffix + "\n"), nil
}

// mount fills the fixture tree the copied partitions would hold.
func (f *fakeCmd) mount(dev, dir string) error {
	f.mu.Lock()
	f.mounted = append(f.mounted, dir)
	f.mu.Unlock()
	w := func(rel, text string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	switch dev {
	case fESP:
		w("EFI/fedora/shimx64.efi", "shim")
		w("EFI/BOOT/BOOTX64.EFI", "fallback")
		w("EFI/tunaos-live/vmlinuz", "live kernel")
		w("EFI/fedora/grub.cfg", "search --fs-uuid ABCD-OLD\nroot=UUID=root-OLD\n")
	case fBoot:
		entry := "title TunaOS\noptions root=UUID=root-OLD rw\n"
		if f.noRootKarg {
			entry = "title TunaOS\noptions rw\n"
		}
		w("loader/entries/ostree-1.conf", entry)
		w("loader/entries/medium-live.conf", "title TunaOS Live\noptions root=UUID=root-OLD ro tunaos.live\n")
		w("grub2/grubenv", "# GRUB Environment Block\nsaved_entry=medium-live\n"+strings.Repeat("#", 960))
	default: // the unlocked root
		w("ostree/deploy/default/deploy/abc.0/etc/machine-id", "uninitialized\n")
		w("ostree/deploy/default/deploy/abc.0/usr/lib/os-release", "NAME=\"Bonito\"\nID=bonito\n")
		w("ostree/deploy/default/deploy/abc.0/etc/fstab", "UUID=root-OLD / btrfs defaults 0 0\nUUID=boot-OLD /boot ext4 defaults 0 0\n")
		w("ostree/deploy/default/deploy/abc.0/etc/passwd", "root:x:0:0:root:/root:/bin/bash\n")
		w("ostree/deploy/default/deploy/abc.0/etc/shadow", "root:*:1:::::\n")
		w("ostree/deploy/default/deploy/abc.0/etc/group", "root:x:0:\nwheel:x:10:\n")
		w("ostree/deploy/default/deploy/abc.0/usr/lib/systemd/system/gdm.service", "")
		w("ostree/deploy/default/var/lib/extensions/medium-sysinstall.raw", "sysext")
	}
	return nil
}

// fakeCrypt is the crypt.Runner under the Enroller: a LUKS volume with the
// empty slot 0 and, optionally, a TPM2 token on slot 1.
type fakeCrypt struct {
	mu    sync.Mutex
	lines []string
	slots []int
	tpm   bool
	// failEnroll: systemd-cryptenroll fails.
	failEnroll bool
}

func (f *fakeCrypt) Run(_ context.Context, name string, args []string, stdin []byte, unlock crypt.Unlock) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	if stdin != nil {
		line += fmt.Sprintf(" <new secret %d bytes>", len(stdin))
	}
	switch {
	case unlock.Empty:
		line += " <unlock empty>"
	case unlock.Secret != nil:
		line += fmt.Sprintf(" <unlock secret %d bytes>", len(unlock.Secret))
	}
	f.lines = append(f.lines, "crypt: "+line)
	switch {
	case name == "cryptsetup" && args[0] == "luksUUID":
		return []byte("99999999-aaaa-bbbb-cccc-dddddddddddd\n"), nil
	case name == "cryptsetup" && args[0] == "luksDump":
		slots := make([]string, 0, len(f.slots))
		for _, s := range f.slots {
			slots = append(slots, fmt.Sprintf(`"%d":{"type":"luks2"}`, s))
		}
		token := ""
		if f.tpm {
			token = `"0":{"type":"systemd-tpm2","keyslots":["1"]}`
		}
		return fmt.Appendf(nil, `{"keyslots":{%s},"tokens":{%s}}`, strings.Join(slots, ","), token), nil
	case name == "systemd-cryptenroll" && f.failEnroll:
		return nil, errors.New("exit status 1")
	case name == "systemd-cryptenroll":
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "--wipe-slot="); ok {
				var keep []int
				for _, s := range f.slots {
					if fmt.Sprint(s) != v {
						keep = append(keep, s)
					}
				}
				f.slots = keep
			}
		}
		for _, a := range args {
			if a == "--password" {
				next := 0
				for contains(f.slots, next) {
					next++
				}
				f.slots = append(f.slots, next)
				sort.Ints(f.slots)
			}
		}
	}
	return nil, nil
}

func contains(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

// recReporter records Install events.
type recReporter struct {
	mu        sync.Mutex
	events    []string
	commitErr error
	node      string
	key       Secret
}

func (r *recReporter) add(s string) {
	r.mu.Lock()
	r.events = append(r.events, s)
	r.mu.Unlock()
}
func (r *recReporter) Start(step string) { r.add("start " + step) }
func (r *recReporter) Progress(step string, pct int, msg string) {
	if pct == 100 || msg != "" {
		r.add(fmt.Sprintf("progress %s %d %s", step, pct, msg))
	}
}
func (r *recReporter) Warn(step, msg string) { r.add("warn " + step + ": " + msg) }
func (r *recReporter) Done(step string)      { r.add("done " + step) }
func (r *recReporter) Volume(node string, key Secret) {
	r.node, r.key = node, key
}
func (r *recReporter) Commit() error {
	r.add("commit")
	return r.commitErr
}

func (r *recReporter) started() []string {
	var out []string
	for _, e := range r.events {
		if s, ok := strings.CutPrefix(e, "start "); ok {
			out = append(out, s)
		}
	}
	return out
}

// installFixture builds a Real over fakes.
type installFixture struct {
	real   Real
	cmd    *fakeCmd
	crypt  *fakeCrypt
	root   string
	work   string
	fatSet []string
}

func newInstallFixture(t *testing.T, tpm bool) *installFixture {
	t.Helper()
	root := t.TempDir()
	fx := &installFixture{root: root, work: filepath.Join(root, "run", "fishermand")}
	for _, d := range []string{"dev/disk/by-uuid", "proc", "sys/class/tpm/tpm0", "sys/devices/system/cpu"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"fake1", "fakemed", "fakemed1", "fakemed2", "fakemed3"} {
		if err := os.WriteFile(filepath.Join(root, "dev", n), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// root=UUID names the medium root, /dev/disk/by-uuid resolves it.
	if err := os.Symlink(filepath.Join(root, "dev", "fakemed3"), filepath.Join(root, "dev/disk/by-uuid/MEDIUM-ROOT")); err != nil {
		t.Fatal(err)
	}
	cmdline := filepath.Join(root, "proc", "cmdline")
	if err := os.WriteFile(cmdline, []byte("BOOT_IMAGE=/vmlinuz root=UUID=MEDIUM-ROOT ro tunaos.live\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if tpm {
		if err := os.WriteFile(filepath.Join(root, "sys/class/tpm/tpm0/tpm_version_major"), []byte("2\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fx.cmd = newFakeCmd(t, root)
	fx.cmd.tpmToken = tpm
	fx.crypt = &fakeCrypt{slots: []int{0}, tpm: tpm}
	if tpm {
		fx.crypt.slots = []int{0, 1}
	}
	fx.real = Real{
		SysRoot: filepath.Join(root, "sys"), DevDir: filepath.Join(root, "dev"),
		CmdlinePath: cmdline, Root: root, Cmd: fx.cmd, WorkDir: fx.work,
		Enroller:        crypt.NewEnroller(fx.crypt),
		NoFirmwareEntry: false,
		MigrateSocket:   filepath.Join(root, "no-migrate-service"),
		EFIVars:         filepath.Join(root, "efivars"),
		DiskExists:      func(string) bool { return true },
		Release:         func(string) error { return nil },
		SetFATSerial: func(dev string, serial uint32) error {
			fx.fatSet = append(fx.fatSet, dev)
			return nil
		},
	}
	if err := os.MkdirAll(fx.real.EFIVars, 0o755); err != nil {
		t.Fatal(err)
	}
	return fx
}

func fixturePlan(enc Encryption) InstallPlan {
	full := "Ada Lovelace"
	return InstallPlan{
		Disk:       Disk{Path: "/dev/fake1"},
		Erase:      true,
		Encryption: enc,
		Target: TargetConfig{
			User:     &User{Username: "ada", FullName: &full, Password: ptr(Secret("user pw 123"))},
			Hostname: "ada-box", Locale: "en_GB.UTF-8", Keymap: "gb", TimeZone: "Europe/London",
			Autologin: true, Privacy: &Privacy{LocationServices: false},
		},
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRealInstallPassphrase(t *testing.T) {
	fx := newInstallFixture(t, false)
	rep := &recReporter{}
	plan := fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("correct horse battery"))})
	if err := fx.real.Install(context.Background(), plan, rep); err != nil {
		t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
	}
	if got, want := rep.started(), PlannedSteps(plan); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("steps = %v, want %v", got, want)
	}
	cmds := fx.cmd.normalized() + strings.Join(fx.crypt.lines, "\n") + "\n"
	golden(t, "real_install_passphrase.txt", cmds)

	// no secret in any command line, anywhere
	for _, secret := range []string{"correct horse battery", "user pw 123"} {
		if strings.Contains(cmds, secret) {
			t.Errorf("the secret %q reached a command line", secret)
		}
	}
	for _, e := range rep.events {
		if strings.Contains(e, "correct horse") || strings.Contains(e, "user pw") {
			t.Errorf("a secret reached an event: %s", e)
		}
	}
	// the install key is gone, the passphrase and the recovery key are in
	if !slices.Equal(fx.crypt.slots, []int{0, 1}) || rep.key == "" {
		t.Errorf("slots = %v, recovery key set %v", fx.crypt.slots, rep.key != "")
	}
	if len(fx.fatSet) != 1 {
		t.Errorf("FAT serial set on %v, want only the ESP", fx.fatSet)
	}
	// the scratch tree is gone; the slot number of the recovery key stays
	if _, err := os.Stat(fx.work); err == nil {
		entries, _ := os.ReadDir(fx.work)
		if len(entries) != 1 || entries[0].Name() != recoverySlotDir {
			t.Errorf("scratch tree left behind: %v", entries)
		}
	}
}

// TestRealInstallFixups runs the whole install and keeps the fixture's
// mounted tree by cancelling the final removal, then reads what the
// fixups wrote.
func TestRealInstallFixups(t *testing.T) {
	fx := newInstallFixture(t, true)
	keep := map[string]string{}
	var once sync.Once
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "umount" {
			once.Do(func() {
				base := filepath.Dir(args[len(args)-1])
				read := func(rel string) {
					if b, err := os.ReadFile(filepath.Join(base, rel)); err == nil {
						keep[rel] = string(b)
					}
				}
				dep := "root/ostree/deploy/default/deploy/abc.0/"
				read(dep + "etc/crypttab")
				read(dep + "etc/fstab")
				read(dep + "etc/tmpfiles.d/tunaos-home-ada.conf")
				read(dep + "etc/gdm/custom.conf")
				read(dep + PrivacyConf)
				read("boot/loader/entries/ostree-1.conf")
				read("efi/EFI/fedora/grub.cfg")
				for _, rel := range []string{"boot/loader/entries/medium-live.conf", "efi/EFI/tunaos-live/vmlinuz",
					"root/ostree/deploy/default/var/lib/extensions/medium-sysinstall.raw"} {
					if _, err := os.Stat(filepath.Join(base, rel)); err == nil {
						keep["EXISTS "+rel] = "yes"
					}
				}
				read("boot/grub2/grubenv")
			})
		}
		return nil, nil, false
	}
	rep := &recReporter{}
	plan := fixturePlan(Encryption{Type: "tpm2_luks_passphrase", Passphrase: ptr(Secret("pass phrase 1"))})
	if err := fx.real.Install(context.Background(), plan, rep); err != nil {
		t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
	}
	dep := "root/ostree/deploy/default/deploy/abc.0/"
	if got := keep[dep+"etc/crypttab"]; !strings.Contains(got, "UUID=99999999-aaaa-bbbb-cccc-dddddddddddd") || !strings.Contains(got, "tpm2-device=auto") {
		t.Errorf("crypttab = %q", got)
	}
	if got := keep["boot/loader/entries/ostree-1.conf"]; !strings.Contains(got, "rd.luks.name=99999999") || !strings.Contains(got, "root=UUID=root-NEW") {
		t.Errorf("entry = %q: want the new root UUID and rd.luks.name", got)
	}
	if got := keep[dep+"etc/fstab"]; strings.Contains(got, "OLD") || !strings.Contains(got, "boot-NEW") {
		t.Errorf("fstab = %q", got)
	}
	if got := keep["efi/EFI/fedora/grub.cfg"]; strings.Contains(got, "OLD") {
		t.Errorf("grub.cfg still names an old UUID: %q", got)
	}
	for k := range keep {
		if strings.HasPrefix(k, "EXISTS ") {
			t.Errorf("%s survived the fixups", strings.TrimPrefix(k, "EXISTS "))
		}
	}
	if got := keep[dep+"etc/tmpfiles.d/tunaos-home-ada.conf"]; !strings.Contains(got, "C /home/ada 0700 ada ada - /etc/skel") {
		t.Errorf("home tmpfiles = %q", got)
	}
	if got := keep[dep+"etc/gdm/custom.conf"]; !strings.Contains(got, "AutomaticLogin=ada") {
		t.Errorf("gdm = %q", got)
	}
	if got := keep[dep+PrivacyConf]; !strings.Contains(got, "LocationServices=no") {
		t.Errorf("privacy = %q", got)
	}
	if got := keep["boot/grub2/grubenv"]; strings.Contains(got, "medium-live") {
		t.Error("grubenv still defaults to the live entry")
	}
	cmds := fx.cmd.normalized()
	if !strings.Contains(cmds, "efibootmgr --create --disk /dev/fake1 --part 2 --label Bonito --loader \\EFI\\fedora\\shimx64.efi") {
		t.Errorf("no firmware entry in:\n%s", cmds)
	}
	if !strings.Contains(cmds, "--tpm2-device=auto") {
		t.Error("repart was not asked for the TPM2 seal")
	}
}

// TestRealInstallAddsRootKarg: a boot entry with no root= gets the new UUID
// of the filesystem inside the unlocked root volume.
func TestRealInstallAddsRootKarg(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.cmd.noRootKarg = true
	entry := ""
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "umount" && entry == "" {
			base := filepath.Dir(args[len(args)-1])
			if b, err := os.ReadFile(filepath.Join(base, "boot/loader/entries/ostree-1.conf")); err == nil {
				entry = string(b)
			}
		}
		return nil, nil, false
	}
	plan := fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("pass phrase 1"))})
	if err := fx.real.Install(context.Background(), plan, &recReporter{}); err != nil {
		t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
	}
	if !strings.Contains(entry, " root=UUID=root-NEW") || strings.Count(entry, "root=") != 1 {
		t.Errorf("entry = %q: want one root=UUID=root-NEW", entry)
	}
}

func TestRealInstallRepartFailure(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "systemd-repart" {
			return nil, &CmdError{Name: name, Err: errors.New("exit status 1"), Stderr: "Failed to create new partition"}, true
		}
		return nil, nil, false
	}
	rep := &recReporter{}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), rep)
	var ie *InstallError
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v, want *InstallError", err)
	}
	if ie.Reason != ReasonRepartError || ie.NextAction != ActionRetry || ie.Step != StepPartition {
		t.Errorf("error = %+v", ie)
	}
	if !strings.Contains(ie.Message, "Failed to create new partition") {
		t.Errorf("message %q lost repart's reason", ie.Message)
	}
	if got := rep.started(); got[len(got)-1] != StepCleanup {
		t.Errorf("last step = %v, want cleanup", got)
	}
}

// TestRealInstallRepartGetsTheDiskSectorSize: the LUKS volume repart makes
// must not have larger sectors than the disk, or a copied XFS (512-byte
// sectors) cannot be used on it. systemd 257 gives 4096 unless it is told
// (tuna-os/tunaOS#5119).
func TestRealInstallRepartGetsTheDiskSectorSize(t *testing.T) {
	for _, ss := range []string{"512", "4096"} {
		t.Run(ss, func(t *testing.T) {
			fx := newInstallFixture(t, false)
			fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
				if name == "blockdev" && args[len(args)-1] == "/dev/fake1" {
					return []byte(ss + "\n"), nil, true
				}
				return nil, nil, false
			}
			err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), &recReporter{})
			if err != nil {
				t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
			}
			cmds := fx.cmd.normalized()
			if !strings.Contains(cmds, "blockdev --getss /dev/fake1\n") {
				t.Errorf("the disk's sector size was not read:\n%s", cmds)
			}
			if !strings.Contains(cmds, " --sector-size="+ss+" ") {
				t.Errorf("repart was not given --sector-size=%s:\n%s", ss, cmds)
			}
		})
	}
}

func TestRealInstallUnreadableSectorSizeStopsBeforeRepart(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "blockdev" {
			return []byte("lots\n"), nil, true
		}
		return nil, nil, false
	}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) || ie.Reason != ReasonRepartError || ie.Step != StepPartition {
		t.Fatalf("err = %v, want a repart_error in the partition step", err)
	}
	if !strings.Contains(ie.Message, `printed "lots"`) {
		t.Errorf("message %q does not show the unreadable output", ie.Message)
	}
	if strings.Contains(fx.cmd.normalized(), "systemd-repart") {
		t.Error("repart ran with no sector size")
	}
}

// TestRealInstallXFSUUIDThatDidNotTakeNamesTheSectors: xfs_admin exits 0
// after "read failed: Invalid argument" on a volume with larger sectors
// than the filesystem, and the UUID stays. The install fails there, and the
// message names the sizes instead of a bare "did not take".
func TestRealInstallXFSUUIDThatDidNotTakeNamesTheSectors(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		dev := args[len(args)-1]
		if name == "blkid" && strings.HasPrefix(dev, "/dev/mapper/fishermand-") {
			switch args[2] {
			case "TYPE":
				return []byte("xfs\n"), nil, true
			case "UUID":
				return []byte("6342df7d-4a78-40d3-9264-3c8e40d9e8b7\n"), nil, true
			}
		}
		if name == "blockdev" && strings.HasPrefix(dev, "/dev/mapper/fishermand-") {
			return []byte("4096\n"), nil, true
		}
		return nil, nil, false
	}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) || ie.Step != StepMount {
		t.Fatalf("err = %v, want a failure in the mount step", err)
	}
	for _, want := range []string{"the new UUID of a xfs partition did not take", "4096-byte sectors", "512-byte sectors"} {
		if !strings.Contains(ie.Message, want) {
			t.Errorf("message %q lacks %q", ie.Message, want)
		}
	}
	if !strings.Contains(fx.cmd.normalized(), "xfs_admin -U generate /dev/mapper/$MAPPER") {
		t.Error("xfs_admin did not run")
	}
}

func TestRealInstallDeviceLost(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.real.DiskExists = func(p string) bool { return false }
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "systemd-repart" {
			return nil, errors.New("gone"), true
		}
		return nil, nil, false
	}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) || ie.Reason != ReasonDeviceLost || ie.NextAction != ActionChooseAnotherDisk {
		t.Fatalf("err = %v, want device_lost", err)
	}
}

// TestRealInstallMountFailureCleansUp fails the ESP mount: the root is
// already mounted and unlocked, so cleanup must unmount and close.
func TestRealInstallMountFailureCleansUp(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "mount" && args[0] == fESP {
			return nil, &CmdError{Name: "mount", Err: errors.New("exit status 32")}, true
		}
		return nil, nil, false
	}
	rep := &recReporter{}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), rep)
	var ie *InstallError
	if !errors.As(err, &ie) || ie.Step != StepMount {
		t.Fatalf("err = %v, want a mount failure", err)
	}
	cmds := fx.cmd.normalized()
	i := strings.Index(cmds, "umount -R $ROOT")
	j := strings.Index(cmds, "cryptsetup close $MAPPER")
	if i < 0 || j < i {
		t.Errorf("cleanup did not unmount before it closed:\n%s", cmds)
	}
	if got := strings.Count(cmds, "umount -R "); got != 2 {
		t.Errorf("unmounted %d mounts, want the root and /boot", got)
	}
	if _, err := os.Stat(fx.work); err == nil {
		if entries, _ := os.ReadDir(fx.work); len(entries) != 0 {
			t.Errorf("scratch tree left behind: %v", entries)
		}
	}
}

// TestRealInstallCancel cancels during the copy. The cleanup must run on a
// context that is not cancelled, and Install returns the cancellation.
func TestRealInstallCancel(t *testing.T) {
	fx := newInstallFixture(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	fx.cmd.hook = func(c context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "mount" && args[0] == fBoot {
			cancel()
			return nil, context.Canceled, true
		}
		return nil, nil, false
	}
	rep := &recReporter{}
	err := fx.real.Install(ctx, fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), rep)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	var ie *InstallError
	if errors.As(err, &ie) {
		t.Errorf("a cancel must not be a failure: %+v", ie)
	}
	for key, cerr := range fx.cmd.ctxErr {
		if (strings.HasPrefix(key, "umount") || strings.HasPrefix(key, "cryptsetup close")) && cerr != nil {
			t.Errorf("%q ran on a cancelled context: %v", key, cerr)
		}
	}
	if !strings.Contains(fx.cmd.normalized(), "cryptsetup close $MAPPER") {
		t.Error("the LUKS volume was not closed after the cancel")
	}
}

func TestRealInstallRefusesUnencrypted(t *testing.T) {
	fx := newInstallFixture(t, false)
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "none"}), &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) || ie.Reason != ReasonUnsupported || ie.NextAction != ActionChangeSettings || ie.Step != StepValidateDevice {
		t.Fatalf("err = %v, want unsupported_config at validate_device", err)
	}
	if strings.Contains(fx.cmd.normalized(), "systemd-repart") {
		t.Error("repart ran for an unsupported config")
	}
}

func TestRealInstallRefusesTPMWithoutTPM(t *testing.T) {
	fx := newInstallFixture(t, false)
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "tpm2_luks"}), &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) || ie.Reason != ReasonUnsupported {
		t.Fatalf("err = %v", err)
	}
}

func TestRealInstallRefusesMedium(t *testing.T) {
	fx := newInstallFixture(t, false)
	plan := fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))})
	plan.Disk.Path = "/dev/fakemed"
	err := fx.real.Install(context.Background(), plan, &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(fx.cmd.normalized(), "systemd-repart") || strings.Contains(fx.cmd.normalized(), "wipefs") {
		t.Error("a destructive command ran against the medium")
	}
}

// TestRealInstallSysInstallRun is the gnome-setup path. Run asks for no
// passphrase, but no empty passphrase ever reaches the disk: repart encrypts
// with a random transient key that only the daemon's tmpfs holds, named by
// the LUKS UUID, until gnome-setup replaces it over io.systemd.CryptEnroll.
func TestRealInstallSysInstallRun(t *testing.T) {
	fx := newInstallFixture(t, true)
	rep := &recReporter{}
	plan := fixturePlan(Encryption{Type: "tpm2_luks", Passphrase: ptr(Secret(""))})
	if err := fx.real.Install(context.Background(), plan, rep); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !contains(fx.crypt.slots, 0) {
		t.Errorf("slots = %v: the transient key slot must stay for gnome-setup", fx.crypt.slots)
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), "only with a key that this live session holds") {
		t.Errorf("no warning about the transient key:\n%v", rep.events)
	}
	cmds := fx.cmd.normalized() + strings.Join(fx.crypt.lines, "\n")
	for _, bad := range []string{"<unlock empty>", "try-empty-password", "systemd-cryptsetup attach"} {
		if strings.Contains(cmds, bad) {
			t.Errorf("%q in the install's commands:\n%s", bad, cmds)
		}
	}
	if !strings.Contains(cmds, "--key-file=$ROOT/run/fishermand/luks-transient/pending-install-") {
		t.Errorf("repart got no key file:\n%s", cmds)
	}
	key := filepath.Join(fx.work, "luks-transient", "99999999-aaaa-bbbb-cccc-dddddddddddd")
	fi, err := os.Stat(key)
	if err != nil {
		t.Fatalf("no transient key for the volume: %v", err)
	}
	if fi.Mode().Perm() != 0o600 || fi.Size() != 64 {
		t.Errorf("key file mode %v size %d, want 0600 and 64 bytes", fi.Mode().Perm(), fi.Size())
	}
	if di, _ := os.Stat(filepath.Dir(key)); di.Mode().Perm() != 0o700 {
		t.Errorf("key dir mode %v", di.Mode().Perm())
	}
	// The finalize guard ran: the empty passphrase was tried and refused.
	if !strings.Contains(fx.cmd.normalized(), "cryptsetup open --test-passphrase --key-file=$ROOT/run/fishermand/empty-key-") {
		t.Errorf("no empty-passphrase check at finalize:\n%s", fx.cmd.normalized())
	}
}

// TestRealInstallRefusesAnEmptyPassphrase: when the empty passphrase opens the
// installed volume, the install fails instead of completing.
func TestRealInstallRefusesAnEmptyPassphrase(t *testing.T) {
	fx := newInstallFixture(t, true)
	fx.cmd.emptyOpens = true
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "tpm2_luks", Passphrase: ptr(Secret(""))}), &recReporter{})
	if err == nil || !strings.Contains(err.Error(), "opens with an empty passphrase") {
		t.Fatalf("Install = %v, want the empty-passphrase refusal", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(fx.work, "luks-transient")); len(entries) != 0 {
		t.Errorf("a failed install kept its transient key: %v", entries)
	}
}

// TestRealEnrollUsesTheTransientKey: gnome-setup's empty unlock password
// becomes the transient key of the installed volume; the key file goes once
// its slot is wiped. A volume this session did not install gets the empty
// password as sent.
func TestRealEnrollUsesTheTransientKey(t *testing.T) {
	fx := newInstallFixture(t, false)
	if err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret(""))}), &recReporter{}); err != nil {
		t.Fatalf("Install: %v", err)
	}
	key := filepath.Join(fx.work, "luks-transient", "99999999-aaaa-bbbb-cccc-dddddddddddd")
	want, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	fx.crypt.lines = nil
	_, err = fx.real.Enroll(context.Background(), EnrollParams{Node: "/dev/fake1p4", Mechanism: MechPassword,
		UnlockPassword: ptr(Secret("")), Password: ptr(Secret("correct horse"))})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(fx.crypt.lines, "\n")
	if strings.Contains(got, "<unlock empty>") || !strings.Contains(got, fmt.Sprintf("<unlock secret %d bytes>", len(want))) {
		t.Errorf("passphrase enroll did not unlock with the transient key:\n%s", got)
	}
	if _, err := os.Stat(key); err != nil {
		t.Errorf("the key went before its slot: %v", err)
	}
	// The recovery key page wipes the transient slot (slot 0); the fake
	// volume then refuses the key, so the file goes.
	fx.cmd.hook = func(_ context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "cryptsetup" && len(args) > 1 && args[1] == "--test-passphrase" {
			return nil, noKeyErr{}, true
		}
		return nil, nil, false
	}
	if _, err := fx.real.Enroll(context.Background(), EnrollParams{Node: "/dev/fake1p4", Mechanism: MechRecovery,
		UnlockPassword: ptr(Secret("")), WipeSlots: []int64{0}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(key); err == nil {
		t.Error("the transient key outlived its slot")
	}
}

// TestRealInstallTPMOnly: the recovery key takes the place of the install key
// in the luks step, so the TPM is never the only way in, and the install
// returns the key (tuna-os/installer#502).
func TestRealInstallTPMOnly(t *testing.T) {
	fx := newInstallFixture(t, true)
	rep := &recReporter{}
	if err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "tpm2_luks"}), rep); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !slices.Equal(fx.crypt.slots, []int{0, 1}) {
		t.Errorf("slots = %v, want the recovery key and the TPM", fx.crypt.slots)
	}
	if rep.node != "/dev/fake1p4" || len(rep.key.Reveal()) != 71 {
		t.Errorf("volume = %q, key of %d bytes", rep.node, len(rep.key.Reveal()))
	}
	lines := strings.Join(fx.crypt.lines, "\n")
	if want := "systemd-cryptenroll --wipe-slot=0 --password /dev/fake1p4 <new secret 71 bytes> <unlock secret 64 bytes>"; !strings.Contains(lines, want) {
		t.Errorf("the recovery key did not replace the install key:\n%s", lines)
	}
	if entries, _ := os.ReadDir(filepath.Join(fx.work, "luks-transient")); len(entries) != 0 {
		t.Errorf("TPM only kept a transient key: %v", entries)
	}
	if strings.Contains(lines+fx.cmd.normalized()+strings.Join(rep.events, "\n"), rep.key.Reveal()) {
		t.Error("the recovery key reached a command line or an event")
	}

	// A frontend that does not know the field enrols its own key with the
	// empty password. The TPM opens the disk, and the unseen key goes.
	for i, want := range []string{
		"systemd-cryptenroll --wipe-slot=0 --password /dev/fake1p4 <new secret 71 bytes>",
		"systemd-cryptenroll --password /dev/fake1p4 <new secret 71 bytes> <unlock secret 0 bytes>",
	} {
		fx.crypt.lines = nil
		if _, err := fx.real.Enroll(context.Background(), EnrollParams{Node: "/dev/fake1p4", Mechanism: MechRecovery,
			UnlockPassword: ptr(Secret(""))}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(fx.crypt.lines, "\n") + "\n"; !strings.Contains(got, want+"\n") {
			t.Errorf("enrol %d: no %q in\n%s", i+1, want, got)
		}
	}
}

// TestRealInstallRecoveryKeyFails: no install completes without the key, and
// a failed one leaves no key behind.
func TestRealInstallRecoveryKeyFails(t *testing.T) {
	fx := newInstallFixture(t, true)
	fx.crypt.failEnroll = true
	rep := &recReporter{}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "tpm2_luks"}), rep)
	var ie *InstallError
	if !errors.As(err, &ie) || ie.Step != StepLUKS || ie.Reason != ReasonLUKSError {
		t.Fatalf("err = %v", err)
	}
	if entries, _ := os.ReadDir(fx.work); len(entries) != 0 || rep.key != "" {
		t.Errorf("left behind: %v, key set %v", entries, rep.key != "")
	}
}

func TestRealInstallDiskTooSmall(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "lsblk" && strings.Contains(args[len(args)-1], "KNAME") {
			return []byte(`{"blockdevices":[{"name":"/dev/fake1","kname":"/dev/fake1","type":"disk","size":1073741824,"model":"Tiny","vendor":"Acme","tran":"nvme","rm":false,"hotplug":false,"ro":false,"serial":null,"wwn":null,"mountpoint":null,"mountpoints":[null]}]}`), nil, true
		}
		return nil, nil, false
	}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), &recReporter{})
	var ie *InstallError
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v", err)
	}
	// a 1 GiB target is "too small" for probe.MinDiskBytes (not a loop device)
	if ie.NextAction != ActionChooseAnotherDisk {
		t.Errorf("error = %+v", ie)
	}
}

// A medium that is no btrfs seed: btrfstune exits 1 for "-S 0" on it, so the
// installer must not call it (tuna-os/tunaOS run 45624212413: every btrfs
// install stopped in the mount step).
func TestRealInstallBtrfsWithoutSeedFlag(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		line := name + " " + strings.Join(args, " ")
		switch {
		case strings.HasPrefix(line, "btrfs inspect-internal dump-super "):
			return []byte("flags\t\t\t0x1\n\t\t\t( WRITTEN )\n"), nil, true
		case strings.HasPrefix(line, "btrfstune -f -S 0 "):
			return nil, errors.New("exit status 1: WARNING: seeding flag is not set"), true
		}
		return nil, nil, false
	}
	plan := fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("correct horse battery"))})
	if err := fx.real.Install(context.Background(), plan, &recReporter{}); err != nil {
		t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
	}
}

// noKeyErr is cryptsetup's exit status 2: no keyslot takes the key.
type noKeyErr struct{}

func (noKeyErr) Error() string { return "cryptsetup: exit status 2" }
func (noKeyErr) ExitCode() int { return 2 }

// tpmTokenTried: whether `cryptsetup open` with args tries a systemd-tpm2
// token.
func tpmTokenTried(args []string) bool {
	for _, a := range args {
		if a == "--disable-external-tokens" || (strings.HasPrefix(a, "--token-type=") && a != "--token-type=systemd-tpm2") {
			return false
		}
	}
	return true
}

// exitErr is a failed command with an exit status, as exec.ExitError.
type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

// TestRealInstallFinalizeCheckFailsClosed: when cryptsetup cannot tell
// whether the empty passphrase opens the disk, the install fails and says
// why: the exit status and cryptsetup's stderr.
func TestRealInstallFinalizeCheckFailsClosed(t *testing.T) {
	fx := newInstallFixture(t, true)
	fx.cmd.hook = func(_ context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "cryptsetup" && len(args) > 2 && args[1] == "--test-passphrase" && strings.Contains(args[2], "/empty-key-") {
			if o.Quiet {
				t.Error("the empty-passphrase test hides cryptsetup's stderr")
			}
			return nil, &CmdError{Name: name, Err: exitErr(5), Stderr: "Cannot use device /dev/fake1p4 which is in use."}, true
		}
		return nil, nil, false
	}
	err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "tpm2_luks", Passphrase: ptr(Secret(""))}), &recReporter{})
	if err == nil || !strings.Contains(err.Error(), "testing the installed disk for an empty passphrase: cryptsetup: exit status 5: Cannot use device") {
		t.Fatalf("Install = %v, want the cryptsetup failure", err)
	}
}

// TestRealInstallRepartCopyProgress: the percentages repart prints while it
// copies the partitions become progress of the partition step, weighed by
// the size of each medium partition (installer#515: the bar sat near 1 % for
// the whole copy).
func TestRealInstallRepartCopyProgress(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name != "systemd-repart" || o.OnStderr == nil {
			return nil, nil, false
		}
		defs := ""
		for _, a := range args {
			if v, ok := strings.CutPrefix(a, "--definitions="); ok {
				defs = v
			}
		}
		for _, f := range []string{"01-copy.conf", "02-copy.conf", "03-copy.conf"} {
			for _, p := range []int{0, 50, 100} {
				o.OnStderr(fmt.Sprintf("/dev/fakemed → %s/%s 1.0G/2.0G  %d%%", defs, f, p))
			}
		}
		return nil, nil, false // the fake's normal layout output follows
	}
	rep := &partitionProgressReporter{recReporter: &recReporter{}}
	if err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), rep); err != nil {
		t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
	}
	// ESP (100 MiB) and /boot (256 MiB) are 12 % of the copied bytes: the
	// bar is far from the top while the root (88 %) is half done.
	checkCopyProgress(t, rep.pcts)
}

// partitionProgressReporter records every progress value of the partition step.
type partitionProgressReporter struct {
	*recReporter
	pcts []int
}

func (r *partitionProgressReporter) Progress(step string, pct int, msg string) {
	if step == StepPartition {
		r.pcts = append(r.pcts, pct)
	}
	r.recReporter.Progress(step, pct, msg)
}

// TestRealInstallRepartNotifyProgress: systemd 263 draws the copy percentages
// only on a terminal, so through a pipe it sends them as sd_notify
// X_SYSTEMD_PHASE_PROGRESS (runs 46185991965 and 46189487282: the bar sat at
// its first value for the whole copy). Each partition starts with a
// copying-partition message without a value, and at most one value per 100 ms
// follows, so a small partition can send a single low one.
func TestRealInstallRepartNotifyProgress(t *testing.T) {
	full := []int{0, 50, 100}
	for name, sent := range map[string][][]int{
		"every value":                 {full, full, full},
		"ESP and /boot send one each": {{1}, {1}, {1, 25, 50, 75, 100}},
		"ESP and /boot send none":     {{}, {}, {1, 50, 100}},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newInstallFixture(t, false)
			fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
				if name != "systemd-repart" || o.OnNotify == nil {
					return nil, nil, false
				}
				const phase = "STATUS=Phase copying-partition\nX_SYSTEMD_PHASE=copying-partition"
				o.OnNotify("READY=1")
				for _, values := range sent {
					o.OnNotify(phase)
					for _, p := range values {
						o.OnNotify(fmt.Sprintf("%s\nX_SYSTEMD_PHASE_PROGRESS=%d", phase, p))
					}
				}
				o.OnNotify("STATUS=Phase formatting-partition\nX_SYSTEMD_PHASE=formatting-partition")
				return nil, nil, false
			}
			rep := &partitionProgressReporter{recReporter: &recReporter{}}
			if err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("x pass phrase"))}), rep); err != nil {
				t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
			}
			checkCopyProgress(t, rep.pcts)
		})
	}
}

// checkCopyProgress: the bar never runs back, is around the middle while the
// root copies, and reaches 95 at the end of the copy.
func checkCopyProgress(t *testing.T, pcts []int) {
	t.Helper()
	mid := false
	for i, p := range pcts {
		if i > 0 && p < pcts[i-1] {
			t.Errorf("the bar ran back: %v", pcts)
		}
		if p > 40 && p < 60 {
			mid = true
		}
	}
	if !mid || len(pcts) < 2 || pcts[len(pcts)-2] != 95 {
		t.Errorf("partition progress = %v, want a value around 50 while the root copies and 95 at the end of the copy", pcts)
	}
}

func TestRepartCopyLineWithThroughput(t *testing.T) {
	for _, line := range []string{
		"/dev/sda3 → /run/x/03-copy.conf 1.2G/14.8G  8%",
		"/dev/sda3 → /run/x/03-copy.conf 1.2G/14.8G 120.3M/s  8%",
		"/dev/sda3 → /run/x/03-copy.conf 600M/14.8G 1.0K/s 8%",
	} {
		m := repartCopyRe.FindStringSubmatch(line)
		if m == nil || m[1] != "/run/x/03-copy.conf" || m[5] != "8" {
			t.Errorf("%q: match = %q", line, m)
		}
	}
}

func TestNotifyListenerDeliversWhatCommandSent(t *testing.T) {
	var mu sync.Mutex
	var got []string
	nl, err := listenNotify(func(msg string) {
		mu.Lock()
		got = append(got, msg)
		mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: nl.path, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"A=1", "X_SYSTEMD_PHASE_PROGRESS=7"} {
		if _, err := c.Write([]byte(m)); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.Close()
	nl.close() // drains what is queued
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[1] != "X_SYSTEMD_PHASE_PROGRESS=7" {
		t.Errorf("got %q", got)
	}
	if fileExists(nl.dir) {
		t.Errorf("%s is still there", nl.dir)
	}
}

// TestSystemCommanderGivesTheCommandANotifySocket: the child sees NOTIFY_SOCKET
// and what it sends there reaches OnNotify.
func TestSystemCommanderGivesTheCommandANotifySocket(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is needed to send a datagram from the child")
	}
	var mu sync.Mutex
	var got []string
	_, err := SystemCommander().Run(context.Background(), "python3", []string{"-c",
		"import os,socket;s=socket.socket(socket.AF_UNIX,socket.SOCK_DGRAM);s.sendto(b'X_SYSTEMD_PHASE_PROGRESS=42',os.environ['NOTIFY_SOCKET'])"},
		CmdOpts{OnNotify: func(msg string) {
			mu.Lock()
			got = append(got, msg)
			mu.Unlock()
		}})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "X_SYSTEMD_PHASE_PROGRESS=42" {
		t.Errorf("got %q", got)
	}
}

// TestCopyProgressFirstSourceWinsAndNeverRunsBack: repart can report one copy
// on both channels, and a late lower percentage must not reach the frontend.
func TestCopyProgressFirstSourceWinsAndNeverRunsBack(t *testing.T) {
	const notify = "X_SYSTEMD_PHASE=copying-partition\nX_SYSTEMD_PHASE_PROGRESS="
	const line = "/dev/x → /run/d/01-copy.conf 1.0G/2.0G  "
	for _, tc := range []struct {
		name string
		feed func(p *copyProgress)
		want []int
	}{
		{"stderr first", func(p *copyProgress) {
			p.onStderr(line + "50%")
			p.onNotify(notify + "90")
			p.onStderr(line + "20%")
		}, []int{52}},
		{"notify first", func(p *copyProgress) {
			p.onNotify(notify + "50")
			p.onStderr(line + "90%")
			p.onNotify(notify + "20") // a late lower value
		}, []int{52}},
	} {
		rep := &partitionProgressReporter{recReporter: &recReporter{}}
		p := &copyProgress{c: &installRun{rep: rep}, order: []string{"01-copy.conf"},
			size: map[string]float64{"01-copy.conf": 1}, total: 1,
			done: map[string]float64{}, last: -1, idx: -1}
		tc.feed(p)
		if !slices.Equal(rep.pcts, tc.want) {
			t.Errorf("%s: progress = %v, want %v", tc.name, rep.pcts, tc.want)
		}
	}
}

// TestCopyProgressNextPartitionCompletesTheEarlierOnes: the last value heard
// for a partition can be far below 100, and the next one starting says it is
// copied.
func TestCopyProgressNextPartitionCompletesTheEarlierOnes(t *testing.T) {
	const phase = "X_SYSTEMD_PHASE=copying-partition"
	for name, feed := range map[string]func(p *copyProgress){
		"notify": func(p *copyProgress) {
			p.onNotify(phase)
			p.onNotify(phase + "\nX_SYSTEMD_PHASE_PROGRESS=1")
			p.onNotify(phase)
		},
		"stderr": func(p *copyProgress) {
			p.onStderr("/dev/x → /run/d/01-copy.conf 1.0M/2.0G  1%")
			p.onStderr("/dev/x → /run/d/02-copy.conf 0.0M/2.0G  0%")
		},
	} {
		rep := &partitionProgressReporter{recReporter: &recReporter{}}
		p := &copyProgress{c: &installRun{rep: rep}, order: []string{"01-copy.conf", "02-copy.conf"},
			size: map[string]float64{"01-copy.conf": 1, "02-copy.conf": 1}, total: 2,
			done: map[string]float64{}, last: -1, idx: -1}
		feed(p)
		if len(rep.pcts) == 0 || rep.pcts[len(rep.pcts)-1] != 52 {
			t.Errorf("%s: progress = %v, want it to end at 52", name, rep.pcts)
		}
	}
}

// TestRealInstallIcefishComposefsUKI exercises a 2-partition (ESP + ext4 root)
// composefs UKI medium with an uninitialized /etc (no /etc/passwd, /etc/group,
// /etc/shadow, or /etc/skel): the sealed UKI entry stays untouched without
// rd.luks.name or /etc/crypttab, medium-live artifacts are removed, and the
// user account lands in state/deploy/<digest>/etc with wheel and the NixOS shell.
func TestRealInstallIcefishComposefsUKI(t *testing.T) {
	fx := newInstallFixture(t, true)
	const (
		ukiPath = "EFI/Linux/bootc/bootc_composefs-abc123.efi"
		ukiConf = "title Icefish 26.11\nefi /EFI/Linux/bootc/bootc_composefs-abc123.efi\nsort-key icefish\nversion 1\n"
		espDev  = "/dev/fake1p2"
		rootDev = "/dev/fake1p3"
		depDir  = "state/deploy/abc123/"
	)
	keep := map[string]string{}
	var mntRoot, mntEFI string
	fx.cmd.hook = func(_ context.Context, name string, args []string, _ CmdOpts) ([]byte, error, bool) {
		switch name {
		case "sfdisk":
			disk := args[len(args)-1]
			if strings.HasSuffix(disk, "fakemed") {
				return []byte(fmt.Sprintf(`{"partitiontable":{"label":"gpt","sectorsize":512,"firstlba":2048,"lastlba":6291422,"partitions":[
 {"node":%q,"start":2048,"size":204800,"type":"C12A7328-F81F-11D2-BA4B-00A0C93EC93B","uuid":"AAAAAAAA-0000-4000-8000-000000000001","name":"EFI-SYSTEM"},
 {"node":%q,"start":206848,"size":5560000,"type":"4F68BCE3-E8CD-4DB1-96E7-FBCAF984B709","uuid":"AAAAAAAA-0000-4000-8000-000000000002","name":"root"}]}}`,
					fx.cmd.mediumNode(1), fx.cmd.mediumNode(2))), nil, true
			}
			return nil, nil, false
		case "lsblk":
			if len(args) > 0 && args[0] == "-rno" {
				return []byte("fakemed\n"), nil, true
			}
			return nil, nil, false
		case "systemd-repart":
			var defs string
			for _, a := range args {
				if v, ok := strings.CutPrefix(a, "--definitions="); ok {
					defs = v
				}
			}
			return []byte(fmt.Sprintf(`[
{"type":"esp","label":"EFI-SYSTEM","uuid":"u1","partno":1,"file":"%[1]s/01-copy.conf","node":%[2]q,"activity":"create"},
{"type":"root-x86-64","label":"root","uuid":"u2","partno":2,"file":"%[1]s/02-copy.conf","node":%[3]q,"activity":"create"}]`, defs, espDev, rootDev)), nil, true
		case "blkid":
			dev := args[len(args)-1]
			want := args[2]
			if want == "TYPE" {
				if dev == espDev {
					return []byte("vfat\n"), nil, true
				}
				return []byte("ext4\n"), nil, true
			}
			fx.cmd.mu.Lock()
			fx.cmd.uuidCalls[dev]++
			suffix := map[bool]string{true: "OLD", false: "NEW"}[fx.cmd.uuidCalls[dev]%2 == 1]
			fx.cmd.mu.Unlock()
			if dev == espDev {
				return []byte("ABCD-" + suffix + "\n"), nil, true
			}
			return []byte("root-" + suffix + "\n"), nil, true
		case "mount":
			dev, dir := args[0], args[1]
			w := func(rel, text string) {
				p := filepath.Join(dir, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if dev == espDev {
				mntEFI = dir
				w("EFI/systemd/systemd-bootx64.efi", "sd-boot")
				w("EFI/BOOT/BOOTX64.EFI", "fallback")
				w(ukiPath, "sealed-uki")
				w("EFI/Linux/medium-live/boot.efi", "live-uki")
				w("EFI/Linux/medium-live/boot.efi.d/live.addon.efi", "live-addon")
				w("loader/entries/bootc_composefs-abc123.conf", ukiConf)
				w("loader/entries/medium-live.conf", "title TunaOS Live\nefi /EFI/Linux/medium-live/boot.efi\n")
			} else {
				mntRoot = dir
				w(depDir+"etc/containers/policy.json", "{}\n")
				w("state/os/default/var/lib/extensions/medium-sysinstall.raw", "sysext")
				if err := os.Symlink("/nix/store/absent/os-release", filepath.Join(dir, depDir+"etc/os-release")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/var/lib/icefish/machine-id", filepath.Join(dir, depDir+"etc/machine-id")); err != nil {
					t.Fatal(err)
				}
			}
			return nil, nil, true
		case "umount":
			if mntRoot != "" && mntEFI != "" && len(keep) == 0 {
				snap := func(base, prefix string) {
					_ = filepath.Walk(base, func(p string, fi os.FileInfo, err error) error {
						if err != nil {
							return filepath.SkipDir // the checks below miss the file
						}
						if fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
							return nil
						}
						rel, _ := filepath.Rel(base, p)
						b, _ := os.ReadFile(p)
						keep[prefix+rel] = string(b)
						return nil
					})
				}
				snap(mntRoot, "")
				snap(mntEFI, "efi/")
			}
			return nil, nil, true
		}
		return nil, nil, false
	}

	// The running system is the image that the install copies.
	writeFile(t, filepath.Join(fx.root, "etc/os-release"), "NAME=\"Icefish\"\nID=nixos\n")
	// Point mediumRoot at fakemed2.
	fx.cmd.mediumNode(2)
	if err := os.WriteFile(fx.real.CmdlinePath, []byte("root=UUID=0b0b0b0b-0000-4000-8000-000000000002 ro tunaos.live\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(fx.root, "dev/disk/by-uuid/0b0b0b0b-0000-4000-8000-000000000002"))
	if err := os.Symlink(fx.cmd.mediumNode(2), filepath.Join(fx.root, "dev/disk/by-uuid/0b0b0b0b-0000-4000-8000-000000000002")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fx.cmd.mediumNode(2), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	plan := fixturePlan(Encryption{Type: "tpm2_luks"})
	if err := fx.real.Install(context.Background(), plan, &recReporter{}); err != nil {
		t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
	}

	if got := keep["efi/loader/entries/bootc_composefs-abc123.conf"]; got != ukiConf {
		t.Errorf("UKI BLS entry was rewritten:\n%s", got)
	}
	if got := keep["efi/"+ukiPath]; got != "sealed-uki" {
		t.Errorf("UKI binary = %q, want sealed-uki", got)
	}
	if _, ok := keep[depDir+"etc/crypttab"]; ok {
		t.Errorf("crypttab must not be written for a UKI-only ESP")
	}
	for _, gone := range []string{
		"efi/loader/entries/medium-live.conf",
		"efi/EFI/Linux/medium-live/boot.efi",
		"efi/EFI/Linux/medium-live/boot.efi.d/live.addon.efi",
		"state/os/default/var/lib/extensions/medium-sysinstall.raw",
	} {
		if _, ok := keep[gone]; ok {
			t.Errorf("medium-only file %s survived", gone)
		}
	}
	for _, want := range []string{depDir + "etc/passwd", depDir + "etc/group", depDir + "etc/shadow"} {
		if _, ok := keep[want]; !ok {
			t.Errorf("missing %s on target", want)
		}
	}
	if tmp := keep[depDir+"etc/tmpfiles.d/tunaos-home-ada.conf"]; !strings.Contains(tmp, "d /home/ada 0700 ada ada -") {
		t.Errorf("tmpfiles = %q", tmp)
	}
	cmds := fx.cmd.normalized()
	if strings.Contains(cmds, "efibootmgr") {
		t.Errorf("efibootmgr must not run without shim:\n%s", cmds)
	}
}
