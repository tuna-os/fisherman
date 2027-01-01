package varlinkapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/tuna-os/fisherman/internal/postfix"
	"github.com/tuna-os/fisherman/internal/repart"
	"github.com/tuna-os/fisherman/internal/varlink"
)

// The migrate service of the tunaOS installer medium (tunaOS#4908,
// installer-medium/docs/btrfs-seed-migrate-hook.md). When the root of the
// medium is a read-only btrfs seed with a zram sprout, io.tunaos.Install.Migrate
// moves the live root onto an unlocked volume while the system runs, and
// medium-migrate-finish then makes the disk bootable. The service starts one
// migration in a boot, never stops it and cannot undo it.
const (
	ifaceMigrate         = "io.tunaos.Install.Migrate"
	defaultMigrateSocket = "/run/tunaos/" + ifaceMigrate
	defaultMigrateFinish = "/usr/libexec/medium-migrate-finish"
	defaultSeedDevPath   = "/run/medium-seed-dev"
	xbootldrType         = "bc13c2ff-59e6-4262-a352-b275fd6f7172"
)

// migrateCheckTimeout bounds Check. Run has no limit: a slow stick is not a
// failure, and nothing can stop the migration anyway.
const migrateCheckTimeout = 20 * time.Second

// sproutRoom is what the live session can have written: the size of the zram
// sprout (medium-seed-zram, SEED_ZRAM_SIZE), which moves with the root.
const sproutRoom int64 = 2 << 30

func (r Real) migrateSocket() string {
	if r.MigrateSocket != "" {
		return r.MigrateSocket
	}
	return defaultMigrateSocket
}

func (r Real) migrateFinish() string {
	if r.MigrateFinish != "" {
		return r.MigrateFinish
	}
	return defaultMigrateFinish
}

func (r Real) seedDevPath() string {
	if r.SeedDevPath != "" {
		return r.SeedDevPath
	}
	return defaultSeedDevPath
}

// migrateSupported asks Check. No socket, or no finish script to make the
// disk bootable, means no: this medium has no such install. An error means
// that the service is there and gave no usable answer.
func (r Real) migrateSupported(ctx context.Context) (bool, error) {
	if !fileExists(r.migrateFinish()) {
		return false, nil
	}
	c, err := varlink.Dial(r.migrateSocket())
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ECONNREFUSED):
		return false, nil
	case err != nil:
		return false, err
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	if err := c.SetDeadline(time.Now().Add(migrateCheckTimeout)); err != nil {
		return false, err
	}
	var out struct {
		Supported bool `json:"supported"`
	}
	if err := c.Call(ifaceMigrate+".Check", nil, &out); err != nil {
		return false, err
	}
	return out.Supported, nil
}

// notStarted are the errors of Run after which the service has changed
// nothing. Every other error, and a connection that ends early, can mean a
// root that is half on the target.
var notStarted = map[string]bool{
	ifaceMigrate + ".NotSupported":  true,
	ifaceMigrate + ".InvalidTarget": true,
	varlink.ErrPermissionDenied:     true,
	varlink.ErrInvalidParameter:     true,
	varlink.ErrMethodNotFound:       true,
	varlink.ErrInterfaceNotFound:    true,
}

// migrateRun calls Run on c and passes each reply to on. started is false only
// when the service said that it changed nothing.
func migrateRun(c *varlink.Client, target string, on func(step string, pct int)) (started bool, err error) {
	st, err := c.CallMore(ifaceMigrate+".Run", map[string]string{"target": target})
	if err != nil {
		return true, err
	}
	last := ""
	for {
		var ev struct {
			Step     string `json:"step"`
			Progress int    `json:"progress"`
		}
		ok, err := st.Next(&ev)
		if err != nil {
			var ve *varlink.Error
			if errors.As(err, &ve) {
				return last != "" || !notStarted[ve.Name], errors.New(migrateErrText(ve))
			}
			return true, fmt.Errorf("the migrate service went away: %w", err)
		}
		if !ok {
			break
		}
		last = ev.Step
		on(ev.Step, ev.Progress)
	}
	if last != "done" {
		return true, fmt.Errorf("the migrate service stopped at step %q", last)
	}
	return true, nil
}

// migrateErrText is one line for a person: the error's short name and the
// reason the service gives.
func migrateErrText(e *varlink.Error) string {
	text := strings.TrimPrefix(e.Name, ifaceMigrate+".")
	var p struct {
		Step    string `json:"step"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	b, _ := json.Marshal(e.Params)
	_ = json.Unmarshal(b, &p)
	for _, s := range []string{p.Step, p.Reason, p.Message} {
		if s != "" {
			text += ": " + s
		}
	}
	return text
}

// seedMedium is the medium that the live system runs from.
type seedMedium struct {
	root  string          // the seed partition
	disk  string          // its disk, or the loop device medium-sr0 puts on a CD
	under map[string]bool // every device below the seed, a Ventoy stick included
	table repart.Table
	// bootable: one ESP, and one /boot (GRUB) or none (systemd-boot). These are
	// the layouts that medium-migrate-finish can make bootable. It refuses any
	// other one only after the move.
	bootable bool
}

// seedMedium reads the medium from the file that the initrd wrote. With the
// sprout added, the mount names zram, so lsblk shows the medium as a disk that
// nothing uses.
func (r Real) seedMedium(ctx context.Context) (*seedMedium, error) {
	seed := readTrim(r.seedDevPath())
	if seed == "" {
		return nil, fmt.Errorf("%s names no seed device", r.seedDevPath())
	}
	m := &seedMedium{root: seed, under: map[string]bool{}}
	below := func(dev string) ([]string, error) {
		out, err := r.cmd().Run(ctx, "lsblk", []string{"-nrspo", "NAME", dev}, CmdOpts{})
		if err != nil {
			return nil, err
		}
		names := strings.Fields(string(out))
		for _, n := range names {
			m.under[n] = true
		}
		return names, nil
	}
	names, err := below(seed)
	if err != nil {
		return nil, fmt.Errorf("reading the seed device: %w", err)
	}
	// lsblk does not look below a loop device: a Ventoy stick holds the ISO
	// file, or the mapped device, that the loop device reads.
	for _, n := range names {
		backing := readTrim(filepath.Join(r.sysRoot(), "class/block", filepath.Base(n), "loop/backing_file"))
		if backing == "" {
			continue
		}
		backing, err := r.backingDevice(ctx, filepath.Base(n), backing)
		if err != nil {
			return nil, fmt.Errorf("finding the disk that holds the medium: %w", err)
		}
		if _, err := below(backing); err != nil {
			return nil, fmt.Errorf("reading the disk that holds the medium: %w", err)
		}
	}
	if m.disk, err = r.parentDisk(ctx, seed); err != nil {
		return nil, err
	}
	if m.table, err = r.partitionTable(ctx, m.disk); err != nil {
		return nil, err
	}
	esps, boots := 0, 0
	for _, p := range m.table.Partitions {
		switch {
		case strings.EqualFold(p.Type, espType):
			esps++
		case strings.EqualFold(p.Type, xbootldrType):
			boots++
		}
	}
	m.bootable = esps == 1 && boots <= 1
	return m, nil
}

// backingDevice is the device that a loop device reads, or that holds the file it
// reads. The initrd attached the loop, and its mounts are gone since. The kernel
// then names the path below that mount: a CD is /sr0, not /dev/sr0 (tuna-os/tunaOS
// run 53068581342).
func (r Real) backingDevice(ctx context.Context, loop, backing string) (string, error) {
	if strings.HasPrefix(backing, "/dev/") {
		return backing, nil
	}
	// sysfs has each block device, and no file of a stick is named like one.
	if name := strings.TrimPrefix(backing, "/"); !strings.Contains(name, "/") {
		if _, err := os.Stat(filepath.Join(r.sysRoot(), "class/block", name)); err == nil {
			return "/dev/" + name, nil
		}
	}
	if strings.HasPrefix(backing, "/mapper/") {
		return "/dev" + backing, nil
	}
	out, err := r.cmd().Run(ctx, "findmnt", []string{"-n", "-o", "SOURCE", "-T", backing}, CmdOpts{})
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	out, err = r.cmd().Run(ctx, "losetup", []string{"-n", "--raw", "-O", "BACK-MAJ:MIN", "/dev/" + loop}, CmdOpts{})
	if err != nil {
		return "", err
	}
	dev, err := os.Readlink(filepath.Join(r.sysRoot(), "dev/block", strings.TrimSpace(string(out))))
	if err != nil {
		return "", err
	}
	return "/dev/" + filepath.Base(dev), nil
}

// ---- what this boot already did ---------------------------------------------

// The migrate state of this boot, a file on the daemon's tmpfs: the service
// migrates once in a boot, and a daemon that starts again must know it. No
// file means that nothing was decided.
const (
	// migrateCopied: the service gave no usable answer, so this boot's
	// install copies the medium and restarts, whatever Check says later.
	migrateCopied = "copied"
	// migrateStarted: Run was called and its end is not known.
	migrateStarted = "started"
	migrateFailed  = "failed"
	migrateDone    = "done"
)

func (r Real) migrateStatePath() string { return filepath.Join(r.workDir(), "migrate-state") }

func (r Real) migrateState() string { return readTrim(r.migrateStatePath()) }

// setMigrateState stores state; "" forgets it.
func (r Real) setMigrateState(state string) error {
	if state == "" {
		if err := os.Remove(r.migrateStatePath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(r.workDir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(r.migrateStatePath(), []byte(state+"\n"), 0o600)
}

// willMigrate is the one decision that Probe reports and Install follows.
// medium is nil when the install copies the medium.
func (r Real) willMigrate(ctx context.Context) (medium *seedMedium, err error) {
	ok, err := r.migrateSupported(ctx)
	if err != nil || !ok {
		return nil, err
	}
	m, err := r.seedMedium(ctx)
	if err != nil {
		return nil, &mediumError{err}
	}
	if !m.bootable {
		return nil, nil
	}
	return m, nil
}

// mediumError: Check says yes, but the medium cannot be read.
type mediumError struct{ err error }

func (e *mediumError) Error() string { return e.err.Error() }
func (e *mediumError) Unwrap() error { return e.err }

// ---- the install steps of a migration ---------------------------------------

// planMigrate decides at the start of an install whether it migrates, and
// makes every check that can still refuse it before a disk is written.
func (c *installRun) planMigrate(ctx context.Context) error {
	switch c.r.migrateState() {
	case "", migrateCopied:
	case migrateDone:
		return c.fail(ReasonMigrate, ActionRestartMedium,
			"this live system already moved to a disk; restart from the installer medium to install again")
	default:
		return c.fail(ReasonMigrate, ActionRestartMedium,
			"an earlier install began to move this live system to a disk; restart from the installer medium to install again")
	}
	m, err := c.r.willMigrate(ctx)
	var me *mediumError
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.As(err, &me):
		return c.fail(ReasonMigrate, ActionRetry, "the live medium cannot be identified: %v", err)
	case err != nil:
		c.rep.Warn(StepValidateDevice, "the migrate service does not answer, so the medium is copied and the machine must restart: "+err.Error())
		if err := c.r.setMigrateState(migrateCopied); err != nil {
			return c.fail(ReasonInternal, ActionRetry, "storing the install mode: %v", err)
		}
		return nil
	}
	if err := c.r.setMigrateState(""); err != nil {
		return c.fail(ReasonInternal, ActionRetry, "storing the install mode: %v", err)
	}
	if m == nil {
		return nil
	}
	c.medium = m
	// addUser would refuse the name after the move, where nothing can be undone.
	if u := c.plan.Target.User; u != nil && c.r.accountExists(u.Username) {
		return c.fail(ReasonUnsupported, ActionChangeSettings,
			"the live system already has an account %q: choose another user name", u.Username)
	}
	return nil
}

// accountExists reports whether addUser would refuse name: a user or a group
// of the running system has it, in /etc or in /usr/lib (nss-altfiles).
func (r Real) accountExists(name string) bool {
	for _, f := range []string{"etc/passwd", "etc/group", "usr/lib/passwd", "usr/lib/group"} {
		lines, err := readLines(filepath.Join("/", r.Root, f))
		if err == nil && usedName(lines, name) {
			return true
		}
	}
	return false
}

// refuseSharedTypes stops an install into free space when the disk already has
// an ESP, a /boot or a root of the types that the install makes. repart would
// adopt that partition in place of a new one, and medium-migrate-finish
// refuses a disk with two of them, but only after the move.
func (c *installRun) refuseSharedTypes(ctx context.Context, disk string) error {
	var t struct {
		PartitionTable struct {
			Partitions []struct {
				Node string `json:"node"`
				Type string `json:"type"`
			} `json:"partitions"`
		} `json:"partitiontable"`
	}
	// No table, or one that cannot be read, has nothing to share; freeSpace
	// judges both.
	if out, err := c.cmd().Run(ctx, "sfdisk", []string{"--json", disk}, CmdOpts{}); err == nil {
		_ = json.Unmarshal(out, &t)
	}
	for _, have := range t.PartitionTable.Partitions {
		for _, p := range c.table.Partitions {
			if strings.EqualFold(have.Type, p.Type) && !strings.EqualFold(p.Type, repart.BIOSType) {
				return c.fail(ReasonUnsupported, ActionChangeSettings,
					"%s already has a partition of a type that the install makes (%s): erase the disk or choose another one", disk, have.Node)
			}
		}
	}
	return nil
}

// openForMigrate is the mount step. It ends all work on the keyslots: after
// the move a failure cannot be undone, so nothing that can fail waits.
func (c *installRun) openForMigrate(ctx context.Context) error {
	if err := c.refuseEmptyPassphrase(ctx); err != nil {
		return err
	}
	if err := c.unlockRoot(ctx); err != nil {
		return err
	}
	if err := c.wipeInstallKey(ctx, StepMount); err != nil {
		return err
	}
	c.settle(ctx)
	c.rep.Progress(StepMount, 100, "")
	return nil
}

// migrateRoot is the install_os step: the live root moves to the new volume,
// then the boot files follow. The finish belongs to this step because the
// disk does not boot without it.
func (c *installRun) migrateRoot(ctx context.Context) error {
	client, err := varlink.Dial(c.r.migrateSocket())
	if err != nil {
		return c.fail(ReasonMigrate, ActionRetry, "the migrate service does not answer: %v", err)
	}
	defer client.Close()
	if err := c.r.setMigrateState(migrateStarted); err != nil {
		return c.fail(ReasonInternal, ActionRetry, "storing the install mode: %v", err)
	}
	if err := c.rep.Commit(); err != nil {
		_ = c.r.setMigrateState("")
		return err
	}
	// From here the volume belongs to the running system: no cleanup may
	// close it, and no cancel may stop a command.
	c.live, c.mapperOpen = true, false
	ctx = context.WithoutCancel(ctx)

	const msg = "Moving the running system to the disk"
	c.rep.Progress(StepInstallOS, 0, msg)
	started, err := migrateRun(client, c.rootDev, func(step string, pct int) {
		switch step {
		case "add_target":
			c.rep.Progress(StepInstallOS, 1, msg)
		case "remove_sprout":
			c.rep.Progress(StepInstallOS, 3, msg)
		case "copy":
			c.rep.Progress(StepInstallOS, 5+max(0, min(100, pct))*85/100, msg)
		}
	})
	if err != nil && !started {
		c.live, c.mapperOpen = false, true
		_ = c.r.setMigrateState("")
		return c.fail(ReasonMigrate, ActionRetry, "the running system cannot move to the disk: %v", err)
	}
	if err != nil {
		return c.fail(ReasonMigrate, ActionRestartMedium, "moving the running system to the disk: %v", err)
	}
	c.rep.Progress(StepInstallOS, 90, "Making the disk bootable")
	if _, err := c.runCmd(ctx, CmdOpts{}, c.r.migrateFinish(), c.plan.Disk.Path); err != nil {
		return c.stepFail(err, ReasonMigrate, ActionRestartMedium, "making the disk bootable")
	}
	c.rep.Progress(StepInstallOS, 100, "")
	return nil
}

// configureLive applies ConfigureTarget to the root that the session runs on.
// It works through a second mount of the same file system at its top level, as
// medium-migrate-finish does: the deployment's /etc is the live /etc, and
// configureTarget keeps its refusal of any root outside the scratch tree.
// There is no machine-id check: this system booted, so it has its own id.
func (c *installRun) configureLive(ctx context.Context) error {
	dir := c.mnt("root")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return c.fail(ReasonInternal, ActionRestartMedium, "creating a mount point: %v", err)
	}
	if _, err := c.runCmd(ctx, CmdOpts{}, "mount", "-o", "rw,subvolid=5", c.rootDev, dir); err != nil {
		return c.stepFail(err, ReasonInternal, ActionRestartMedium, "mounting the moved root")
	}
	c.mounts = append(c.mounts, dir)
	if err := c.findDeployments(); err != nil {
		return err
	}
	if err := c.configure(ctx); err != nil {
		return err
	}
	if u := c.plan.Target.User; u != nil && u.Username != "" {
		// The session goes on, so the new account can log in before any boot
		// runs the tmpfiles entry that makes its home.
		conf := "/etc/tmpfiles.d/tunaos-home-" + u.Username + ".conf"
		if _, err := c.runCmd(ctx, CmdOpts{}, "systemd-tmpfiles", "--create", conf); err != nil {
			c.rep.Warn(StepConfigure, "the home directory of "+u.Username+" is made at the next start: "+err.Error())
		}
	}
	return nil
}

// liveFixups is the post_fixups step. medium-migrate-finish did the boot
// entries, the UUIDs and rd.luks.name, the volume already has its full size,
// and the UUID of a mounted file system never changes. What is left is the
// medium's system extension; the running system keeps its open copy.
func (c *installRun) liveFixups(context.Context) error {
	if _, err := postfix.RemoveMediumExtras(c.mnt("root"), ""); err != nil {
		c.rep.Warn(StepPostFixups, "a file of the installer medium stays on the installed system: "+err.Error())
	}
	if !c.liveSessionUndone() {
		c.rep.Warn(StepPostFixups, "the account and the settings of the live session stay on the installed system")
	}
	c.rep.Progress(StepPostFixups, 100, "")
	return nil
}

// liveSessionUndone tells whether the medium recorded what its live session
// changed. The first start from the disk then removes the live account and its
// settings (medium-live-undo in tunaOS). A medium without it leaves them.
func (c *installRun) liveSessionUndone() bool {
	for _, v := range []string{"ostree/deploy/*/var", "state/os/*/var"} { // ostree, composefs
		found, err := filepath.Glob(filepath.Join(c.mnt("root"), v, "lib/medium-live/undo/complete"))
		if err == nil && len(found) > 0 {
			return true
		}
	}
	return false
}

func (c *installRun) liveBootloader(context.Context) error {
	c.rep.Progress(StepBootloader, 100, "the boot files are on the disk")
	return nil
}

// finalizeLive drops the second mount and the scratch tree. The volume stays
// open: the session runs on it.
func (c *installRun) finalizeLive(ctx context.Context) error {
	if _, err := c.runCmd(ctx, CmdOpts{}, "sync"); err != nil {
		return c.stepFail(err, ReasonInternal, ActionRestartMedium, "syncing")
	}
	if err := c.closeAll(ctx); err != nil {
		c.rep.Warn(StepFinalize, "a second mount of the root stays until the next start: "+err.Error())
	}
	if err := c.r.setMigrateState(migrateDone); err != nil {
		return c.fail(ReasonInternal, ActionRestartMedium, "storing the end of the install: %v", err)
	}
	c.finalized = true
	c.removeWork()
	c.rep.Progress(StepFinalize, 100, "")
	return nil
}

// removeWork removes the scratch tree. After a move the tree can still hold a
// mount of the running root, so only rmdir may touch the mount points.
func (c *installRun) removeWork() {
	if c.work == "" {
		return
	}
	if !c.live {
		_ = os.RemoveAll(c.work)
		return
	}
	_ = os.RemoveAll(filepath.Join(c.work, "repart.d"))
	for _, d := range []string{c.mnt("root"), filepath.Join(c.work, "mnt"), c.work} {
		_ = os.Remove(d)
	}
}
