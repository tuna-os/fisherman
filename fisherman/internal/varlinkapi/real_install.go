package varlinkapi

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tuna-os/fisherman/internal/crypt"
	fsinstall "github.com/tuna-os/fisherman/internal/install"
	"github.com/tuna-os/fisherman/internal/postfix"
	"github.com/tuna-os/fisherman/internal/probe"
	"github.com/tuna-os/fisherman/internal/repart"
)

// ESPType is the GPT partition type of the EFI system partition.
const espType = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"

// cleanupTimeout bounds the cleanup after a failure or a cancel. Cleanup
// runs on a context that survives the cancel, or every umount would fail at
// once.
const cleanupTimeout = 3 * time.Minute

// Install mirrors the live medium onto plan.Disk. The steps, in order:
//
//	validate_device  the target is a whole, unmounted disk that is not the
//	                 medium, and the medium's partitions fit
//	partition        systemd-repart writes the target GPT and copies every
//	                 medium partition with CopyBlocks= (this is where the
//	                 bytes move; the root lands in LUKS2)
//	luks             the user's passphrase replaces the install key and a
//	                 recovery key is added; for a TPM-only disk the recovery
//	                 key replaces the install key
//	tpm2_enroll      the TPM2 token repart sealed to PCR 7 is verified
//	mount            the root is unlocked, every copied filesystem gets a
//	                 fresh UUID, then root, /boot and the ESP are mounted
//	install_os       the copy is checked: a deployment, a pristine machine-id
//	configure        ConfigureTarget: locale, keymap, time zone, hostname,
//	                 the user account (systemd-firstboot --root, useradd)
//	post_fixups      internal/postfix: references rewritten, live entry gone,
//	                 rd.luks.name and crypttab, the root grown
//	bootloader       the firmware boot entry (efibootmgr)
//	finalize         unmount, close the LUKS volume, drop the temporary state
//
// When the live medium can move its running root (migrate.go), the same steps
// do other work: partition copies nothing, mount only unlocks the root,
// install_os is the move and medium-migrate-finish, configure works on the
// running root, and finalize leaves the volume open. From the start of the
// move a cancel is refused, a failure asks for a restart of the medium, and
// cleanup never closes the volume.
//
// On a failure or a cancel the cleanup step unmounts and closes everything it
// opened, on a context that survives the cancel, and the original error is
// returned: an *InstallError, or ctx.Err() for a cancel. An erased disk is
// left as the failed step left it. A shared disk loses the partitions this
// install made, so that a second try has the free space again.
//
// Secrets: the passphrase travels on stdin or in a pipe and never reaches an
// argument list, a log or an error message.
func (r Real) Install(ctx context.Context, plan InstallPlan, rep Reporter) error {
	run := &installRun{r: r, plan: plan, rep: rep, uuidMap: map[string]string{}}
	err := run.execute(ctx)
	if err == nil {
		return nil
	}
	if run.live {
		// The root can be half on the target, or on a disk that does not
		// boot. A cancel cannot be the cause: it was refused.
		_ = r.setMigrateState(migrateFailed)
	}
	run.cleanup(rep)
	if !run.live && ctx.Err() != nil {
		return ctx.Err()
	}
	var ie *InstallError
	if !errors.As(err, &ie) {
		ie = &InstallError{Step: run.step, Reason: ReasonInternal, Message: err.Error(), NextAction: ActionReportBug}
	}
	if run.live {
		ie.NextAction = ActionRestartMedium
		ie.Message += ". Restart from the installer medium and install again; the medium is unchanged"
	}
	return ie
}

// installRun is the state of one Install.
type installRun struct {
	r    Real
	plan InstallPlan
	rep  Reporter
	step string

	work string // scratch tree, a tmpfs

	table       repart.Table
	defs        []repart.Definition
	mediumDisk  string
	mediumRoot  string
	tpm2        bool // the root is sealed to the TPM
	esp, boot   string
	rootPart    string // the LUKS container
	espPartNo   int
	luksUUID    string
	emptySlot   int64  // the slot of the transient key (transient_key.go)
	haveEmpty   bool   // the transient key slot exists
	keepEmpty   bool   // leave it (SysInstall Run: gnome-setup replaces it)
	tkey        []byte // the transient key repart encrypted with
	tkeyPath    string // its file on the daemon's tmpfs
	userPass    []byte // the enrolled passphrase; nil when none
	recoveryKey []byte // the enrolled recovery key; nil when the frontend enrols one
	tokenTPM2   bool
	mapper      string
	rootDev     string
	rootFS      string
	mounts      []string // mount points, in mount order
	mapperOpen  bool
	deployments []string
	report      postfix.Report
	finalized   bool
	// before is where the partitions of a shared disk started when the
	// install began. Nil: erase, no table, or not read yet.
	before   map[uint64]bool
	uuidMap  map[string]string // old filesystem UUID to new
	rootUUID string            // the root filesystem's new UUID, for root=UUID= on the boot entries

	medium *seedMedium // set: this install moves the running system
	live   bool        // the move began: the volume belongs to the session
}

func (c *installRun) cmd() Commander { return c.r.cmd() }

func (c *installRun) fail(reason, action, format string, a ...any) *InstallError {
	return &InstallError{Step: c.step, Reason: reason, Message: fmt.Sprintf(format, a...), NextAction: action}
}

// runCmd runs a program; a cancel wins over the program's own error.
func (c *installRun) runCmd(ctx context.Context, o CmdOpts, name string, args ...string) ([]byte, error) {
	out, err := c.cmd().Run(ctx, name, args, o)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, err
}

// begin starts a step.
func (c *installRun) begin(step string) {
	c.step = step
	c.rep.Start(step)
}

func (c *installRun) end() { c.rep.Done(c.step) }

func (r Real) diskGone(path string) bool {
	if r.DiskExists != nil {
		return !r.DiskExists(path)
	}
	return !fileExists(path)
}

// stepFail maps an error of the current step to an InstallError. A target
// disk that vanished is device_lost whatever the step was.
func (c *installRun) stepFail(err error, reason, action, what string) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	if c.r.diskGone(c.plan.Disk.Path) {
		return c.fail(ReasonDeviceLost, ActionChooseAnotherDisk, "%s disappeared while the install was running", c.plan.Disk.Path)
	}
	return c.fail(reason, action, "%s: %v", what, err)
}

func (c *installRun) execute(ctx context.Context) error {
	// either picks the step of a copy or of a migration when it runs:
	// validate_device decides which one this install is.
	either := func(copied, migrated func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			if c.medium != nil {
				return migrated(ctx)
			}
			return copied(ctx)
		}
	}
	steps := []struct {
		id string
		fn func(context.Context) error
	}{
		{StepValidateDevice, c.validateDevice},
		{StepPartition, c.partition},
		{StepLUKS, c.enrollLUKS},
		{StepTPM2Enroll, c.verifyTPM2},
		{StepMount, either(c.mountTarget, c.openForMigrate)},
		{StepInstallOS, either(c.checkCopy, c.migrateRoot)},
		{StepConfigure, either(c.configure, c.configureLive)},
		{StepPostFixups, either(c.postFixups, c.liveFixups)},
		{StepBootloader, either(c.bootloader, c.liveBootloader)},
		{StepFinalize, either(c.finalize, c.finalizeLive)},
	}
	planned := map[string]bool{}
	for _, s := range PlannedSteps(c.plan) {
		planned[s] = true
	}
	for _, s := range steps {
		if !planned[s.id] {
			continue
		}
		if c.live {
			ctx = context.WithoutCancel(ctx)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		c.begin(s.id)
		if err := s.fn(ctx); err != nil {
			return err
		}
		c.end()
	}
	return nil
}

// ---- validate_device -----------------------------------------------------

func (c *installRun) validateDevice(ctx context.Context) error {
	enc := c.plan.Encryption
	switch enc.Type {
	case "luks_passphrase", "tpm2_luks", "tpm2_luks_passphrase":
	default:
		return c.fail(ReasonUnsupported, ActionChangeSettings,
			"the medium installer encrypts the root; an unencrypted install (%q) is not supported yet", enc.Type)
	}
	needsTPM := enc.Type == "tpm2_luks" || enc.Type == "tpm2_luks_passphrase"
	if needsTPM && !c.r.hasTPM2() {
		return c.fail(ReasonUnsupported, ActionChangeSettings, "this encryption type needs a TPM 2.0, and this machine has none")
	}
	c.tpm2 = needsTPM
	if enc.Type == "luks_passphrase" && enc.Passphrase == nil {
		return c.fail(ReasonUnsupported, ActionChangeSettings, "a passphrase is required for luks_passphrase")
	}
	if enc.Passphrase != nil && enc.Passphrase.Reveal() != "" {
		c.userPass = []byte(enc.Passphrase.Reveal())
	}
	// io.systemd.SysInstall Run: the install key's slot stays for gnome-setup.
	c.keepEmpty = enc.Passphrase != nil && enc.Passphrase.Reveal() == ""
	if enc.Type == "tpm2_luks_passphrase" && c.userPass == nil && !c.keepEmpty {
		return c.fail(ReasonUnsupported, ActionChangeSettings, "a passphrase is required for tpm2_luks_passphrase")
	}

	if err := c.planMigrate(ctx); err != nil {
		return err
	}

	target := c.plan.Disk.Path
	if target == "" {
		return c.fail(ReasonDeviceLost, ActionChooseAnotherDisk, "no target disk")
	}
	tv, err := c.r.prober(ctx).Target(target)
	if err != nil {
		return c.fail(ReasonDeviceLost, ActionChooseAnotherDisk, "%s cannot be read: %v", target, err)
	}
	if !tv.Eligible() {
		return c.fail(ReasonInternal, ActionChooseAnotherDisk, "%s cannot be installed to: %s", target, strings.Join(tv.Reasons, ", "))
	}
	c.plan.Disk.Path = tv.Device

	if m := c.medium; m != nil {
		if m.under[tv.Device] || sameDevice(m.disk, tv.Device) {
			return c.fail(ReasonInternal, ActionChooseAnotherDisk, "%s is the live medium", target)
		}
		c.mediumDisk, c.mediumRoot, c.table = m.disk, m.root, m.table
		var rootSize int64
		for _, p := range c.table.Partitions {
			if p.Node == c.mediumRoot {
				rootSize = p.SizeBytes
			}
		}
		// 16 MiB: the LUKS2 header.
		if c.defs, err = repart.GenerateMigrate(c.table, c.mediumRoot, c.tpm2, rootSize+sproutRoom+16<<20); err != nil {
			return c.fail(ReasonInternal, ActionReportBug, "%v", err)
		}
		if !c.plan.Erase {
			if err := c.refuseSharedTypes(ctx, tv.Device); err != nil {
				return err
			}
		}
	} else {
		mdisk, mroot, err := c.r.mediumRoot(ctx)
		if err != nil {
			return c.fail(ReasonInternal, ActionReportBug, "the live medium cannot be identified: %v", err)
		}
		if sameDevice(mdisk, tv.Device) {
			return c.fail(ReasonInternal, ActionChooseAnotherDisk, "%s is the live medium", target)
		}
		c.mediumDisk, c.mediumRoot = mdisk, mroot
		if c.table, err = c.r.partitionTable(ctx, mdisk); err != nil {
			return c.fail(ReasonInternal, ActionReportBug, "reading the medium partition table: %v", err)
		}
		if c.defs, err = repart.Generate(c.table, mroot, c.tpm2); err != nil {
			return c.fail(ReasonInternal, ActionReportBug, "%v", err)
		}
	}

	// The medium's partitions, plus room for the LUKS2 header and the GPT.
	var need int64 = 64 << 20
	if c.medium != nil {
		need += sproutRoom
	}
	for _, p := range c.table.Partitions {
		if !strings.EqualFold(p.Type, repart.BIOSType) {
			need += p.SizeBytes
		}
	}
	have := tv.SizeBytes
	if !c.plan.Erase {
		have = c.freeSpace(ctx, tv.Device, tv.SizeBytes)
	}
	if have < need {
		return c.fail(ReasonDiskTooSmall, ActionChooseAnotherDisk,
			"%s has %s %s, the installer needs %s", target, probe.SizeLabel(have),
			map[bool]string{true: "of room", false: "free"}[c.plan.Erase], probe.SizeLabel(need))
	}
	c.rep.Progress(StepValidateDevice, 100, "")
	return nil
}

// freeSpace is the free space of a disk the install shares.
func (c *installRun) freeSpace(ctx context.Context, disk string, size int64) int64 {
	out, err := c.cmd().Run(ctx, "sfdisk", []string{"--json", disk}, CmdOpts{})
	if err != nil {
		return size // no table at all
	}
	var t sfdiskTable
	if json.Unmarshal(out, &t) != nil {
		return 0
	}
	return freeBytes(t, size)
}

func sameDevice(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return ra == rb
}

// ---- partition ------------------------------------------------------------

// reparted is one partition systemd-repart reports.
type reparted struct {
	File     string `json:"file"`
	Node     string `json:"node"`
	PartNo   int    `json:"partno"`
	Activity string `json:"activity"`
}

func (c *installRun) partition(ctx context.Context) error {
	if err := os.MkdirAll(c.r.workDir(), 0o700); err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "creating %s: %v", c.r.workDir(), err)
	}
	work, err := os.MkdirTemp(c.r.workDir(), "install-")
	if err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "creating the scratch directory: %v", err)
	}
	c.work = work
	disk := c.plan.Disk.Path
	defs := c.defs
	if !c.plan.Erase {
		keep, err := c.keepDefinitions(ctx, disk)
		if err != nil {
			return c.stepFail(err, ReasonRepartError, ActionRetry, "reading the partitions of "+disk)
		}
		defs = append(keep, defs...)
	}
	defsDir := filepath.Join(work, "repart.d")
	if err := repart.Write(defsDir, defs); err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "writing the repart definitions: %v", err)
	}
	c.rep.Progress(StepPartition, 5, "Preparing "+disk)
	empty := "allow"
	if c.plan.Erase {
		// An old system on the disk can be live: LVM and RAID start at boot,
		// a swap partition can be on, a person can have opened a volume. The
		// kernel then cannot read the new table, and the install fails after
		// the old data is gone. Release the disk before the first write.
		if err := c.r.release(disk); err != nil {
			return c.fail(ReasonRepartError, ActionChooseAnotherDisk, "%s is in use and was not changed: %v", disk, err)
		}
		// Old signatures and kernel partition devices of the previous table
		// would make repart's new partitions busy, and its own wipe leaves
		// the old filesystems in place.
		if _, err := c.runCmd(ctx, CmdOpts{}, "wipefs", "--all", "--force", disk); err != nil {
			return c.stepFail(err, ReasonRepartError, ActionRetry, "wiping "+disk)
		}
		c.settle(ctx)
		empty = "force"
	}
	// Never the empty key: see transient_key.go.
	if c.tkey, err = newTransientKey(); err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "making the install key: %v", err)
	}
	if c.tkeyPath, err = c.r.writeTransientKey("pending-"+filepath.Base(work), c.tkey); err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "storing the install key: %v", err)
	}
	// The LUKS volume repart creates takes its data sector size from
	// --sector-size, and from a fixed 4096 when that is not given (systemd
	// 257, the EL10 base: the ioctl probe is not trusted to mean "the
	// device's"). A copied XFS keeps the 512-byte sectors the medium was made
	// with, and xfs_admin, xfs_repair and the kernel refuse an XFS whose
	// sector is smaller than the device's: the UUID never changed
	// (tuna-os/tunaOS#5119). The disk's own logical sector size is the
	// smallest the volume may have, so it is the one that always works.
	secsz, err := c.logicalSectorSize(ctx, disk)
	if err != nil {
		return c.stepFail(err, ReasonRepartError, ActionRetry, "reading the sector size of "+disk)
	}
	args := []string{"--dry-run=no", "--definitions=" + defsDir, "--empty=" + empty,
		"--sector-size=" + strconv.Itoa(secsz),
		"--key-file=" + c.tkeyPath, "--pretty=no", "--json=short", "--no-pager"}
	if c.tpm2 {
		args = append(args, "--tpm2-device=auto")
	}
	args = append(args, disk)
	opts := CmdOpts{Env: repartEnv}
	if c.medium != nil {
		// A migration copies nothing here, so there is no copy to follow.
		c.rep.Progress(StepPartition, 10, "Creating the partitions")
	} else {
		c.rep.Progress(StepPartition, 10, "Copying the installer image")
		cp := c.newCopyProgress()
		opts.OnStderr, opts.OnNotify = cp.onStderr, cp.onNotify
	}
	out, err := c.runCmd(ctx, opts, "systemd-repart", args...)
	if err != nil {
		c.logStderr("systemd-repart", err)
		return c.stepFail(err, ReasonRepartError, ActionRetry, "systemd-repart failed")
	}
	var created []reparted
	if err := json.Unmarshal(out, &created); err != nil {
		return c.fail(ReasonRepartError, ActionRetry, "systemd-repart printed an unreadable layout: %v", err)
	}
	c.settle(ctx)
	if err := c.assignPartitions(disk, created); err != nil {
		return err
	}
	c.rep.Progress(StepPartition, 100, "")
	return nil
}

// keepDefinitions is repart.Keep for the disk the install shares.
func (c *installRun) keepDefinitions(ctx context.Context, disk string) ([]repart.Definition, error) {
	out, err := c.cmd().Run(ctx, "sfdisk", []string{"--json", disk}, CmdOpts{})
	if err != nil {
		return nil, ctx.Err() // no table: no partition to keep
	}
	var t sharedTable
	if err := json.Unmarshal(out, &t); err != nil {
		return nil, err
	}
	var table repart.Table
	c.before = map[uint64]bool{}
	for i, p := range t.PartitionTable.Partitions {
		table.Partitions = append(table.Partitions, repart.Partition{Index: i + 1, Type: p.Type})
		c.before[p.Start] = true
	}
	return repart.Keep(table, c.defs), nil
}

// sharedTable is what an install into free space reads of `sfdisk --json`.
type sharedTable struct {
	PartitionTable struct {
		Partitions []struct {
			Node  string `json:"node"`
			Type  string `json:"type"`
			Start uint64 `json:"start"`
		} `json:"partitions"`
	} `json:"partitiontable"`
}

// removeAdded deletes the partitions this install made on a shared disk. A
// cancel or a failure after the partition step would leave them there, with no
// free space for a second try: the person could then only erase the disk, and
// lose the other system. Only a partition that was not there before is deleted.
func (c *installRun) removeAdded(ctx context.Context) error {
	disk := c.plan.Disk.Path
	out, err := c.cmd().Run(ctx, "sfdisk", []string{"--json", disk}, CmdOpts{})
	if err != nil {
		return err
	}
	var t sharedTable
	if err := json.Unmarshal(out, &t); err != nil {
		return err
	}
	var numbers []string
	for _, p := range t.PartitionTable.Partitions {
		if c.before[p.Start] {
			continue
		}
		number := p.Node[len(strings.TrimRight(p.Node, "0123456789")):]
		if number == "" {
			return fmt.Errorf("no partition number in %q", p.Node)
		}
		// A signature left behind would show up in the next partition here.
		if _, err := c.cmd().Run(ctx, "wipefs", []string{"--all", "--force", p.Node}, CmdOpts{}); err != nil {
			return err
		}
		numbers = append(numbers, number)
	}
	if len(numbers) == 0 {
		return nil
	}
	// --no-reread: a partition of the other system can be mounted.
	args := append([]string{"--no-reread", "--delete", disk}, numbers...)
	if _, err := c.cmd().Run(ctx, "sfdisk", args, CmdOpts{}); err != nil {
		return err
	}
	c.settle(ctx)
	return nil
}

// repartEnv makes systemd-repart say what it does, on its stderr. The
// failed event carries only one line, and on Snapper (tunaOS#5593) that
// was "Informing kernel about changed partitions..." with no reason after
// it; the lines before a failure go to the journal (logStderr). The target
// is explicit: a program with no controlling terminal reads
// systemd.log_target= from the kernel command line, which could send the
// lines to the kernel log instead. console-prefixed marks each line with its
// priority, so that the failed event can name the error and not a debug line
// printed after it (see tail).
var repartEnv = []string{"SYSTEMD_LOG_LEVEL=debug", "SYSTEMD_LOG_TARGET=console-prefixed"}

// logStderr writes the last lines a failed program printed to fishermand's
// journal at warning level, one record per line, so the reason a one-line
// message leaves out is on record. Nothing for a Quiet command: CmdError.Log
// is empty then.
func (c *installRun) logStderr(name string, err error) {
	var ce *CmdError
	if !errors.As(err, &ce) || ce.Log == "" {
		return
	}
	log := c.r.logger()
	lines := strings.Split(ce.Log, "\n")
	log.Warn(name+" failed; its last stderr lines follow", "step", c.step, "exit", ce.Err.Error(), "lines", len(lines))
	for _, l := range lines {
		log.Warn(name+" stderr", "line", l)
	}
}

// repartCopyRe matches the progress line of a block copy:
// "/dev/sda3 → /run/.../03-copy.conf 1.2G/14.8G  8%". systemd 263 puts the
// throughput between the sizes and the percentage ("1.2G/14.8G 120M/s  8%").
var repartCopyRe = regexp.MustCompile(`^.* → (\S+) \d+(\.\d+)?[KMGT]?/\d+(\.\d+)?[KMGT]?(\s+\S+/s)?\s+(\d+)%\s*$`)

// copyProgress turns systemd-repart's copy percentages into progress of
// the partition step: the copy takes 10 to 95 % of it. The partitions are
// copied one after the other and the percentage restarts for each, so the
// share is weighed by the size of the medium partition each definition
// mirrors: the small ESP and /boot must not fill the bar before the root
// starts. Only a higher value is sent.
//
// Two sources carry the percentages, and the first one heard wins:
//   - stderr lines, which repart draws only when stdout AND stderr are
//     terminals (systemd 257 of the EL10 base prints them to a pipe, the
//     upstream 263 of the medium's pinned tools does not: the bar stayed at
//     its first value for the whole copy, runs 46185991965 and 46189487282);
//   - sd_notify datagrams (X_SYSTEMD_PHASE_PROGRESS=N, with
//     X_SYSTEMD_PHASE=copying-partition) on the NOTIFY_SOCKET the command
//     runner gives repart. They name no partition, so the partitions are
//     counted in definition order: repart sends the phase without a
//     percentage when it starts to copy the next one.
//
// Either way the last percentage heard for a partition can be far below 100
// (repart sends at most one per 100 ms), so the start of the next partition
// completes the earlier ones.
type copyProgress struct {
	c     *installRun
	mu    sync.Mutex
	order []string           // definition file names, in the order repart copies
	size  map[string]float64 // bytes of the medium partition each one mirrors
	total float64
	done  map[string]float64 // fraction of each partition copied
	last  int                // last percentage sent for the step
	src   string             // "stderr" or "notify": the first source heard
	idx   int                // partition being copied, -1 before the first
}

func (c *installRun) newCopyProgress() *copyProgress {
	p := &copyProgress{c: c, size: map[string]float64{}, done: map[string]float64{}, last: 10, idx: -1}
	for _, d := range c.defs {
		sz := float64(c.partitionOf(d).SizeBytes)
		p.order = append(p.order, d.FileName)
		p.size[d.FileName] = sz
		p.total += sz
	}
	sort.Strings(p.order)
	return p
}

// start makes order[i] the partition being copied: repart copies them one
// after the other, so the earlier ones are complete.
func (p *copyProgress) start(i int) {
	if i <= p.idx {
		return
	}
	p.idx = i
	for _, f := range p.order[:i] {
		p.done[f] = 1
	}
}

// apply records that file is n percent copied and sends the step's progress.
func (p *copyProgress) apply(file string, n int) {
	p.done[file] = float64(n) / 100
	p.send()
}

func (p *copyProgress) send() {
	if p.total <= 0 {
		return
	}
	var copied float64
	for f, frac := range p.done {
		copied += p.size[f] * frac
	}
	// The reporter clamps only the overall value; the step's own percentage
	// (io.systemd.SysInstall) must not run back either.
	pct := 10 + int(copied/p.total*85)
	if pct <= p.last {
		return
	}
	p.last = pct
	p.c.rep.Progress(StepPartition, pct, "")
}

func (p *copyProgress) onStderr(line string) {
	m := repartCopyRe.FindStringSubmatch(line)
	if m == nil {
		return
	}
	n, err := strconv.Atoi(m[5])
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.src == "notify" {
		return
	}
	p.src = "stderr"
	file := filepath.Base(m[1])
	p.start(slices.Index(p.order, file))
	p.apply(file, n)
}

// onNotify reads one sd_notify datagram of repart.
func (p *copyProgress) onNotify(msg string) {
	copying, pct := false, -1
	for _, line := range strings.Split(msg, "\n") {
		switch k, v, _ := strings.Cut(line, "="); k {
		case "X_SYSTEMD_PHASE":
			copying = v == "copying-partition"
		case "X_SYSTEMD_PHASE_PROGRESS":
			if n, err := strconv.Atoi(v); err == nil {
				pct = n
			}
		}
	}
	if !copying || pct > 100 || len(p.order) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.src == "stderr" {
		return
	}
	if pct < 0 { // the next partition starts
		p.start(min(p.idx+1, len(p.order)-1))
		p.send()
		return
	}
	p.src = "notify"
	p.start(0) // a percentage before any start is the first partition's
	p.apply(p.order[p.idx], pct)
}

// assignPartitions maps the partitions repart created to their roles by the
// definition each came from, never by a filesystem guess: definition NN-copy
// mirrors medium partition NN.
func (c *installRun) assignPartitions(disk string, created []reparted) error {
	byFile := map[string]reparted{}
	for _, p := range created {
		if p.Activity == "create" {
			byFile[filepath.Base(p.File)] = p
		}
	}
	for i, def := range c.defs {
		p, ok := byFile[def.FileName]
		if !ok {
			return c.fail(ReasonRepartError, ActionRetry, "systemd-repart did not create the partition for %s", def.FileName)
		}
		node := p.Node
		if node == "" {
			node = partNode(disk, p.PartNo+1)
		}
		med := c.partitionOf(def)
		switch {
		case med.Node == c.mediumRoot:
			c.rootPart = node
		case strings.EqualFold(med.Type, espType):
			c.esp, c.espPartNo = node, p.PartNo+1
		case c.boot == "":
			c.boot = node
		default:
			c.rep.Warn(StepPartition, fmt.Sprintf("partition %d of the medium has no known role and is copied unchanged", i+1))
		}
	}
	if c.esp == "" || c.rootPart == "" {
		return c.fail(ReasonRepartError, ActionRetry, "the copied layout has no EFI system partition or no root")
	}
	return nil
}

// partitionOf returns the medium partition a definition mirrors.
func (c *installRun) partitionOf(def repart.Definition) repart.Partition {
	for _, p := range c.table.Partitions {
		if fmt.Sprintf("%02d-copy.conf", p.Index) == def.FileName {
			return p
		}
	}
	return repart.Partition{}
}

// partNode is the kernel's node name of partition n of disk: nvme0n1 and
// loop0 get a p, sda does not.
func partNode(disk string, n int) string {
	if disk != "" && disk[len(disk)-1] >= '0' && disk[len(disk)-1] <= '9' {
		return disk + "p" + strconv.Itoa(n)
	}
	return disk + strconv.Itoa(n)
}

func (c *installRun) settle(ctx context.Context) {
	_, _ = c.cmd().Run(ctx, "udevadm", []string{"settle"}, CmdOpts{})
}

// ---- luks ----------------------------------------------------------------

func (c *installRun) enrollLUKS(ctx context.Context) error {
	enr := c.r.enroller()
	out, err := c.runCmd(ctx, CmdOpts{}, "cryptsetup", "luksUUID", c.rootPart)
	if err != nil {
		return c.stepFail(err, ReasonLUKSError, ActionRetry, "reading the LUKS UUID")
	}
	c.luksUUID = strings.TrimSpace(string(out))
	// The key file takes the volume's name, so io.systemd.CryptEnroll finds
	// it from the node gnome-setup names.
	named, ok := c.r.transientKeyPath(c.luksUUID)
	if !ok {
		return c.fail(ReasonLUKSError, ActionRetry, "the new volume has an unexpected LUKS UUID")
	}
	if err := os.Rename(c.tkeyPath, named); err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "naming the install key: %v", err)
	}
	c.tkeyPath = named
	slots, err := enr.ListSlots(ctx, c.rootPart)
	if err != nil {
		return c.stepFail(err, ReasonLUKSError, ActionRetry, "listing keyslots")
	}
	for _, s := range slots {
		if s.Type == crypt.MechPassword {
			c.emptySlot, c.haveEmpty = s.Number, true
			break
		}
	}
	if !c.haveEmpty {
		return c.fail(ReasonLUKSError, ActionRetry, "repart left no keyslot to replace")
	}
	if c.userPass != nil {
		// One call: the empty slot is wiped, then the passphrase lands.
		_, err = enr.Enroll(ctx, crypt.EnrollOpts{
			Node: c.rootPart, Mechanism: crypt.MechPassword,
			NewPassword: c.userPass, Unlock: crypt.Unlock{Secret: c.tkey},
			WipeSlots: []int64{c.emptySlot},
		})
		if err != nil {
			return c.stepFail(err, ReasonLUKSError, ActionRetry, "enrolling the passphrase")
		}
		c.haveEmpty = false
		c.dropTransientKey()
		err = c.enrollRecoveryKey(ctx, c.userPass)
	} else if !c.keepEmpty {
		// TPM only: the recovery key takes the place of the install key.
		err = c.enrollRecoveryKey(ctx, c.tkey, c.emptySlot)
	}
	if err != nil {
		return err
	}
	c.rep.Volume(c.rootPart, Secret(c.recoveryKey))
	if c.keepEmpty {
		c.rep.Warn(StepLUKS, "until a recovery key replaces it, the disk opens only with a key that this live session holds")
	}
	c.rep.Progress(StepLUKS, 100, "")
	return nil
}

// enrollRecoveryKey makes a recovery key and puts it on the disk. wipe names
// the slot of the install key, when that is what unlock opens.
func (c *installRun) enrollRecoveryKey(ctx context.Context, unlock []byte, wipe ...int64) error {
	key, err := crypt.GenerateRecoveryKey()
	if err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "making the recovery key: %v", err)
	}
	res, err := c.r.enroller().Enroll(ctx, crypt.EnrollOpts{
		Node: c.rootPart, Mechanism: crypt.MechRecovery, RecoveryKey: key,
		Unlock: crypt.Unlock{Secret: unlock}, WipeSlots: wipe,
	})
	if err != nil {
		return c.stepFail(err, ReasonLUKSError, ActionRetry, "enrolling the recovery key")
	}
	c.recoveryKey = key
	if len(wipe) > 0 {
		c.haveEmpty = false
		c.dropTransientKey()
	}
	slot := res.Slot
	if slot == nil && len(wipe) > 0 {
		slot = &wipe[0] // no new number: the key took the slot that was wiped
	}
	if slot == nil {
		return c.fail(ReasonLUKSError, ActionRetry, "the recovery key has no keyslot")
	}
	if err := c.r.writeRecoverySlot(c.luksUUID, *slot); err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "storing the slot of the recovery key: %v", err)
	}
	return nil
}

// ---- tpm2_enroll --------------------------------------------------------

// verifyTPM2 checks the token repart sealed. The enrolment itself happens in
// the partition step (Encrypt=key-file+tpm2, TPM2PCRs=7); a missing token
// here means the install would boot asking for a passphrase nobody set.
func (c *installRun) verifyTPM2(ctx context.Context) error {
	slots, err := c.r.enroller().ListSlots(ctx, c.rootPart)
	if err != nil {
		return c.stepFail(err, ReasonLUKSError, ActionRetry, "listing keyslots")
	}
	for _, s := range slots {
		if s.Type == "tpm2" {
			c.tokenTPM2 = true
		}
	}
	if !c.tokenTPM2 {
		return c.fail(ReasonLUKSError, ActionChangeSettings, "the disk was not sealed to the TPM")
	}
	c.rep.Progress(StepTPM2Enroll, 100, "")
	return nil
}

// ---- mount ---------------------------------------------------------------

// unlockRoot opens the new LUKS volume.
func (c *installRun) unlockRoot(ctx context.Context) error {
	var id [4]byte
	_, _ = rand.Read(id[:])
	c.mapper = "fishermand-" + hex.EncodeToString(id[:])
	key := c.userPass
	if key == nil {
		key = c.recoveryKey // TPM only
	}
	if key == nil {
		key = c.tkey // SysInstall Run
	}
	// The open ignores a Cancel: a cryptsetup killed after it made the
	// mapping reports failure, and the cleanup would leave the volume open.
	if _, err := c.runCmd(context.WithoutCancel(ctx), CmdOpts{Stdin: key, Quiet: true},
		"cryptsetup", "open", "--type", "luks2", "--key-file=-", c.rootPart, c.mapper); err != nil {
		return c.stepFail(err, ReasonLUKSError, ActionRetry, "unlocking the root")
	}
	c.mapperOpen = true
	if err := ctx.Err(); err != nil {
		return err
	}
	c.rootDev = "/dev/mapper/" + c.mapper
	c.rep.Progress(StepMount, 20, "")
	return nil
}

func (c *installRun) mountTarget(ctx context.Context) error {
	if err := c.unlockRoot(ctx); err != nil {
		return err
	}

	// New identities, while the filesystems are not mounted.
	devs := []string{c.esp}
	if c.boot != "" {
		devs = append(devs, c.boot)
	}
	devs = append(devs, c.rootDev)
	for _, d := range devs {
		if err := c.newIdentity(ctx, d); err != nil {
			return err
		}
	}
	c.rep.Progress(StepMount, 60, "")

	mnt := filepath.Join(c.work, "mnt")
	for _, m := range []struct{ dev, dir string }{
		{c.rootDev, "root"}, {c.boot, "boot"}, {c.esp, "efi"},
	} {
		if m.dev == "" {
			continue
		}
		dir := filepath.Join(mnt, m.dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return c.fail(ReasonInternal, ActionReportBug, "creating a mount point: %v", err)
		}
		// As with the open: a killed mount can still have mounted.
		if _, err := c.runCmd(context.WithoutCancel(ctx), CmdOpts{}, "mount", m.dev, dir); err != nil {
			return c.stepFail(err, ReasonInternal, ActionRetry, "mounting "+m.dir)
		}
		c.mounts = append(c.mounts, dir)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	c.rep.Progress(StepMount, 100, "")
	return nil
}

func (c *installRun) mnt(name string) string { return filepath.Join(c.work, "mnt", name) }

// newIdentity gives a copied filesystem a fresh UUID (a FAT serial) and
// records old to new, so the postfix rewrite can fix every reference. The
// device must not be mounted.
func (c *installRun) newIdentity(ctx context.Context, dev string) error {
	fsOut, err := c.runCmd(ctx, CmdOpts{}, "blkid", "-p", "-s", "TYPE", "-o", "value", dev)
	if err != nil {
		return c.stepFail(err, ReasonInternal, ActionRetry, "reading the filesystem type")
	}
	fstype := strings.TrimSpace(string(fsOut))
	uuidOut, err := c.runCmd(ctx, CmdOpts{}, "blkid", "-p", "-s", "UUID", "-o", "value", dev)
	if err != nil {
		return c.stepFail(err, ReasonInternal, ActionRetry, "reading the filesystem UUID")
	}
	old := strings.TrimSpace(string(uuidOut))
	if dev == c.rootDev {
		c.rootFS = fstype
	}
	switch fstype {
	case "vfat":
		var b [4]byte
		_, _ = rand.Read(b[:])
		if err := c.r.setFATSerial(dev, binary.LittleEndian.Uint32(b[:])); err != nil {
			return c.fail(ReasonInternal, ActionRetry, "changing the FAT volume ID: %v", err)
		}
	case "ext4":
		// A copy of a mounted filesystem may need a check before tune2fs
		// accepts it; exit status 1 means "errors corrected".
		if _, err := c.runCmd(ctx, CmdOpts{}, "e2fsck", "-fy", dev); err != nil && !exitStatusAtMost(err, 1) {
			return c.stepFail(err, ReasonInternal, ActionRetry, "checking "+fstype)
		}
		if _, err := c.runCmd(ctx, CmdOpts{}, "tune2fs", "-U", "random", dev); err != nil {
			return c.stepFail(err, ReasonInternal, ActionRetry, "changing the UUID")
		}
	case "btrfs":
		// The medium root may be a seed (btrfstune -S): a seed mounts
		// read-only, and the copy must be a normal filesystem.
		// btrfstune exits 1 ("seeding flag is not set") for a filesystem
		// that is no seed, so the flag is read first: the medium of the
		// tunaOS pipeline is not a seed, and each btrfs install stopped in
		// the mount step (tuna-os/tunaOS run 45624212413).
		super, err := c.runCmd(ctx, CmdOpts{}, "btrfs", "inspect-internal", "dump-super", dev)
		if err != nil {
			return c.stepFail(err, ReasonInternal, ActionRetry, "reading the btrfs superblock")
		}
		if strings.Contains(string(super), "SEEDING") {
			if _, err := c.runCmd(ctx, CmdOpts{}, "btrfstune", "-f", "-S", "0", dev); err != nil {
				return c.stepFail(err, ReasonInternal, ActionRetry, "clearing the btrfs seed flag")
			}
		}
		if _, err := c.runCmd(ctx, CmdOpts{}, "btrfstune", "-f", "-u", dev); err != nil {
			return c.stepFail(err, ReasonInternal, ActionRetry, "changing the UUID")
		}
	case "xfs":
		if _, err := c.runCmd(ctx, CmdOpts{}, "xfs_admin", "-U", "generate", dev); err != nil {
			return c.stepFail(err, ReasonInternal, ActionRetry, "changing the UUID")
		}
	default:
		return c.fail(ReasonInternal, ActionReportBug, "unsupported filesystem %q on a copied partition", fstype)
	}
	c.settle(ctx)
	nowOut, err := c.runCmd(ctx, CmdOpts{}, "blkid", "-p", "-s", "UUID", "-o", "value", dev)
	if err != nil {
		return c.stepFail(err, ReasonInternal, ActionRetry, "reading the new UUID")
	}
	now := strings.TrimSpace(string(nowOut))
	if old == "" || now == "" || old == now {
		return c.fail(ReasonInternal, ActionRetry, "the new UUID of a %s partition did not take%s", fstype, c.sectorMismatch(ctx, dev))
	}
	c.uuidMap[old] = now
	if dev == c.rootDev {
		c.rootUUID = now
	}
	return nil
}

// logicalSectorSize is the logical sector size of a block device in bytes.
func (c *installRun) logicalSectorSize(ctx context.Context, dev string) (int, error) {
	out, err := c.runCmd(ctx, CmdOpts{}, "blockdev", "--getss", dev)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || n < 512 || n&(n-1) != 0 {
		return 0, fmt.Errorf("blockdev --getss printed %q, want a power of two of at least 512", strings.TrimSpace(string(out)))
	}
	return n, nil
}

// sectorMismatch names the one cause xfs_admin hides (it prints "read
// failed: Invalid argument" and exits 0): a device whose logical sectors are
// larger than the filesystem's, such as a LUKS volume of 4096-byte sectors
// over a filesystem made with 512. It returns "" when the sizes agree or
// cannot be read.
func (c *installRun) sectorMismatch(ctx context.Context, dev string) string {
	dss, err := c.logicalSectorSize(ctx, dev)
	if err != nil {
		return ""
	}
	out, err := c.runCmd(ctx, CmdOpts{}, "blkid", "-p", "-s", "BLOCK_SIZE", "-o", "value", dev)
	if err != nil {
		return ""
	}
	fss, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || fss >= dss {
		return ""
	}
	return fmt.Sprintf(": %s has %d-byte sectors and the filesystem on it %d-byte sectors, so the tools and the kernel cannot use it", dev, dss, fss)
}

// exitStatusAtMost reports whether err is a command exit status <= n.
func exitStatusAtMost(err error, n int) bool {
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) {
		return ee.ExitCode() >= 0 && ee.ExitCode() <= n
	}
	return false
}

// setFATSerial writes a new volume serial into a FAT boot sector (and its
// FAT32 backup), like Utah's python helper. It opens the block device.
func (r Real) setFATSerial(dev string, serial uint32) error {
	if r.SetFATSerial != nil {
		return r.SetFATSerial(dev, serial)
	}
	f, err := os.OpenFile(dev, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	bs := make([]byte, 512)
	if _, err := f.ReadAt(bs, 0); err != nil {
		return err
	}
	fat32 := string(bs[82:90]) == "FAT32   "
	off := int64(0x27)
	if fat32 {
		off = 0x43
	}
	var sb [4]byte
	binary.LittleEndian.PutUint32(sb[:], serial)
	if _, err := f.WriteAt(sb[:], off); err != nil {
		return err
	}
	if fat32 {
		bytesPerSector := int64(binary.LittleEndian.Uint16(bs[11:13]))
		backup := int64(binary.LittleEndian.Uint16(bs[50:52]))
		if backup != 0 {
			if _, err := f.WriteAt(sb[:], backup*bytesPerSector+off); err != nil {
				return err
			}
		}
	}
	return f.Sync()
}

// ---- install_os -----------------------------------------------------------

// checkCopy verifies what the block copy brought: a deployment, and a
// machine-id that is still pristine (every copy of a baked-in id would
// share it).
func (c *installRun) checkCopy(ctx context.Context) error {
	if err := c.findDeployments(); err != nil {
		return err
	}
	for _, d := range c.deployments {
		if err := postfix.CheckMachineID(d); err != nil {
			return c.fail(ReasonInternal, ActionReportBug, "%v", err)
		}
	}
	c.rep.Progress(StepInstallOS, 50, "")
	if _, err := c.runCmd(ctx, CmdOpts{}, "sync"); err != nil {
		return c.stepFail(err, ReasonInternal, ActionRetry, "syncing the copy")
	}
	c.rep.Progress(StepInstallOS, 100, "")
	return nil
}

func (c *installRun) findDeployments() error {
	deps, err := postfix.FindDeployments(c.mnt("root"))
	if err != nil {
		return c.fail(ReasonInternal, ActionReportBug, "%v", err)
	}
	c.deployments = deps
	return nil
}

// ---- configure ------------------------------------------------------------

func (c *installRun) configure(ctx context.Context) error {
	warns, err := c.r.configureTarget(ctx, c.mnt("root"), c.deployments, c.plan.Target)
	for _, w := range warns {
		c.rep.Warn(StepConfigure, w)
	}
	if err != nil {
		return c.stepFail(err, ReasonInternal, ActionRetry, "configuring the target")
	}
	c.rep.Progress(StepConfigure, 100, "")
	return nil
}

// ---- post_fixups ----------------------------------------------------------

func (c *installRun) postFixups(ctx context.Context) error {
	bootDir := ""
	switch {
	case c.boot != "":
		bootDir = c.mnt("boot")
	case isDir(filepath.Join(c.mnt("root"), "boot", "loader")):
		bootDir = filepath.Join(c.mnt("root"), "boot")
	}
	opts := postfix.Options{
		Target:    postfix.Target{Root: c.mnt("root"), Boot: bootDir, EFI: c.mnt("efi")},
		UUIDMap:   c.uuidMap,
		LUKSUUID:  c.luksUUID,
		RootUUID:  c.rootUUID,
		TPM2:      c.tokenTPM2,
		Grow:      true,
		RootFS:    c.rootFS,
		RootDev:   c.rootDev,
		LiveEntry: postfix.MediumLiveEntry,
		LiveKarg:  postfix.MediumLiveKarg,
		// Disk stays empty: the firmware entry is the bootloader step.
	}
	run := func(ctx context.Context, name string, args ...string) error {
		_, err := c.runCmd(ctx, CmdOpts{}, name, args...)
		return err
	}
	rep, err := postfix.Apply(ctx, opts, run)
	if err != nil {
		return c.stepFail(err, ReasonInternal, ActionRetry, "post-install fixups")
	}
	c.report = rep
	c.rep.Progress(StepPostFixups, 100, "")
	return nil
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// ---- bootloader -----------------------------------------------------------

// imageRoot is the root of the running medium, whose files a copy installs.
func (r Real) imageRoot() string {
	if r.ImageRoot != "" {
		return r.ImageRoot
	}
	return "/"
}

// systemdBootTarget tells whether the copy boots with systemd-boot: no /boot
// partition or directory, and systemd-boot or its entries on the ESP.
func (c *installRun) systemdBootTarget() bool {
	if c.boot != "" || isDir(filepath.Join(c.mnt("root"), "boot", "loader")) {
		return false
	}
	for _, pat := range []string{"EFI/systemd/systemd-boot*.efi", "loader/entries/*.conf"} {
		if m, _ := filepath.Glob(filepath.Join(c.mnt("efi"), pat)); len(m) > 0 {
			return true
		}
	}
	return false
}

func (c *installRun) bootloader(ctx context.Context) error {
	if c.systemdBootTarget() {
		loader, _, err := fsinstall.InstallShimChain(c.mnt("efi"), []string{c.r.imageRoot()})
		if err != nil {
			return c.stepFail(err, ReasonInternal, ActionRetry, "installing the Secure Boot shim")
		}
		if loader != "" {
			c.report.Loader = loader
		}
	}
	switch {
	case c.report.Loader == "":
		c.rep.Progress(StepBootloader, 100, "no shim on the ESP: the loader boots from the removable path")
		return nil
	case c.r.NoFirmwareEntry || !fileExists(c.r.efiVars()):
		c.rep.Progress(StepBootloader, 100, "no firmware boot entry written")
		return nil
	}
	_, err := c.runCmd(ctx, CmdOpts{}, "efibootmgr", "--create", "--disk", c.plan.Disk.Path,
		"--part", strconv.Itoa(c.espPartNo), "--label", bootLabel(append(slices.Clone(c.deployments), filepath.Join("/", c.r.Root))), "--loader", c.report.Loader)
	if err != nil {
		// The disk still boots from the removable path; do not fail a
		// finished install for NVRAM trouble.
		c.rep.Warn(StepBootloader, "the firmware boot entry could not be written: "+err.Error())
	}
	c.rep.Progress(StepBootloader, 100, "")
	return nil
}

// defaultBootLabel names the firmware entry when no deployment says its name.
const defaultBootLabel = "TunaOS"

// bootLabel is the firmware entry label: NAME of the installed image's
// os-release (etc first, then usr/lib, as systemd reads them), so a Bonito
// install boots an entry called "Bonito". The caller puts the running system,
// which the install copies, last: a composefs state directory has no /usr. The image's branding check
// (tunaos-branding-contract boot.efi) fails on any other label.
func bootLabel(deployments []string) string {
	for _, d := range deployments {
		for _, rel := range []string{"etc/os-release", "usr/lib/os-release"} {
			data, err := os.ReadFile(filepath.Join(d, rel))
			if err != nil {
				continue
			}
			if name := osReleaseValue(string(data), "NAME"); name != "" {
				return name
			}
		}
	}
	return defaultBootLabel
}

// osReleaseValue is one key of an os-release file, unquoted; "" when absent.
func osReleaseValue(text, key string) string {
	for _, line := range strings.Split(text, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || k != key {
			continue
		}
		if unq, err := strconv.Unquote(v); err == nil && strings.HasPrefix(v, "\"") {
			v = unq
		} else {
			v = strings.Trim(v, "'")
		}
		// A label is one printable line; efibootmgr takes it as an argument.
		v = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, v)
		return strings.TrimSpace(v)
	}
	return ""
}

// ---- finalize -------------------------------------------------------------

func (c *installRun) finalize(ctx context.Context) error {
	if _, err := c.runCmd(ctx, CmdOpts{}, "sync"); err != nil {
		return c.stepFail(err, ReasonInternal, ActionRetry, "syncing")
	}
	if err := c.closeAll(ctx); err != nil {
		return c.stepFail(err, ReasonInternal, ActionRetry, "unmounting the target")
	}
	c.rep.Progress(StepFinalize, 60, "")
	if err := c.refuseEmptyPassphrase(ctx); err != nil {
		return err
	}
	c.finalized = true
	c.removeWork()
	c.rep.Progress(StepFinalize, 100, "")
	return nil
}

// refuseEmptyPassphrase fails safe: an empty passphrase must never open the
// installed disk. When cryptsetup cannot tell, the install fails with its exit
// status.
func (c *installRun) refuseEmptyPassphrase(ctx context.Context) error {
	opens, err := c.r.opensWith(ctx, c.rootPart, nil)
	if err != nil {
		return c.stepFail(err, ReasonLUKSError, ActionRetry, "testing the installed disk for an empty passphrase")
	}
	if opens {
		return c.fail(ReasonLUKSError, ActionRetry, "the installed disk opens with an empty passphrase")
	}
	return nil
}

// closeAll unmounts in reverse order and closes the LUKS volume.
func (c *installRun) closeAll(ctx context.Context) error {
	var first error
	for i := len(c.mounts) - 1; i >= 0; i-- {
		if _, err := c.runCmd(ctx, CmdOpts{}, "umount", "-R", c.mounts[i]); err != nil && first == nil {
			first = err
		}
	}
	if first == nil {
		c.mounts = nil
	}
	if c.mapperOpen && first == nil {
		if _, err := c.runCmd(ctx, CmdOpts{}, "cryptsetup", "close", c.mapper); err != nil {
			first = err
		} else {
			c.mapperOpen = false
		}
	}
	return first
}

// ---- cleanup ---------------------------------------------------------------

// cleanup unmounts and closes what the failed install opened. It runs on a
// context that outlives a cancel. It reports as the cleanup step and only
// warns on trouble: the original failure is what the caller returns.
func (c *installRun) cleanup(rep Reporter) {
	if c.finalized || (len(c.mounts) == 0 && !c.mapperOpen && c.work == "") {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), cleanupTimeout)
	defer cancel()
	rep.Start(StepCleanup)
	if err := c.closeAll(ctx); err != nil {
		// A busy mount: detach lazily, then close.
		for i := len(c.mounts) - 1; i >= 0; i-- {
			_, _ = c.cmd().Run(ctx, "umount", []string{"-R", "-l", c.mounts[i]}, CmdOpts{})
		}
		c.mounts = nil
		if c.mapperOpen {
			if _, err := c.cmd().Run(ctx, "cryptsetup", []string{"close", c.mapper}, CmdOpts{}); err != nil {
				rep.Warn(StepCleanup, "the LUKS volume "+c.mapper+" is still open: "+err.Error())
			} else {
				c.mapperOpen = false
			}
		}
	}
	if !c.mapperOpen {
		c.removeWork()
	}
	// A volume that moved the running system belongs to the session.
	if c.before != nil && !c.mapperOpen && !c.live {
		if err := c.removeAdded(ctx); err != nil {
			rep.Warn(StepCleanup, "the new partitions are still on "+c.plan.Disk.Path+": "+err.Error())
		}
	}
	// A failed install leaves nothing to unlock later.
	c.dropTransientKey()
	_ = c.r.forgetRecoverySlot(c.luksUUID)
	rep.Progress(StepCleanup, 100, "")
	rep.Done(StepCleanup)
}

// dropTransientKey forgets the transient key: its slot is gone, or the
// install failed.
func (c *installRun) dropTransientKey() {
	if c.tkeyPath != "" {
		_ = os.Remove(c.tkeyPath)
		_ = os.Remove(filepath.Dir(c.tkeyPath)) // only when empty
		c.tkeyPath = ""
	}
	c.tkey = nil
}
