package varlinkapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tuna-os/fisherman/internal/handoff"
	"github.com/tuna-os/fisherman/internal/varlink"
)

// fakeMigrate is io.tunaos.Install.Migrate on a temporary socket, with the
// replies of medium-migrate-varlink.
type fakeMigrate struct {
	path      string
	supported bool
	checkErr  *varlink.Error

	mu      sync.Mutex
	targets []string
	// run answers Run; nil is a migration that works.
	run func(w varlink.ReplyWriter) error
	// onRun is called when Run arrives, before a reply.
	onRun func()
}

func newFakeMigrate(t *testing.T) *fakeMigrate {
	t.Helper()
	dir, err := os.MkdirTemp("", "mig") // t.TempDir can exceed the socket path limit
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeMigrate{path: filepath.Join(dir, "s"), supported: true}
	srv := varlink.NewServer(varlink.ServiceInfo{Product: "medium-migrate"}, nil)
	srv.Handle(ifaceMigrate+".Check", func(_ context.Context, _ *varlink.Call, w varlink.ReplyWriter) error {
		if f.checkErr != nil {
			return f.checkErr
		}
		var reason any
		if !f.supported {
			reason = "the live root is not a btrfs seed with a zram sprout"
		}
		return w.Reply(map[string]any{"supported": f.supported, "reason": reason}, false)
	})
	srv.Handle(ifaceMigrate+".Run", func(_ context.Context, c *varlink.Call, w varlink.ReplyWriter) error {
		var p struct{ Target string }
		if err := c.Decode(&p); err != nil || !c.More {
			t.Errorf("Run: more = %v, decode = %v", c.More, err)
		}
		f.mu.Lock()
		f.targets = append(f.targets, p.Target)
		f.mu.Unlock()
		if f.onRun != nil {
			f.onRun()
		}
		if f.run != nil {
			return f.run(w)
		}
		return migrateReplies(w, "add_target:0", "remove_sprout:0", "copy:0", "copy:40", "copy:99", "done:100")
	})
	l, err := net.Listen("unix", f.path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done; os.RemoveAll(dir) })
	return f
}

// migrateReplies sends "step:percent" replies; done ends the stream.
func migrateReplies(w varlink.ReplyWriter, steps ...string) error {
	for _, s := range steps {
		step, pct, _ := strings.Cut(s, ":")
		if err := w.Reply(map[string]any{"step": step, "progress": json.Number(pct)}, step != "done"); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeMigrate) ran() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.targets)
}

// migrateFixture is installFixture on a seed medium.
type migrateFixture struct {
	*installFixture
	svc *fakeMigrate
	// left is the moved root when the second mount goes, relative path to text.
	left map[string]string
	// calls is the order of the calls that matter, the service's included.
	mu    sync.Mutex
	calls []string
	// fail makes a command fail.
	fail map[string]error
	// targetTable is what sfdisk says about the target; "" is the default.
	targetTable string
	// umountFails keeps the second mount busy.
	umountFails bool
	// undoRecord is the record of medium-live-undo on the medium.
	undoRecord bool
}

const (
	fDep       = "ostree/deploy/default/deploy/abc.0/"
	fLiveID    = "0123456789abcdef0123456789abcdef"
	fMediumExt = "ostree/deploy/default/var/lib/extensions/medium-sysinstall.raw"
)

func newMigrateFixture(t *testing.T, tpm bool) *migrateFixture {
	fx := &migrateFixture{installFixture: newInstallFixture(t, tpm), svc: newFakeMigrate(t),
		left: map[string]string{}, fail: map[string]error{}}
	finish := filepath.Join(fx.root, "medium-migrate-finish")
	seed := filepath.Join(fx.root, "medium-seed-dev")
	for path, text := range map[string]string{finish: "", seed: fx.cmd.mediumNode(3) + "\n"} {
		if err := os.WriteFile(path, []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(fx.root, "etc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fx.root, "etc/passwd"), []byte("root:x:0:0::/root:/bin/sh\nliveuser:x:1000:1000::/var/home/liveuser:/bin/bash\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fx.real.MigrateSocket, fx.real.MigrateFinish, fx.real.SeedDevPath = fx.svc.path, finish, seed
	fx.svc.onRun = func() { fx.call("Run") }
	fx.cmd.hook = func(_ context.Context, name string, args []string, _ CmdOpts) ([]byte, error, bool) {
		line := filepath.Base(name) + " " + strings.Join(args, " ")
		switch filepath.Base(name) {
		case "systemd-repart", "cryptsetup", "mount", "umount", "medium-migrate-finish", "systemd-firstboot":
			fx.call(strings.Fields(line)[0] + map[bool]string{true: " " + args[0]}[name == "cryptsetup"])
		}
		for prefix, err := range fx.fail {
			if strings.HasPrefix(line, prefix) {
				return nil, err, true
			}
		}
		switch {
		case strings.HasPrefix(line, "lsblk -nrspo NAME "):
			return []byte(args[len(args)-1] + "\n/dev/fakemed\n"), nil, true
		case line == "sfdisk --json /dev/fake1" && fx.targetTable != "":
			return []byte(fx.targetTable), nil, true
		case strings.HasPrefix(line, "mount -o rw,subvolid=5 "):
			dir := args[3]
			if err := fx.cmd.mount(args[2], dir); err != nil {
				return nil, err, true
			}
			// The live system booted: it has a machine-id of its own.
			if fx.undoRecord {
				undo := filepath.Join(dir, "ostree/deploy/default/var/lib/medium-live/undo")
				if err := os.MkdirAll(undo, 0o700); err != nil {
					return nil, err, true
				}
				if err := os.WriteFile(filepath.Join(undo, "complete"), nil, 0o644); err != nil {
					return nil, err, true
				}
			}
			return nil, os.WriteFile(filepath.Join(dir, fDep, "etc/machine-id"), []byte(fLiveID+"\n"), 0o644), true
		case name == "umount":
			if fx.umountFails {
				return nil, errors.New("umount: target is busy"), true
			}
			dir := args[len(args)-1]
			_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					rel, _ := filepath.Rel(dir, p)
					fx.left[rel] = readFile(t, p)
				}
				return nil
			})
			// What was mounted is no longer below the mount point.
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				os.RemoveAll(filepath.Join(dir, e.Name()))
			}
			return nil, nil, true
		}
		return nil, nil, false
	}
	return fx
}

func (fx *migrateFixture) call(s string) {
	fx.mu.Lock()
	fx.calls = append(fx.calls, s)
	fx.mu.Unlock()
}

func (fx *migrateFixture) state(t *testing.T) string {
	t.Helper()
	return fx.real.migrateState()
}

func passphrasePlan() InstallPlan {
	return fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("correct horse battery"))})
}

func installErr(t *testing.T, err error) *InstallError {
	t.Helper()
	var ie *InstallError
	if !errors.As(err, &ie) {
		t.Fatalf("err = %v, want *InstallError", err)
	}
	return ie
}

// neverClosed fails when a command could take the volume away from the
// running system.
func (fx *migrateFixture) neverClosed(t *testing.T) {
	t.Helper()
	for _, bad := range []string{"cryptsetup close", "luksClose", "btrfstune", "tune2fs", "wipefs --all --force /dev/mapper"} {
		if strings.Contains(fx.cmd.normalized(), bad) {
			t.Errorf("%q ran on a migrated system:\n%s", bad, fx.cmd.normalized())
		}
	}
}

func TestMigrateDoesNotWarnWhenTheMediumRemovesTheLiveAccount(t *testing.T) {
	fx := newMigrateFixture(t, false)
	fx.undoRecord = true
	rep := &recReporter{}
	if err := fx.real.Install(context.Background(), passphrasePlan(), rep); err != nil {
		t.Fatalf("Install: %v", err)
	}
	if events := strings.Join(rep.events, "\n"); strings.Contains(events, "stay on the installed system") {
		t.Errorf("a warning about an account that goes away:\n%s", events)
	}
	if _, ok := fx.left["ostree/deploy/default/var/lib/medium-live/undo/complete"]; !ok {
		t.Error("the record is gone: the first start would keep the live account")
	}
}

func TestMigrateInstall(t *testing.T) {
	fx := newMigrateFixture(t, false)
	rep := &recReporter{}
	plan := passphrasePlan()
	if err := fx.real.Install(context.Background(), plan, rep); err != nil {
		t.Fatalf("Install: %v\n%s", err, fx.cmd.normalized())
	}
	cmds := strings.ReplaceAll(fx.cmd.normalized()+strings.Join(fx.crypt.lines, "\n")+"\n", fx.svc.path, "$SOCKET")
	golden(t, "real_install_migrate.txt", cmds)
	// The step ids and their order are the same as for a copy.
	if got, want := rep.started(), PlannedSteps(plan); !slices.Equal(got, want) {
		t.Errorf("steps = %v, want %v", got, want)
	}
	want := []string{"systemd-repart", "cryptsetup luksUUID", "cryptsetup open", "cryptsetup open", "Run",
		"medium-migrate-finish", "mount", "systemd-firstboot", "umount"}
	if !slices.Equal(fx.calls, want) {
		t.Errorf("calls = %v\nwant    %v", fx.calls, want)
	}
	if got := fx.svc.ran(); len(got) != 1 || !mapperRe.MatchString(got[0]) || !strings.HasPrefix(got[0], "/dev/mapper/") {
		t.Errorf("Run targets = %v, want the unlocked volume once", got)
	}
	fx.neverClosed(t)

	// ConfigureTarget reached the running root, next to its own machine-id.
	if got := fx.left[fDep+"etc/machine-id"]; got != fLiveID+"\n" {
		t.Errorf("machine-id = %q", got)
	}
	if got := fx.left[fDep+"etc/shadow"]; !strings.Contains(got, "\nada:$6$") {
		t.Errorf("shadow = %q", got)
	}
	if got := fx.left[fDep+"etc/gdm/custom.conf"]; !strings.Contains(got, "AutomaticLogin=ada") {
		t.Errorf("gdm = %q", got)
	}
	if _, ok := fx.left[fMediumExt]; ok {
		t.Error("the medium's system extension stays")
	}
	// The boot files belong to medium-migrate-finish.
	if got := fx.left[fDep+"etc/fstab"]; !strings.Contains(got, "root-OLD") {
		t.Errorf("fishermand rewrote fstab: %q", got)
	}
	events := strings.Join(rep.events, "\n")
	if !strings.Contains(events, "stay on the installed system") {
		t.Errorf("no warning about the live account:\n%s", events)
	}
	for _, secret := range []string{"correct horse battery", "user pw 123"} {
		if strings.Contains(cmds, secret) || strings.Contains(events, secret) {
			t.Errorf("the secret %q reached a command line or an event", secret)
		}
	}
	entries, _ := os.ReadDir(fx.work)
	if len(entries) != 2 || entries[0].Name() != "migrate-state" || entries[1].Name() != recoverySlotDir {
		t.Errorf("left in the work directory: %v, want only the state and the slot of the recovery key", entries)
	}

	// The handoff confirms it, and the session goes on.
	d, _ := fx.real.DecideHandoff(context.Background())
	keeps, err := fx.real.Handoff(context.Background(), handoff.ModeMigrate)
	if d.Mode != handoff.ModeMigrate || err != nil || !keeps {
		t.Errorf("decision = %+v, keeps = %v, err = %v", d, keeps, err)
	}
	if _, err := fx.real.Handoff(context.Background(), handoff.ModeSoftReboot); !errors.Is(err, handoff.ErrDeferred) {
		t.Errorf("soft_reboot: %v", err)
	}

	// A second install in this boot is refused before any command.
	before := fx.cmd.normalized()
	ie := installErr(t, fx.real.Install(context.Background(), plan, &recReporter{}))
	if ie.NextAction != ActionRestartMedium || fx.cmd.normalized() != before {
		t.Errorf("second install: %+v", ie)
	}
}

// TestMigrateDefinitions: the root is an encrypted volume with room for the
// medium's root and what the session wrote, and nothing is copied.
func TestMigrateDefinitions(t *testing.T) {
	fx := newMigrateFixture(t, true)
	var defs string
	hook := fx.cmd.hook
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "systemd-repart" {
			for _, a := range args {
				if dir, ok := strings.CutPrefix(a, "--definitions="); ok {
					for _, n := range []string{"01", "02", "03"} {
						defs += readFile(t, filepath.Join(dir, n+"-copy.conf"))
					}
				}
			}
		}
		return hook(ctx, name, args, o)
	}
	plan := fixturePlan(Encryption{Type: "tpm2_luks_passphrase", Passphrase: ptr(Secret("pass phrase 1"))})
	if err := fx.real.Install(context.Background(), plan, &recReporter{}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(defs, "CopyBlocks") {
		t.Errorf("a partition is copied:\n%s", defs)
	}
	for _, want := range []string{"SizeMinBytes=104857600\nSizeMaxBytes=104857600", "SizeMinBytes=268435456\nSizeMaxBytes=268435456",
		"Format=btrfs\nSizeMinBytes=5010980864\n", "Encrypt=key-file+tpm2\nTPM2PCRs=7"} {
		if !strings.Contains(defs, want) {
			t.Errorf("no %q in:\n%s", want, defs)
		}
	}
}

// TestMigrateKeys: every change of a keyslot, and the test for an empty
// passphrase, comes before the move.
func TestMigrateKeys(t *testing.T) {
	t.Run("tpm only", func(t *testing.T) {
		fx := newMigrateFixture(t, true)
		fx.svc.onRun = func() {
			if !strings.Contains(strings.Join(fx.crypt.lines, "\n"), "systemd-cryptenroll --wipe-slot=0 --password") {
				t.Error("the recovery key had not replaced the install key when the move began")
			}
		}
		if err := fx.real.Install(context.Background(), fixturePlan(Encryption{Type: "tpm2_luks"}), &recReporter{}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("gnome-setup", func(t *testing.T) {
		fx := newMigrateFixture(t, true)
		plan := fixturePlan(Encryption{Type: "tpm2_luks", Passphrase: ptr(Secret(""))})
		if err := fx.real.Install(context.Background(), plan, &recReporter{}); err != nil {
			t.Fatal(err)
		}
		// CryptEnroll replaces it afterwards, on the volume in use.
		if entries, _ := os.ReadDir(filepath.Join(fx.work, transientKeyDir)); len(entries) != 1 {
			t.Errorf("install keys = %v, want the one of the volume", entries)
		}
	})
	t.Run("empty passphrase", func(t *testing.T) {
		fx := newMigrateFixture(t, false)
		fx.cmd.emptyOpens = true
		ie := installErr(t, fx.real.Install(context.Background(), passphrasePlan(), &recReporter{}))
		if !strings.Contains(ie.Message, "empty passphrase") || ie.NextAction != ActionRetry || len(fx.svc.ran()) != 0 {
			t.Errorf("error = %+v, Run calls = %v", ie, fx.svc.ran())
		}
	})
}

// TestMigrateNotSupported: the block copy stays as it is without the service,
// with a no, and without the script that makes the disk bootable.
func TestMigrateNotSupported(t *testing.T) {
	for name, set := range map[string]func(*migrateFixture){
		"no socket":     func(fx *migrateFixture) { fx.real.MigrateSocket = filepath.Join(fx.root, "absent") },
		"not supported": func(fx *migrateFixture) { fx.svc.supported = false },
		"no finish":     func(fx *migrateFixture) { fx.real.MigrateFinish = filepath.Join(fx.root, "absent") },
	} {
		t.Run(name, func(t *testing.T) {
			fx := newMigrateFixture(t, false)
			fx.cmd.hook = nil
			set(fx)
			rep := &recReporter{}
			if err := fx.real.Install(context.Background(), passphrasePlan(), rep); err != nil {
				t.Fatal(err)
			}
			if want := readFile(t, "testdata/golden/real_install_passphrase.txt"); fx.cmd.normalized()+strings.Join(fx.crypt.lines, "\n")+"\n" != want {
				t.Errorf("the commands of the copy changed:\n%s", fx.cmd.normalized())
			}
			if len(fx.svc.ran()) != 0 || slices.Contains(rep.events, "commit") {
				t.Error("a copy called Run or refused a cancel")
			}
			if d, _ := fx.real.DecideHandoff(context.Background()); d.Mode != handoff.ModeReboot {
				t.Errorf("decision = %+v", d)
			}
			if _, err := fx.real.Handoff(context.Background(), handoff.ModeMigrate); !errors.Is(err, handoff.ErrNotMigrated) {
				t.Errorf("handoff migrate: %v", err)
			}
		})
	}
}

// TestMigrateMediumLayout: a medium with an ESP and no /boot (systemd-boot)
// moves. medium-migrate-finish refuses one with no ESP, but only
// after the move, so such a medium is copied.
func TestMigrateMediumLayout(t *testing.T) {
	const boot, root = "BC13C2FF-59E6-4262-A352-B275FD6F7172", "0FC63DAF-8483-4772-8E79-3D69D8477DE4"
	table, _ := newMigrateFixture(t, false).cmd.sfdisk("/dev/fakemed")
	if !strings.Contains(string(table), boot) {
		t.Fatalf("the medium has no /boot:\n%s", table)
	}
	for name, tc := range map[string]struct {
		table string
		want  string
	}{
		"systemd-boot": {strings.Replace(string(table), boot, root, 1), handoff.ModeMigrate},
		"no ESP":       {strings.Replace(string(table), "C12A7328-F81F-11D2-BA4B-00A0C93EC93B", boot, 1), handoff.ModeReboot},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newMigrateFixture(t, false)
			fx.real.Sfdisk = func(context.Context, string) ([]byte, error) { return []byte(tc.table), nil }
			m, err := fx.real.willMigrate(context.Background())
			if err != nil || (m != nil) != (tc.want == handoff.ModeMigrate) {
				t.Errorf("willMigrate = %+v, %v", m, err)
			}
			if d, _ := fx.real.DecideHandoff(context.Background()); d.Mode != tc.want {
				t.Errorf("decision = %+v", d)
			}
		})
	}
}

// TestLiveSessionUndone: the record is in the /var of ostree or of composefs.
func TestLiveSessionUndone(t *testing.T) {
	for dir, want := range map[string]bool{
		"ostree/deploy/default/var": true, "state/os/default/var": true, "elsewhere/var": false,
	} {
		c := &installRun{work: t.TempDir()}
		undo := filepath.Join(c.mnt("root"), dir, "lib/medium-live/undo")
		if err := os.MkdirAll(undo, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(undo, "complete"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := c.liveSessionUndone(); got != want {
			t.Errorf("%s: liveSessionUndone = %v", dir, got)
		}
	}
}

// TestMigrateCheckFails: a service that gives no answer never blocks the
// install, and the handoff says what the install did.
func TestMigrateCheckFails(t *testing.T) {
	fx := newMigrateFixture(t, false)
	fx.cmd.hook = nil
	fx.svc.checkErr = &varlink.Error{Name: varlink.ErrInternal}
	rep := &recReporter{}
	if err := fx.real.Install(context.Background(), passphrasePlan(), rep); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(rep.events, "\n"), "warn validate_device: the migrate service does not answer") {
		t.Errorf("no warning: %v", rep.events)
	}
	fx.svc.checkErr = nil
	if d, _ := fx.real.DecideHandoff(context.Background()); d.Mode != handoff.ModeReboot {
		t.Errorf("decision after a copy = %+v", d)
	}
}

// TestMigrateRefusedBeforeWriting: what can stop a migration later stops it
// before a disk is written.
func TestMigrateRefusedBeforeWriting(t *testing.T) {
	esp := `{"partitiontable":{"label":"gpt","sectorsize":512,"firstlba":34,"lastlba":134217694,"partitions":[
 {"node":"/dev/fake1p1","start":2048,"size":204800,"type":"C12A7328-F81F-11D2-BA4B-00A0C93EC93B","uuid":"X"}]}}`
	for _, tc := range []struct {
		name   string
		set    func(*testing.T, *migrateFixture, *InstallPlan)
		action string
		text   string
	}{
		{"the user name of the live account", func(_ *testing.T, _ *migrateFixture, p *InstallPlan) { p.Target.User.Username = "liveuser" },
			ActionChangeSettings, "already has an account"},
		{"free space next to an ESP", func(_ *testing.T, fx *migrateFixture, p *InstallPlan) { p.Erase, fx.targetTable = false, esp },
			ActionChangeSettings, "erase the disk"},
		{"no seed device", func(_ *testing.T, fx *migrateFixture, _ *InstallPlan) { fx.real.SeedDevPath = "/nonexistent" },
			ActionRetry, "cannot be identified"},
		{"the disk under a Ventoy loop device", func(t *testing.T, fx *migrateFixture, _ *InstallPlan) {
			dir := filepath.Join(fx.real.SysRoot, "class/block/fakemed/loop")
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "backing_file"), []byte("/ventoy/tuna.iso\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			hook := fx.cmd.hook
			fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
				switch name + " " + strings.Join(args, " ") {
				case "findmnt -n -o SOURCE -T /ventoy/tuna.iso":
					return []byte("/dev/fake1p1\n"), nil, true
				case "lsblk -nrspo NAME /dev/fake1p1":
					return []byte("/dev/fake1p1\n/dev/fake1\n"), nil, true
				}
				return hook(ctx, name, args, o)
			}
		}, ActionChooseAnotherDisk, "is the live medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newMigrateFixture(t, false)
			plan := passphrasePlan()
			tc.set(t, fx, &plan)
			ie := installErr(t, fx.real.Install(context.Background(), plan, &recReporter{}))
			if ie.Step != StepValidateDevice || ie.NextAction != tc.action || !strings.Contains(ie.Message, tc.text) {
				t.Errorf("error = %+v", ie)
			}
			if cmds := fx.cmd.normalized(); strings.Contains(cmds, "wipefs") || strings.Contains(cmds, "systemd-repart") || len(fx.svc.ran()) != 0 {
				t.Errorf("a disk was written:\n%s", cmds)
			}
		})
	}
}

// TestBackingDevice: the loop device of a CD or Ventoy boot was attached in the
// initrd, whose mounts are gone, so the kernel names a path that does not exist.
func TestBackingDevice(t *testing.T) {
	sys := t.TempDir()
	for _, dir := range []string{"class/block/sr0", "dev/block"} {
		if err := os.MkdirAll(filepath.Join(sys, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../../devices/pci/block/sdb/sdb1", filepath.Join(sys, "dev/block/8:17")); err != nil {
		t.Fatal(err)
	}
	for backing, want := range map[string]string{
		"/dev/dm-0":          "/dev/dm-0",
		"/sr0":               "/dev/sr0",
		"/mapper/ventoy":     "/dev/mapper/ventoy",
		"/mnt/ventoy/a.iso":  "/dev/sdc1",
		"/tuna.iso":          "/dev/sdb1",
		"/folder/tuna-2.iso": "/dev/sdb1",
	} {
		fx := newMigrateFixture(t, false)
		fx.real.SysRoot = sys
		fx.cmd.hook = func(_ context.Context, name string, args []string, _ CmdOpts) ([]byte, error, bool) {
			switch name + " " + strings.Join(args, " ") {
			case "findmnt -n -o SOURCE -T /mnt/ventoy/a.iso":
				return []byte("/dev/sdc1\n"), nil, true
			case "losetup -n --raw -O BACK-MAJ:MIN /dev/loop0":
				return []byte("8:17\n"), nil, true
			}
			return nil, errors.New("exit status 1"), true
		}
		if got, err := fx.real.backingDevice(context.Background(), "loop0", backing); err != nil || got != want {
			t.Errorf("backingDevice(%q) = %q, %v; want %q", backing, got, err, want)
		}
	}
}

// TestMigrateFreeSpace: an install next to other partitions wipes nothing.
func TestMigrateFreeSpace(t *testing.T) {
	fx := newMigrateFixture(t, false)
	plan := passphrasePlan()
	plan.Erase = false
	if err := fx.real.Install(context.Background(), plan, &recReporter{}); err != nil {
		t.Fatal(err)
	}
	if cmds := fx.cmd.normalized(); strings.Contains(cmds, "wipefs") || !strings.Contains(cmds, "--empty=allow") {
		t.Errorf("commands:\n%s", cmds)
	}
}

// TestMigrateFailures: once the move began, each failure asks for a restart of
// the medium, the volume stays open, and no later install starts.
func TestMigrateFailures(t *testing.T) {
	failed := func(steps ...string) func(varlink.ReplyWriter) error {
		return func(w varlink.ReplyWriter) error {
			if err := migrateReplies(w, steps...); err != nil {
				return err
			}
			return &varlink.Error{Name: ifaceMigrate + ".Failed", Params: map[string]string{"step": "copy", "message": "No space left on device"}}
		}
	}
	for _, tc := range []struct {
		name string
		set  func(*migrateFixture)
		step string
		text string
	}{
		{"Failed", func(fx *migrateFixture) { fx.svc.run = failed("add_target:0", "copy:10") }, StepInstallOS, "Failed: copy: No space left on device"},
		{"Failed as the first reply", func(fx *migrateFixture) { fx.svc.run = failed() }, StepInstallOS, "No space left"},
		{"AlreadyStarted", func(fx *migrateFixture) {
			fx.svc.run = func(varlink.ReplyWriter) error {
				return &varlink.Error{Name: ifaceMigrate + ".AlreadyStarted", Params: map[string]any{"step": "copy", "progress": 3, "failed": true}}
			}
		}, StepInstallOS, "AlreadyStarted: copy"},
		{"an end with no done", func(fx *migrateFixture) {
			fx.svc.run = func(w varlink.ReplyWriter) error {
				return w.Reply(map[string]any{"step": "copy", "progress": 50}, false)
			}
		}, StepInstallOS, `stopped at step "copy"`},
		{"finish", func(fx *migrateFixture) {
			fx.fail["medium-migrate-finish"] = &CmdError{Name: "medium-migrate-finish", Err: exitErr(1), Stderr: "ERROR: no boot entry"}
		}, StepInstallOS, "making the disk bootable"},
		{"second mount", func(fx *migrateFixture) { fx.fail["mount"] = errors.New("exit status 32") }, StepConfigure, "mounting the moved root"},
		{"firstboot", func(fx *migrateFixture) { fx.fail["systemd-firstboot"] = errors.New("exit status 9") }, StepConfigure, "configuring the target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newMigrateFixture(t, false)
			tc.set(fx)
			rep := &recReporter{}
			plan := passphrasePlan()
			ie := installErr(t, fx.real.Install(context.Background(), plan, rep))
			if ie.Step != tc.step || ie.NextAction != ActionRestartMedium || !strings.Contains(ie.Message, tc.text) ||
				!strings.Contains(ie.Message, "Restart from the installer medium") {
				t.Errorf("error = %+v", ie)
			}
			fx.neverClosed(t)
			if got := rep.started(); got[len(got)-1] != StepCleanup {
				t.Errorf("steps = %v", got)
			}
			if d, _ := fx.real.DecideHandoff(context.Background()); d.Mode != handoff.ModeReboot || fx.state(t) != migrateFailed {
				t.Errorf("decision = %+v, state = %q", d, fx.state(t))
			}
			before := fx.cmd.normalized()
			again := installErr(t, fx.real.Install(context.Background(), plan, &recReporter{}))
			if again.NextAction != ActionRestartMedium || fx.cmd.normalized() != before || len(fx.svc.ran()) != 1 {
				t.Errorf("a second install after a failure: %+v", again)
			}
		})
	}
}

// TestMigrateConnectionLost: the service can still work on the volume when
// its connection ends, so this counts as started.
func TestMigrateConnectionLost(t *testing.T) {
	fx := newMigrateFixture(t, false)
	l, err := net.Listen("unix", fx.svc.path+"2")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		// Check, then a Run that ends with no reply.
		for _, reply := range []string{`{"parameters":{"supported":true,"reason":null}}` + "\x00", ""} {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Read(make([]byte, 4096))
			_, _ = conn.Write([]byte(reply))
			conn.Close()
		}
	}()
	fx.real.MigrateSocket = fx.svc.path + "2"
	ie := installErr(t, fx.real.Install(context.Background(), passphrasePlan(), &recReporter{}))
	if ie.NextAction != ActionRestartMedium || !strings.Contains(ie.Message, "went away") {
		t.Errorf("error = %+v", ie)
	}
	fx.neverClosed(t)
}

// TestMigrateNotStarted: the service refused and changed nothing, so the
// volume is closed as after any failure, and a retry works.
func TestMigrateNotStarted(t *testing.T) {
	for _, name := range []string{ifaceMigrate + ".InvalidTarget", ifaceMigrate + ".NotSupported", varlink.ErrPermissionDenied} {
		t.Run(name, func(t *testing.T) {
			fx := newMigrateFixture(t, false)
			fx.svc.run = func(varlink.ReplyWriter) error {
				return &varlink.Error{Name: name, Params: map[string]string{"reason": "it is on the medium"}}
			}
			ie := installErr(t, fx.real.Install(context.Background(), passphrasePlan(), &recReporter{}))
			if ie.NextAction != ActionRetry || ie.Reason != ReasonMigrate || strings.Contains(ie.Message, "Restart") {
				t.Errorf("error = %+v", ie)
			}
			if !strings.Contains(fx.cmd.normalized(), "cryptsetup close $MAPPER") {
				t.Error("the unused volume stays open")
			}
			fx.svc.run = nil
			fx.crypt.slots = []int{0}
			if err := fx.real.Install(context.Background(), passphrasePlan(), &recReporter{}); err != nil {
				t.Errorf("retry: %v", err)
			}
		})
	}
}

// TestMigrateBusySecondMount: nothing deletes files through a mount of the
// running root that does not go away.
func TestMigrateBusySecondMount(t *testing.T) {
	for name, firstboot := range map[string]error{"complete": nil, "failed": errors.New("exit status 9")} {
		t.Run(name, func(t *testing.T) {
			fx := newMigrateFixture(t, false)
			fx.umountFails = true
			if firstboot != nil {
				fx.fail["systemd-firstboot"] = firstboot
			}
			if err := fx.real.Install(context.Background(), passphrasePlan(), &recReporter{}); (err != nil) != (firstboot != nil) {
				t.Fatalf("Install = %v", err)
			}
			m, _ := filepath.Glob(filepath.Join(fx.work, "install-*/mnt/root", fDep, "etc/machine-id"))
			if len(m) != 1 {
				t.Error("the running root lost its files")
			}
			fx.neverClosed(t)
		})
	}
}

// TestMigrateCancel: a cancel before the move is a normal cancel; the move
// does not begin.
func TestMigrateCancel(t *testing.T) {
	fx := newMigrateFixture(t, false)
	err := fx.real.Install(context.Background(), passphrasePlan(), &recReporter{commitErr: context.Canceled})
	if err == nil || len(fx.svc.ran()) != 0 || fx.state(t) != "" {
		t.Fatalf("err = %v, Run calls = %v, state = %q", err, fx.svc.ran(), fx.state(t))
	}
	if !strings.Contains(fx.cmd.normalized(), "cryptsetup close $MAPPER") {
		t.Error("the volume stays open after a cancel")
	}
}

// TestMigrateDaemonRestart: a daemon that died during the move does not know
// its end, so the next one installs nothing.
func TestMigrateDaemonRestart(t *testing.T) {
	fx := newMigrateFixture(t, false)
	if err := fx.real.setMigrateState(migrateStarted); err != nil {
		t.Fatal(err)
	}
	ie := installErr(t, fx.real.Install(context.Background(), passphrasePlan(), &recReporter{}))
	if ie.NextAction != ActionRestartMedium || fx.cmd.normalized() != "" {
		t.Errorf("error = %+v, commands:\n%s", ie, fx.cmd.normalized())
	}
}

// TestMigrateProbe: Probe says migrate and does not offer the medium, which
// lsblk shows with no mount below a sprout.
func TestMigrateProbe(t *testing.T) {
	fx := newMigrateFixture(t, false)
	hook := fx.cmd.hook
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "lsblk" && strings.Contains(args[len(args)-1], "KNAME") {
			return []byte(`{"blockdevices":[
 {"name":"/dev/fake1","kname":"/dev/fake1","type":"disk","size":68719476736,"rm":false,"hotplug":false,"ro":false,"mountpoints":[null]},
 {"name":"/dev/fakemed","kname":"/dev/fakemed","type":"disk","size":68719476736,"rm":true,"hotplug":true,"ro":false,"mountpoints":[null]}]}`), nil, true
		}
		return hook(ctx, name, args, o)
	}
	for _, supported := range []bool{true, false} {
		fx.svc.supported = supported
		p, err := fx.real.Probe(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Handoff.Mode == handoff.ModeMigrate; got != supported {
			t.Errorf("supported %v: handoff = %+v", supported, p.Handoff)
		}
		for _, d := range p.Disks {
			if want := d.Path == "/dev/fake1" || !supported; d.Eligible != want {
				t.Errorf("supported %v: %s eligible = %v", supported, d.Path, d.Eligible)
			}
		}
	}
}

// TestMigrateThroughTheDaemon drives the wire: Cancel during the move is
// refused and the install goes on, then Handoff with no mode is migrate and
// the session keeps running.
func TestMigrateThroughTheDaemon(t *testing.T) {
	fx := newMigrateFixture(t, false)
	moving, goOn := make(chan struct{}), make(chan struct{})
	fx.svc.onRun = func() { close(moving); <-goOn }
	svc := NewService(fx.real, nil)
	srv := varlink.NewServer(varlink.ServiceInfo{Product: "fishermand-test"}, nil)
	svc.Register(srv)
	path := fx.svc.path + "d"
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done }) // after the clients close
	dial := func() *varlink.Client {
		c, err := varlink.Dial(path)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(20 * time.Second))
		t.Cleanup(func() { c.Close() })
		return c
	}
	st, err := dial().CallMore(IfaceFisherman+".Install", map[string]any{"confirmed": true, "config": map[string]any{
		"disk": "/dev/fake1", "installMode": "erase",
		"encryption": map[string]string{"type": "luks_passphrase", "passphrase": "correct horse battery"}}})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		select {
		case <-moving:
		case <-time.After(15 * time.Second):
			t.Error("Run was never called")
			return
		}
		var ve *varlink.Error
		if err := dial().Call(IfaceFisherman+".Cancel", nil, nil); !errors.As(err, &ve) || ve.Name != IfaceFisherman+".NotCancellable" {
			t.Errorf("Cancel during the move: %v", err)
		}
		close(goOn)
	}()
	var last Event
	for {
		var ev Event
		ok, err := st.Next(&ev)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if ev.OverallPct < last.OverallPct {
			t.Errorf("the bar went back from %d to %d", last.OverallPct, ev.OverallPct)
		}
		last = ev
	}
	if last.Event != EvComplete {
		t.Fatalf("last event = %+v", last)
	}
	var out struct {
		Mode                string
		SessionKeepsRunning bool
	}
	if err := dial().Call(IfaceFisherman+".Handoff", nil, &out); err != nil || out.Mode != "migrate" || !out.SessionKeepsRunning {
		t.Errorf("Handoff = %+v, %v", out, err)
	}
}

// TestCommitAndCancelRace: whichever comes first wins, never both.
func TestCommitAndCancelRace(t *testing.T) {
	s := NewService(NewMock(Scenario{}, 0), nil)
	ctx, finish, err := s.begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s.cancel()
	if err := s.commit(ctx); !errors.Is(err, context.Canceled) || s.committed {
		t.Errorf("commit after a cancel = %v, committed = %v", err, s.committed)
	}
	finish(false)
	// The next install starts with a cancel that works again.
	ctx, finish, _ = s.begin(context.Background())
	defer finish(false)
	if err := s.commit(ctx); err != nil || !s.committed {
		t.Errorf("commit = %v", err)
	}
}

// TestConfigureRunningRootCopiesNothing: after a move the settings of the live
// session are already in the deployment, which is the same /etc.
func TestConfigureRunningRootCopiesNothing(t *testing.T) {
	fx := newInstallFixture(t, false)
	root := filepath.Join(fx.work, "install-1", "mnt", "root")
	dep := filepath.Join(root, fDep)
	for path, text := range map[string]string{
		"etc/locale.conf": "LANG=de_DE.UTF-8\n", "etc/vconsole.conf": "KEYMAP=de\n", "usr/share/gnome-initial-setup/vendor.conf": "[pages]\nskip=privacy\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dep, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dep, path), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(dep, "etc"), filepath.Join(fx.root, "etc")); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.real.configureTarget(context.Background(), root, []string{dep}, TargetConfig{CopyLocale: true, CopyKeymap: true}); err != nil {
		t.Fatal(err)
	}
	if got := fx.cmd.normalized(); got != "" {
		t.Errorf("a command copied /etc over itself: %s", got)
	}
	if got := readFile(t, filepath.Join(dep, gisEtcVendorConf)); !strings.Contains(got, "skip=privacy;language;keyboard") {
		t.Errorf("vendor.conf = %q", got)
	}
}

// TestMigrateTakenGroupName: a group alone takes the name too, and the refusal
// comes before a disk is written.
func TestMigrateTakenGroupName(t *testing.T) {
	fx := newMigrateFixture(t, false)
	plan := passphrasePlan()
	f := filepath.Join(fx.root, "etc/group")
	if err := os.WriteFile(f, []byte("root:x:0:\n"+plan.Target.User.Username+":x:1001:\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ie := installErr(t, fx.real.Install(context.Background(), plan, &recReporter{}))
	if ie.Step != StepValidateDevice || ie.NextAction != ActionChangeSettings {
		t.Errorf("error = %+v", ie)
	}
	if len(fx.svc.ran()) != 0 || strings.Contains(fx.cmd.normalized(), "systemd-repart") {
		t.Errorf("the disk was touched:\n%s", fx.cmd.normalized())
	}
}

// TestMigrateRepartLogsButFollowsNoCopy: repart copies nothing for a move, so
// no copy progress is read from it, but a failure is on record all the same.
func TestMigrateRepartLogsButFollowsNoCopy(t *testing.T) {
	fx := newMigrateFixture(t, false)
	var journal bytes.Buffer
	fx.real.Log = slog.New(slog.NewTextHandler(&journal, nil))
	var opts CmdOpts
	next := fx.cmd.hook
	fx.cmd.hook = func(ctx context.Context, name string, args []string, o CmdOpts) ([]byte, error, bool) {
		if name == "systemd-repart" {
			opts = o
			return nil, &CmdError{Name: name, Err: errors.New("exit status 1"), Log: "why it failed"}, true
		}
		return next(ctx, name, args, o)
	}
	err := fx.real.Install(context.Background(), passphrasePlan(), &recReporter{})
	if ie := installErr(t, err); ie.Reason != ReasonRepartError {
		t.Fatalf("reason = %q", ie.Reason)
	}
	if opts.OnStderr != nil || opts.OnNotify != nil {
		t.Error("a move reads copy progress")
	}
	if !slices.Equal(opts.Env, repartEnv) {
		t.Errorf("repart env = %q", opts.Env)
	}
	if !strings.Contains(journal.String(), `line="why it failed"`) {
		t.Errorf("journal:\n%s", journal.String())
	}
}
