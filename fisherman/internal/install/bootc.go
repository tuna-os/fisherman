package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/tuna-os/fisherman/internal/mediainput"
	"github.com/tuna-os/fisherman/internal/progress"
	"github.com/tuna-os/fisherman/internal/recipe"
	"github.com/tuna-os/fisherman/internal/runner"
)

// CommandFn constructs owned host subprocesses from an argv that has already
// been through runner.HostArgs. The default is runner.WrappedCommand, which
// applies the halt gate so a subprocess started here cannot outlive
// runner.Halt — these are the podman, bootc and skopeo invocations a cancel
// most needs to stop. Argv-only controls replace it and retain a private
// PATH guard as a second safety boundary, so removing the test seam cannot
// invoke host installers.
var CommandFn = runner.WrappedCommand

// selinuxBypassCSrc is a minimal LD_PRELOAD shim that silently succeeds
// for security.selinux xattr writes. It is compiled at runtime and injected
// into the bootc container when installing a cross-distro image (e.g.
// AlmaLinux) on a host running a different SELinux policy (e.g. Fedora).
//
// Without the shim, two failures occur:
//  1. bootc's imgstorage calls lsetfilecon(), which calls lsetxattr() with
//     "security.selinux" labels from the image. The host kernel rejects
//     unknown types (EINVAL) because they don't exist in the loaded policy.
//  2. libostree writes raw "security.selinux" xattrs from the OCI layer
//     metadata via fsetxattr(). Same EINVAL from the kernel.
//
// The shim intercepts both syscalls and returns 0, so the install proceeds
// without SELinux labels. Since the target system has selinux=disabled, the
// missing labels are harmless.
const selinuxBypassCSrc = `
#define _GNU_SOURCE
#include <dlfcn.h>
#include <sys/xattr.h>
#include <string.h>

int lsetxattr(const char *path, const char *name, const void *value, size_t size, int flags) {
	if (name && strcmp(name, "security.selinux") == 0) return 0;
	static int (*real)(const char*,const char*,const void*,size_t,int);
	if (!real) real = dlsym(RTLD_NEXT, "lsetxattr");
	return real(path, name, value, size, flags);
}

int fsetxattr(int fd, const char *name, const void *value, size_t size, int flags) {
	if (name && strcmp(name, "security.selinux") == 0) return 0;
	static int (*real)(int,const char*,const void*,size_t,int);
	if (!real) real = dlsym(RTLD_NEXT, "fsetxattr");
	return real(fd, name, value, size, flags);
}
`

// BuildSelinuxBypassShim compiles selinuxBypassCSrc into a shared library and
// returns its path together with a cleanup func that removes it.
// Returns an error if cc is not available or compilation fails.
//
// The shim is built inside a fresh private directory rather than at fixed
// /tmp paths, because both the source and the object file are handled by a
// process running as root and the object file is then LD_PRELOADed into the
// privileged bootc container. With constant, world-writable paths an
// unprivileged local user could pre-create /tmp/fisherman-selinux-bypass.so
// and have root preload it, or symlink /tmp/fisherman-selinux-bypass.c at an
// arbitrary file and have root truncate it. os.MkdirTemp creates the
// directory 0700 with O_EXCL semantics, so neither file can be pre-planted or
// swapped by anyone but root.
func BuildSelinuxBypassShim() (string, func(), error) {
	dir, err := os.MkdirTemp("", "fisherman-selinux-bypass-")
	if err != nil {
		return "", nil, fmt.Errorf("creating shim directory: %w", err)
	}
	cleanup := func() { os.RemoveAll(dir) }

	srcPath := filepath.Join(dir, "bypass.c")
	soPath := filepath.Join(dir, "bypass.so")

	if err := os.WriteFile(srcPath, []byte(selinuxBypassCSrc), 0644); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("writing shim source: %w", err)
	}
	defer os.Remove(srcPath)

	cmd := Exec.Command("cc", "-shared", "-fPIC", "-O2", "-nostartfiles", "-ldl",
		"-o", soPath, srcPath)
	var out bytes.Buffer
	cmd.SetStdout(&out)
	cmd.SetStderr(&out)
	if err := cmd.Run(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("compiling SELinux bypass shim: %w\n%s", err, out.Bytes())
	}
	if err := os.Chmod(soPath, 0755); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("chmod shim: %w", err)
	}
	return soPath, cleanup, nil
}

// Options configures a bootc installation.
type Options struct {
	// SourceImgref is the OCI image to run bootc from (e.g. "quay.io/tuna-os/yellowfin:gnome-hwe").
	// When empty, fisherman is assumed to already be running inside the container image
	// (live-ISO mode) and bootc is called directly.
	// When set, bootc is invoked via `podman run --privileged <image> bootc install to-filesystem`
	// per the bootc requirement that install must run FROM the container image.
	SourceImgref string
	// TargetImgref is the update-tracking reference written into the installed system
	// for day-2 updates (--target-imgref). If empty, defaults to SourceImgref.
	TargetImgref string
	// SelinuxDisabled passes --disable-selinux when true.
	SelinuxDisabled bool
	// SelinuxShimPath is the SELinux label workaround that
	// PrepareSelinuxWorkaround built before the disk was touched. Empty
	// when the install needs none, or the caller did not prepare it.
	SelinuxShimPath string
	// UnifiedStorage is retained in the schema for forwards compatibility but
	// is NOT emitted as a flag, and a recipe that sets it true is refused
	// before any disk step (recipe.CheckUnifiedStorage), so it is never true
	// here in an install. --experimental-unified-storage requires bootc
	// to run on bare metal; fisherman always runs bootc inside `podman run
	// --privileged`, where bootc builds its internal storage using
	// overlay@/run/bootc/storage+/proc/self/fd/3. The fd is not inherited by
	// the copy subprocess bootc spawns, so the reference never resolves and
	// the install fails. Standard containers-storage (via the /var/lib/containers
	// bind-mount) is used instead. See: https://bootc.dev/bootc/experimental-unified-storage.html
	UnifiedStorage bool
	// ComposeFsBackend passes --composefs-backend when true.
	// Required for images using the composefs-native deployment backend (e.g. ghcr.io/bootcrew/*).
	ComposeFsBackend bool
	// GenericImage passes --generic-image, which skips bootc's bootupd presence
	// check (and host-specific EFI NVRAM writes). Set for ostree images that
	// ship no bootupd (non-Fedora/EL bootc images, e.g. Arch/Debian) — bootc
	// otherwise fails "bootupd is required for ostree-based installs". Safe
	// because wootc supplies its own signed ESP bootloader for Phase 2.
	GenericImage bool
	// Bootloader selects the bootloader passed to bootc via --bootloader.
	// Empty or "grub2" uses the default (grub2). "systemd" passes --bootloader systemd.
	Bootloader string
	// Target is the path to the mounted root filesystem on the host.
	Target string
	// ScratchDir is the host-side directory used for temporary I/O during
	// installation (OCI exports, layer blobs, etc.). It is bind-mounted at
	// /var/tmp by the caller. Defaults to "/var/fisherman-tmp" when empty.
	ScratchDir string
	// NeedsPull is the result of a pre-flight CheckImage call. When false,
	// the image pull is skipped (image already in containers-storage).
	NeedsPull bool
	// LayerCount is the number of image layers from CheckImage, used to
	// show "layer N/total" progress. 0 means unknown.
	LayerCount int
	// AdditionalImageStores is a list of host paths to expose to the bootc
	// container as containers/storage additionalimagestores. Used for
	// offline image stores (e.g. squashfs on a live ISO). When the caller has
	// already set CONTAINERS_STORAGE_CONF, that takes priority and this list
	// is ignored.
	AdditionalImageStores []string
	// ComposeFsOCIPath is the container-side path passed to bootc as
	// --source-imgref oci:<path>. Set by bootcViaContainer to the bind-mount
	// destination inside the container (e.g. /run/fisherman/oci-cache).
	// When empty, BuildBootcArgs falls back to the host-side OCI cache
	// (scratchDir/oci-cache), which is correct for bootcDirect (no container).
	ComposeFsOCIPath string
	// KernelArguments adds explicit --karg flags to bootc install to-filesystem.
	// Used to persist rootflags (e.g. Btrfs compression).
	KernelArguments []string

	// RunInSourceContainer makes BootcInstall run bootc from the source
	// image's own container (bootcViaContainer) even when the source is in
	// local containers-storage and the host has bootc. The source reuse copy
	// (#384) needs it: bootc's SourceInfo::from_imageref (v1.17.1,
	// crates/lib/src/install.rs) runs `ostree --repo=/ostree/repo rev-parse
	// --single` whenever /ostree/repo exists, which fails with "Multiple
	// commit objects found" on a booted ostree host, whose repo holds every
	// deployment. Inside the image's container /ostree/repo is the image's
	// own, with one commit, and bootc takes the source from the container.
	RunInSourceContainer bool

	// SourceRoot is the execution root the caller established for
	// SourceImgref before the disk was touched (`fisherman probe`'s
	// capabilities.execution_root, SourceExecutionRoot). The host's bootc
	// installs a local containers-storage source directly only when it is
	// established: bootc reads the install configuration and the backend
	// from the root it runs in, not from --source-imgref (#363).
	SourceRoot SourceRoot

	// directLocalSource is set by BootcInstall when a local
	// containers-storage: SourceImgref is installed with the host's bootc
	// instead of inside a podman container (see useDirectForLocalSource).
	// BuildBootcArgs then passes SourceImgref as --source-imgref.
	directLocalSource bool
	// ShimSourceDir, when set, receives the source image's Secure Boot shim
	// files after an install that ran in the image's container (#617). A
	// direct install runs from the root that already holds them.
	ShimSourceDir string
}

// scratchDir returns the host-side scratch directory from opts, falling back
// to the default "/var/fisherman-tmp" when unset.
func (o Options) scratchDir() string {
	if o.ScratchDir != "" {
		return o.ScratchDir
	}
	return "/var/fisherman-tmp"
}

// containerOCICachePath is the container-side path where the OCI cache is
// bind-mounted when running bootc via a podman container. Using /run/fisherman
// avoids any interaction with /var/tmp (which may be a tmpfs in some container
// runtime configurations) and keeps the OCI cache mount at a dedicated path.
const containerOCICachePath = "/run/fisherman/oci-cache"

// BuildBootcArgs builds the argument slice for `bootc install to-filesystem`.
// resolvedTargetImgref is the --target-imgref value (empty to omit the flag).
// installTarget is the final positional argument (e.g. "/target" in container mode,
// or opts.Target in direct mode).
func BuildBootcArgs(opts Options, resolvedTargetImgref, installTarget string) []string {
	args := []string{"install", "to-filesystem"}
	if resolvedTargetImgref != "" {
		args = append(args, "--target-imgref", resolvedTargetImgref)
	}
	if opts.SelinuxDisabled {
		args = append(args, "--disable-selinux")
	}
	// UnifiedStorage is intentionally not emitted — see Options.UnifiedStorage comment.
	if opts.ComposeFsBackend {
		args = append(args, "--composefs-backend")
	}
	if opts.GenericImage {
		args = append(args, "--generic-image")
	}
	// --source-imgref is required for composefs (raw OCI blobs), for
	// non-composefs OCI-redirect installs, and for direct mode where bootc
	// is not running inside a podman container.
	ociPath := opts.ComposeFsOCIPath
	if ociPath == "" {
		ociPath = opts.scratchDir() + "/oci-cache"
	}
	if IsOCISource(opts.SourceImgref) {
		// A verified read-only OCI layout (offline media) passes straight
		// through to bootc, for both ostree and composefs installs.
		args = append(args, "--source-imgref", opts.SourceImgref)
	} else if opts.ComposeFsBackend || opts.ComposeFsOCIPath != "" {
		args = append(args, "--source-imgref", "oci:"+ociPath)
	} else if opts.directLocalSource {
		// Direct mode from an explicit local source, which may differ from
		// the target (an NVIDIA image on the ISO, tracking the base image).
		args = append(args, "--source-imgref", containersStorageSource(opts.SourceImgref))
	} else if resolvedTargetImgref != "" && opts.SourceImgref == "" {
		// Direct mode: bootc runs natively (not in a container) and needs
		// an explicit --source-imgref.  Use containers-storage transport
		// to read the image from local storage (embedded in the live ISO
		// at /usr/lib/containers/storage).  No network pull needed.
		args = append(args, "--source-imgref", "containers-storage:"+bareImageRef(resolvedTargetImgref))
	}
	if opts.Bootloader != "" && opts.Bootloader != "grub2" {
		args = append(args, "--bootloader", opts.Bootloader)
	}
	for _, karg := range opts.KernelArguments {
		if karg != "" {
			args = append(args, "--karg="+karg)
		}
	}
	args = append(args, "--skip-finalize")
	args = append(args, installTarget)
	return args
}

// selinuxActive reports whether the host kernel has the SELinux security module
// loaded and active. The presence of /sys/fs/selinux/enforce is the standard
// indicator used by libselinux's is_selinux_enabled().
func selinuxActive() bool {
	_, err := os.Stat("/sys/fs/selinux/enforce")
	return err == nil
}

// NeedsContainerStorageMount reports whether the podman run invocation for a
// bootc install should bind-mount /var/lib/containers into the container.
// Required for all standard installs so bootc can find the source image layers.
// Skipped only for composefs, which uses an OCI layout exported to /var/tmp.
func NeedsContainerStorageMount(opts Options) bool {
	return !opts.ComposeFsBackend
}

// writeAdditionalStoresConf writes a containers/storage config that lists
// every path in stores under additionalimagestores. The file is created under
// scratchDir/fisherman-conf/ (not at scratchDir root, where it would be mixed
// in with the OCI cache). scratchDir is bind-mounted as /var/tmp inside the
// bootc container, so the container-side path is /var/tmp/fisherman-conf/<name>.
//
// Returns the host-side path (for cleanup) and the container-side path
// (for the CONTAINERS_STORAGE_CONF env var).
func writeAdditionalStoresConf(scratchDir string, stores []string) (hostPath, containerPath string, err error) {
	confDir := filepath.Join(scratchDir, "fisherman-conf")
	if err := os.MkdirAll(confDir, 0o755); err != nil {
		return "", "", err
	}
	quoted := make([]string, len(stores))
	for i, s := range stores {
		// Escape backslashes and double-quotes to prevent TOML injection.
		escaped := strings.ReplaceAll(s, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		escaped = strings.ReplaceAll(escaped, "\n", "")
		quoted[i] = `"` + escaped + `"`
	}
	conf := "[storage]\ndriver = \"overlay\"\n\n[storage.options]\nadditionalimagestores = [" +
		strings.Join(quoted, ", ") + "]\n"
	f, err := os.CreateTemp(confDir, "storage-*.conf")
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	if _, err := f.WriteString(conf); err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	contPath := "/var/tmp/fisherman-conf/" + filepath.Base(f.Name())
	return f.Name(), contPath, nil
}

// appendImageStoreArgs adds the podman flags needed to make additional OCI
// image stores visible inside the bootc container:
//
//   - Each host path in opts.AdditionalImageStores is bind-mounted read-only
//     at the same path inside the container so paths in storage.conf resolve.
//   - A fisherman-generated storage.conf listing those paths under
//     additionalimagestores is written into scratch and passed via
//     CONTAINERS_STORAGE_CONF.
//
// If the caller has already set CONTAINERS_STORAGE_CONF in the environment,
// it takes priority: the file is bind-mounted into scratch and the env var is
// forwarded unchanged. This is the explicit escape hatch for callers who want
// full control over storage.conf.
//
// Returns the new args slice and a cleanup function that removes any
// temporary file created. The cleanup function is always non-nil and safe to
// defer immediately.
// LiveMediaImageStore is the SuperISO offline image store. When it is
// mounted on the host, every install exposes it to bootc, and `fisherman
// probe` lists it among the offline stores. See mediainput.LiveMediaImageStore.
const LiveMediaImageStore = mediainput.LiveMediaImageStore

func appendImageStoreArgs(podmanArgs []string, scratch string, opts Options) ([]string, func()) {
	noop := func() {}
	stores := append([]string{}, opts.AdditionalImageStores...)
	// Backward-compatible live-media default: if the SuperISO store is mounted
	// on the host, expose it even when the recipe didn't explicitly pass
	// AdditionalImageStores. This keeps caller-supplied storage.conf files that
	// reference /var/lib/superiso-store working.
	if _, err := os.Stat(LiveMediaImageStore); err == nil {
		found := false
		for _, s := range stores {
			if s == LiveMediaImageStore {
				found = true
				break
			}
		}
		if !found {
			stores = append(stores, LiveMediaImageStore)
		}
	}
	// Bind-mount each additional store read-only at its host path so any
	// storage.conf entries (caller-supplied or auto-generated) resolve.
	for _, store := range stores {
		podmanArgs = append(podmanArgs, "-v", store+":"+store+":ro")
	}

	// Caller-supplied CONTAINERS_STORAGE_CONF always wins.
	if sc := os.Getenv("CONTAINERS_STORAGE_CONF"); sc != "" {
		podmanArgs = append(podmanArgs,
			"-v", sc+":/etc/containers/storage.conf:ro",
			"-e", "CONTAINERS_STORAGE_CONF=/etc/containers/storage.conf")
		return podmanArgs, noop
	}

	// No caller env override: auto-generate a storage.conf when the recipe
	// declared at least one additional store.
	if len(stores) == 0 {
		return podmanArgs, noop
	}
	hostConf, _, err := writeAdditionalStoresConf(scratch, stores)
	if err != nil {
		progress.Info(fmt.Sprintf("warning: writing additional-stores storage.conf: %v", err))
		return podmanArgs, noop
	}
	podmanArgs = append(podmanArgs,
		"-v", hostConf+":/etc/containers/storage.conf:ro",
		"-e", "CONTAINERS_STORAGE_CONF=/etc/containers/storage.conf")
	cleanup := func() { os.Remove(hostConf) }
	return podmanArgs, cleanup
}

// BootcInstall installs a bootc image to a pre-mounted filesystem.
//
// If opts.SourceImgref is set, bootc is run inside the source container via
// `podman run --privileged`, as required by the bootc documentation.
// If opts.SourceImgref is empty (live-ISO mode), bootc is called directly —
// bootc auto-detects the running container image as the install source.
func BootcInstall(opts Options) error {
	if opts.ShimSourceDir != "" {
		// Never leave an earlier install's copy to be read.
		if err := os.RemoveAll(opts.ShimSourceDir); err != nil {
			return fmt.Errorf("%w: %v", ErrShimSource, err)
		}
	}
	if runsInSourceContainer(opts) {
		return bootcViaContainer(opts)
	}
	opts.directLocalSource = opts.SourceImgref != ""
	return bootcDirect(opts)
}

// runsInSourceContainer reports whether BootcInstall runs bootc inside the
// source image's container (bootcViaContainer) for opts.
func runsInSourceContainer(opts Options) bool {
	return opts.SourceImgref != "" && (opts.RunInSourceContainer || !useDirectForLocalSource(opts))
}

// HostSelinuxActive reports whether the host kernel has SELinux active
// (selinuxActive); tests replace it.
var HostSelinuxActive = selinuxActive

// ErrSelinuxWorkaroundUnavailable: the install needs the SELinux xattr
// workaround (SelinuxWorkaroundRequired) and it cannot be built.
var ErrSelinuxWorkaroundUnavailable = errors.New("the SELinux label workaround this install needs cannot be prepared")

// SelinuxWorkaroundRequired reports whether an install with opts needs the
// LD_PRELOAD shim of selinuxBypassCSrc: the target disables SELinux
// (selinuxDisabled), the host kernel has SELinux active, and bootc runs in
// the source image's container, where the host's policy rejects the
// image's label types. Every other install needs no compiler. The order of
// the checks keeps an unaffected install from running anything: the
// container decision may run `bootc --version` on the host.
func SelinuxWorkaroundRequired(opts Options) bool {
	return opts.SelinuxDisabled && HostSelinuxActive() && runsInSourceContainer(opts)
}

// PrepareSelinuxWorkaround builds the shim when opts needs it
// (SelinuxWorkaroundRequired), before any disk is touched. It returns the
// shim's path and the private directory that holds it, which the caller
// removes when the install ends; both are empty when the install needs no
// workaround. A shim that cannot be built is ErrSelinuxWorkaroundUnavailable,
// with the compiler's reason and what to do.
func PrepareSelinuxWorkaround(opts Options) (shimPath, dir string, err error) {
	if !SelinuxWorkaroundRequired(opts) {
		return "", "", nil
	}
	path, _, err := BuildSelinuxBypassShim()
	if err != nil {
		return "", "", fmt.Errorf("%w: the recipe disables SELinux on the target (selinuxDisabled) and this host enforces an SELinux policy, "+
			"so bootc needs a small preload library that drops the image's security.selinux labels, and it cannot be built: %v; "+
			"install a C compiler (cc) and the C library headers on the host, or install from a host without SELinux active", ErrSelinuxWorkaroundUnavailable, err)
	}
	return path, filepath.Dir(path), nil
}

// hostHasBootcFn reports whether bootc runs on the host (a live ISO of a bootc
// image). A package var so tests do not depend on the machine running them.
var hostHasBootcFn = func() bool {
	name, args := runner.HostArgs("bootc", []string{"--version"})
	return CommandFn(name, args...).Run() == nil
}

// SourceRoot is the install's view of the probe's execution root
// (internal/probe ExecutionRoot; this package cannot import probe).
type SourceRoot struct {
	// Established: the host's root is the source's root (the host booted
	// the source's digest, or the recipe installs the live root).
	Established bool
	// Reason is the probe's execution-root reason code ("digest_match",
	// "digest_mismatch", "host_not_bootc", ...); "" when nothing was
	// established.
	Reason string
	// Backend is the backend the host booted: "ostree", "composefs" or "".
	Backend string
}

// useDirectForLocalSource decides whether a non-composefs install from an
// image already in local containers-storage runs the host's bootc directly.
//
// The container path cannot do this job on a live ISO. It redirects podman
// storage to the target disk, exports the image to an OCI layout, and
// `podman run`s bootc from it; on an 8 GiB machine that podman was OOM-killed
// with 6.5 GB of anonymous memory during `bootc install to-filesystem`
// (Utah live ISO, 2026-09-24). The direct path reads the same image straight
// from the live store -- the shape Utah's install e2e has always used, and
// passes in 8 GiB. The installer GUI, though, always sends the live-ISO
// local_imgref as the source, so it took the container path every time.
//
// The host's bootc is not the source's bootc, though, unless the host
// booted the source: bootc reads the install configuration, the backend and
// the bound images from the root it runs in, even with --source-imgref
// (bootc v1.17.1 bootc-installation.7). So the direct path also needs an
// established source execution root (opts.SourceRoot): a host that booted
// another image, or whose identity is unknown, takes the container path,
// which runs the source's own bootc with storage on the target disk.
//
// Composefs keeps the container path: it needs the exported OCI layout either
// way, and Dakota's installs pass through it.
func useDirectForLocalSource(opts Options) bool {
	direct, _ := localSourceDecision(opts)
	return direct
}

// localSourceDecision is useDirectForLocalSource with the reason, for the
// progress line. why is "" when the decision does not apply to opts.
func localSourceDecision(opts Options) (direct bool, why string) {
	if opts.ComposeFsBackend || !strings.HasPrefix(opts.SourceImgref, "containers-storage:") {
		return false, ""
	}
	root := opts.SourceRoot
	switch {
	case !hostHasBootcFn():
		return false, "the host has no bootc"
	case !root.Established:
		reason := root.Reason
		if reason == "" {
			reason = "not established"
		}
		return false, "the host's root is not established as the source's execution root (" + reason + ")"
	case root.Backend == "composefs":
		// The direct path is qualified on OSTree-backed live hosts only.
		return false, "the host booted the source with the composefs backend and the recipe installs the ostree backend"
	}
	return true, "the host booted the source image (" + root.Reason + ")"
}

// LocalSourceContextLine is the progress line that says which bootc
// installs a local containers-storage source, and why. It is "" when the
// choice does not arise: no local containers-storage source, composefs, or
// a source reuse copy (RunInSourceContainer), which reports its own.
func LocalSourceContextLine(opts Options) string {
	if opts.RunInSourceContainer {
		return ""
	}
	direct, why := localSourceDecision(opts)
	switch {
	case why == "":
		return ""
	case direct:
		return "bootc: " + why + "; installing with the host's bootc straight from local containers-storage"
	}
	return "bootc: " + why + "; installing with the source image's own bootc in a podman container"
}

// NeedsSourceRoot reports whether opts asks the local-source question, so a
// caller establishes opts.SourceRoot only when the answer is used.
func NeedsSourceRoot(opts Options) bool {
	return !opts.RunInSourceContainer && !opts.ComposeFsBackend &&
		strings.HasPrefix(opts.SourceImgref, "containers-storage:")
}

func exportComposefsOCIIfNeeded(opts Options, sourceImgref string) error {
	// A verified OCI layout source is already on disk; exporting it again
	// would only cost time and scratch space.
	if IsOCISource(sourceImgref) {
		return nil
	}
	// Composefs always requires OCI layout for raw blobs.
	// Non-composefs only needs it in container mode with overlay redirect.
	// In direct mode (bootcDirect) for non-composefs, bootc reads from
	// containers-storage on the host — no OCI export needed.
	if !opts.ComposeFsBackend && (opts.SourceImgref == "" || opts.directLocalSource) {
		// A direct install from local storage reads the store itself; an OCI
		// copy of a multi-gigabyte image would only cost time and disk.
		return nil
	}
	if sourceImgref == "" {
		return fmt.Errorf("OCI layout export requires a source image reference")
	}

	ociDir := filepath.Join(opts.scratchDir(), "oci-cache")
	if err := SkopeoExportOCIFn(sourceImgref, ociDir, opts.scratchDir()); err != nil {
		return fmt.Errorf("exporting image to OCI layout: %w", err)
	}
	return nil
}

// bootcViaContainer runs bootc from inside the source container image.
// This is the required approach when not already running inside the image.
func bootcViaContainer(opts Options) error {
	ociSource := IsOCISource(opts.SourceImgref)
	localSource := ociSource || strings.HasPrefix(opts.SourceImgref, "containers-storage:")
	if localSource && opts.NeedsPull {
		return fmt.Errorf("required local source is absent; refusing registry fallback")
	}
	targetImgref := opts.TargetImgref
	if targetImgref == "" {
		targetImgref = opts.SourceImgref
	}
	// Strip transport prefixes (containers-storage:, docker://, etc.) from
	// the target-imgref so the installed system tracks a clean registry URL
	// for day-2 bootc updates.
	targetImgref = bareImageRef(targetImgref)

	scratch := opts.scratchDir()

	// Keep OCI imports and constrained live stores on the target disk rather
	// than unpacking the bootc image into the RAM-backed live overlay. Prefer
	// overlay when supported; an OCI source still needs disk-backed VFS when
	// overlay is unavailable.
	var nonComposefsRoot, nonComposefsRunRoot, nonComposefsDriver string
	if !opts.ComposeFsBackend && (ociSource || storageSpaceConstrainedFn()) {
		driver, reason := selectStorageDriverFn(scratch)
		if driver == "overlay" || ociSource {
			progress.Substep(fmt.Sprintf("Redirecting podman storage to target disk with %s driver (%s)", driver, reason))
			nonComposefsRoot = filepath.Join(scratch, "containers-root")
			// Keep graphroot and runroot together.  Skopeo's containers-storage
			// transport needs both paths to address the exact store into which the
			// preceding podman pull wrote the image.
			nonComposefsRunRoot = filepath.Join(scratch, "containers-runroot")
			nonComposefsDriver = driver
			if err := os.RemoveAll(nonComposefsRoot); err != nil && !os.IsNotExist(err) {
				progress.Substep(fmt.Sprintf("Warning: could not clear previous podman database: %v", err))
			}
			if err := os.RemoveAll(nonComposefsRunRoot); err != nil && !os.IsNotExist(err) {
				progress.Substep(fmt.Sprintf("Warning: could not clear previous podman runroot: %v", err))
			}
			// Only registry sources need a pull. OCI layouts are imported by
			// podman below; containers-storage sources are exported instead.
			if !localSource {
				opts.NeedsPull = true
			}
		} else {
			progress.Substep(fmt.Sprintf("Target-disk overlay unavailable (%s); using host VFS storage", reason))
		}
	}

	// Whether we use OCI layout (instead of containers-storage) for the image
	// source.  Composefs always uses it; non-composefs uses it when redirecting
	// to target disk so we can skip the containers-storage bind mount.
	useOciLayout := opts.ComposeFsBackend || nonComposefsRoot != ""

	if opts.NeedsPull {
		if err := pullImage(opts.SourceImgref, opts.LayerCount, nonComposefsRoot, nonComposefsRunRoot, nonComposefsDriver); err != nil {
			return fmt.Errorf("pulling image: %w", err)
		}
	} else {
		progress.Substep("Image already up to date, skipping pull")
	}

	// Export image to OCI layout when needed.  Composefs requires raw OCI
	// blobs; non-composefs OCI-redirect uses it so we can skip the
	// containers-storage bind mount (the major source of podman memory
	// pressure).
	if useOciLayout && !ociSource {
		exportRef := opts.SourceImgref
		if nonComposefsRoot != "" && opts.NeedsPull && !localSource {
			// The image was pulled into the redirected root; qualify the
			// containers-storage reference so skopeo reads that store instead
			// of the default /var/lib/containers (where the image is absent —
			// the unqualified ref made skopeo copy fail with exit status 2).
			//
			// Only when it was pulled there. An offline containers-storage:
			// source is never pulled (see above), so it lives in the live
			// system's store -- typically an additional image store on the
			// ISO -- and the redirected root is empty. Qualifying it anyway
			// broke every offline non-composefs install from a live ISO:
			//   reference "[overlay@.../containers-root+...]ghcr.io/
			//   projectbluefin/utah:testing" does not resolve to an image ID
			exportRef = fmt.Sprintf("containers-storage:[%s@%s+%s]%s",
				nonComposefsDriver, nonComposefsRoot, nonComposefsRunRoot, bareImageRef(opts.SourceImgref))
		}
		if err := exportComposefsOCIIfNeeded(opts, exportRef); err != nil {
			return err
		}
	}

	containerOpts := opts
	if useOciLayout && !ociSource {
		containerOpts.ComposeFsOCIPath = containerOCICachePath
	}
	bootcArgs := BuildBootcArgs(containerOpts, targetImgref, "/target")

	// Build the podman run invocation.
	var podmanArgs []string
	podmanImageRef := bareImageRef(opts.SourceImgref)
	if ociSource {
		// Run bootc from the verified on-disk layout itself: podman reads an
		// OCI layout directly, so no export or registry pull is needed.
		podmanImageRef = opts.SourceImgref
	}

	if useOciLayout {
		if !ociSource {
			ociCacheHost := filepath.Join(scratch, "oci-cache")
			podmanImageRef = "oci:" + ociCacheHost
		}

		var containersRoot, storageDriver string
		if opts.ComposeFsBackend {
			containersRoot = filepath.Join(scratch, "containers-root")
			storageDriver, _ = selectStorageDriverFn(scratch)
		} else {
			containersRoot = nonComposefsRoot
			storageDriver = nonComposefsDriver
		}

		// Clear any previous podman database to avoid driver-mismatch errors;
		// the early RemoveAll when nonComposefsRoot is set handles this for
		// the non-composefs path, so only do it for composefs here.
		if opts.ComposeFsBackend {
			if err := os.RemoveAll(containersRoot); err != nil && !os.IsNotExist(err) {
				progress.Substep(fmt.Sprintf("Warning: could not clear previous podman database: %v", err))
			}
		}

		progress.Substep(fmt.Sprintf("Using %s storage driver with OCI layout", storageDriver))
		podmanArgs = append(podmanArgs,
			"--root", containersRoot,
			"--storage-driver", storageDriver,
		)
		if !opts.ComposeFsBackend {
			podmanArgs = append(podmanArgs, "--runroot", nonComposefsRunRoot)
		}
	}

	// The store to run the source image from, for a second run of it.
	storeArgs := slices.Clone(podmanArgs)

	podmanArgs = append(podmanArgs,
		"run", "--rm",
		"--privileged",
		"--pid=host",
		// The install container needs no network of its own (the image comes
		// from a bind mount); host networking also avoids requiring netavark's
		// nft/nftables stack, which minimal environments (initramfs) lack.
		"--network", "host",
		"--security-opt", "label=disable",
		"-v", "/dev:/dev",
		"-v", "/sys:/sys",
	)

	if _, err := os.Stat("/sys/firmware/efi/efivars"); err == nil {
		podmanArgs = append(podmanArgs, "-v", "/sys/firmware/efi/efivars:/sys/firmware/efi/efivars")
	}

	if ociSource {
		// Straight-through OCI layout: bootc inside the container reads the
		// same host path, so bind-mount the layout read-only at its own
		// location. /var/tmp stays disk-backed scratch, never /run.
		ociLayoutHost := strings.TrimPrefix(opts.SourceImgref, "oci:")
		if !opts.ComposeFsBackend {
			podmanArgs = append(podmanArgs, "-v", scratch+":/var/tmp:z")
		} else {
			podmanArgs = append(podmanArgs, "--tmpfs", "/var/tmp")
		}
		podmanArgs = append(podmanArgs,
			"-v", ociLayoutHost+":"+ociLayoutHost+":ro")
	} else if useOciLayout {
		ociCacheHost := filepath.Join(scratch, "oci-cache")
		// Non-composefs (ostree) installs: bootc needs disk-backed /var/tmp
		// for deployment scratch.  tmpfs would consume VM RAM and OOM-kill.
		// Composefs uses tmpfs because the OCI cache is at a dedicated mount.
		if !opts.ComposeFsBackend {
			podmanArgs = append(podmanArgs, "-v", scratch+":/var/tmp:z")
		} else {
			podmanArgs = append(podmanArgs, "--tmpfs", "/var/tmp")
		}
		podmanArgs = append(podmanArgs,
			"-v", ociCacheHost+":"+containerOCICachePath+":ro")
	} else {
		podmanArgs = append(podmanArgs, "-v", scratch+":/var/tmp:z")
	}

	podmanArgs = append(podmanArgs,
		"--mount", fmt.Sprintf("type=bind,src=%s,dst=/target,bind-propagation=rslave", opts.Target),
	)

	if NeedsContainerStorageMount(opts) && !useOciLayout && !ociSource {
		podmanArgs = append(podmanArgs, "-v", "/var/lib/containers:/var/lib/containers")
		var cleanupConf func()
		podmanArgs, cleanupConf = appendImageStoreArgs(podmanArgs, scratch, opts)
		defer cleanupConf()
	}

	// When the target system has SELinux disabled and the host has SELinux
	// active, the host's loaded policy may not recognise the image's label
	// types (e.g. AlmaLinux label types on a Fedora host). Inject an
	// LD_PRELOAD shim that silently drops security.selinux xattr writes,
	// preventing EINVAL from the kernel during both bootc's imgstorage
	// setup (lsetfilecon/lsetxattr) and libostree's layer deployment
	// (fsetxattr). Since the target has selinux=disabled, missing per-file
	// labels are harmless.
	//
	// The install prepares the shim before the disk is touched
	// (PrepareSelinuxWorkaround) and passes it in SelinuxShimPath. A caller
	// that did not gets it built here; a shim that cannot be built ends the
	// install, since bootc would fail on the first label the host rejects.
	if opts.SelinuxDisabled && HostSelinuxActive() {
		shimPath := opts.SelinuxShimPath
		if shimPath == "" {
			built, shimCleanup, shimErr := BuildSelinuxBypassShim()
			if shimErr != nil {
				return fmt.Errorf("%w: %v", ErrSelinuxWorkaroundUnavailable, shimErr)
			}
			defer shimCleanup()
			shimPath = built
		}
		podmanArgs = append(podmanArgs,
			"-v", shimPath+":/fisherman-selinux-bypass.so:z",
			"-e", "LD_PRELOAD=/fisherman-selinux-bypass.so",
		)
	}

	podmanArgs = append(podmanArgs, podmanImageRef)
	podmanArgs = append(podmanArgs, "bootc")
	podmanArgs = append(podmanArgs, bootcArgs...)

	run := func(args []string) error {
		var tmpEnv []string
		cmdName, cmdArgs := "podman", args
		if useOciLayout {
			// Podman imports OCI blobs before the container's scratch bind
			// exists. containers/image can use /var/tmp regardless of TMPDIR.
			var restoreVarTmp func()
			cmdName, cmdArgs, restoreVarTmp = scopeVarTmp(scratch, cmdName, cmdArgs)
			defer restoreVarTmp()
			tmpEnv = []string{"TMPDIR=" + scratch}
		}
		name, args := runner.HostArgsWithEnv(cmdName, cmdArgs, tmpEnv)
		fmt.Fprintf(os.Stdout, "+ %s %s\n", name, strings.Join(args, " "))

		cmd := CommandFn(name, args...)
		if len(tmpEnv) != 0 {
			cmd.Env = append(os.Environ(), tmpEnv...)
		}
		return runWithSubsteps(cmd)
	}
	if err := run(podmanArgs); err != nil {
		return fmt.Errorf("bootc install to-filesystem (via container): %w", err)
	}
	if opts.ShimSourceDir == "" {
		return nil
	}
	if err := os.MkdirAll(opts.ShimSourceDir, 0o755); err != nil {
		return fmt.Errorf("%w: %v", ErrShimSource, err)
	}
	if err := run(append(storeArgs,
		"run", "--rm", "--network", "none", "--security-opt", "label=disable",
		"-v", opts.ShimSourceDir+":/fisherman-shim",
		"--entrypoint", "/bin/sh", podmanImageRef,
		"-c", shimSourceScript, "sh", "", "/fisherman-shim")); err != nil {
		return fmt.Errorf("%w: %w", ErrShimSource, err)
	}
	return nil
}

// bootcDirect calls bootc install to-filesystem directly.
// Only valid when fisherman is already running inside the bootc container image
// (i.e. on the live ISO), where bootc auto-detects the source image.
func bootcDirect(opts Options) error {
	// In live-ISO mode bootc still needs the raw OCI layout for composefs
	// installs, but there is no podman-run wrapper path that would export it for
	// us. Use the target ref (falling back to SourceImgref if present) to export
	// the embedded image into the scratch-backed OCI cache before bootc runs.
	sourceImgref := opts.TargetImgref
	if sourceImgref == "" {
		sourceImgref = opts.SourceImgref
	}
	if err := exportComposefsOCIIfNeeded(opts, sourceImgref); err != nil {
		return err
	}

	bargs := BuildBootcArgs(opts, opts.TargetImgref, opts.Target)

	// bootc stages every layer blob it copies out of the OCI cache under
	// /var/tmp before it lands in the target's image storage. On a live ISO
	// /var/tmp is the RAM-backed dracut overlay, so a multi-gigabyte image
	// dies with ENOSPC part way through "Copying blob" even though the OCI
	// cache itself already sits on the target disk (#211). Give bootc the
	// same scratch-backed /var/tmp the export uses.
	scratch := opts.scratchDir()
	cmdName, cmdArgs, restoreVarTmp := scopeVarTmp(scratch, "bootc", bargs)
	defer restoreVarTmp()
	tmpEnv := "TMPDIR=" + scratch

	name, args := runner.HostArgsWithEnv(cmdName, cmdArgs, []string{tmpEnv})
	fmt.Fprintf(os.Stdout, "+ %s %s\n", name, strings.Join(args, " "))
	fmt.Fprintf(os.Stdout, "# %s\n", tmpEnv)

	cmd := CommandFn(name, args...)
	cmd.Env = append(os.Environ(), tmpEnv)
	if err := runWithSubsteps(cmd); err != nil {
		return fmt.Errorf("bootc install to-filesystem: %w", err)
	}
	return nil
}

// overrideVarTmp bind-mounts a directory under tmpdir over /var/tmp and
// returns the function that undoes it.
//
// Root cause: containers/image's TypeBigFiles path calls store.TmpDir(),
// which returns /var/tmp (containers/storage hardcoded default) regardless of
// the TMPDIR env var. On live ISOs /var/tmp is on the dracut overlayfs
// (~1.4 GiB) — too small for 5-6 GiB layer blobs. podman, skopeo and bootc
// all hit this when they copy image layers.
//
// The bind mount makes that hardcoded path disk-backed. When the mount cannot
// be made the returned function is a no-op and a warning is printed; the
// caller proceeds and ENOSPC stays possible, which is what happened before.
func overrideVarTmp(tmpdir string) func() {
	varTmpOverride := filepath.Join(tmpdir, "var-tmp-override")
	if err := os.MkdirAll(varTmpOverride, 0o1777); err != nil {
		fmt.Fprintf(os.Stdout, "# warning: cannot create %s (%v) — /var/tmp left as is\n", varTmpOverride, err)
		return func() {}
	}
	mntName, mntArgs := runner.HostArgs("mount", []string{"--bind", varTmpOverride, "/var/tmp"})
	if CommandFn(mntName, mntArgs...).Run() != nil {
		fmt.Fprintf(os.Stdout, "# warning: /var/tmp bind-mount failed — ENOSPC likely on overlay tmpfs\n")
		return func() {}
	}
	fmt.Fprintf(os.Stdout, "# /var/tmp bind-mounted → %s for blob staging\n", varTmpOverride)
	return func() {
		umName, umArgs := runner.HostArgs("umount", []string{"/var/tmp"})
		if err := CommandFn(umName, umArgs...).Run(); err != nil {
			// A busy restore leaves the live /var/tmp on the target
			// filesystem, which then blocks remount-ro and luksClose.
			// Detach lazily so the host mount goes away regardless.
			fmt.Fprintf(os.Stdout, "# warning: umount /var/tmp failed (%v); retrying lazily\n", err)
			lzName, lzArgs := runner.HostArgs("umount", []string{"-l", "/var/tmp"})
			if err := CommandFn(lzName, lzArgs...).Run(); err != nil {
				fmt.Fprintf(os.Stdout, "# warning: umount -l /var/tmp failed (%v); /var/tmp may still be on the target\n", err)
			}
		}
	}
}

// scopeVarTmp returns the argv that runs name with /var/tmp redirected to a
// directory under tmpdir, together with the function that undoes the redirect.
//
// Preferred form: the command runs under `unshare --mount --propagation
// private` and bind-mounts the directory over /var/tmp inside that private
// namespace. No other process or service on the host (a D-Bus-activated
// PrivateTmp=yes unit, say) ever sees a target-backed /var/tmp, so nothing
// outside the command can pin the target filesystem and block remount-ro or
// luksClose (#505). Leaving the namespace undoes the mount, so the returned
// restore is a no-op.
//
// When a private mount namespace cannot be made it falls back to overrideVarTmp's host-wide bind.
func scopeVarTmp(tmpdir, name string, args []string) (string, []string, func()) {
	// Probe the real thing: unshare may be missing, or the mount namespace
	// refused (unprivileged container, seccomp).
	pName, pArgs := runner.HostArgs("unshare", []string{"--mount", "--propagation", "private", "true"})
	if CommandFn(pName, pArgs...).Run() != nil {
		return name, args, overrideVarTmp(tmpdir)
	}
	dir := filepath.Join(tmpdir, "var-tmp-override")
	if err := os.MkdirAll(dir, 0o1777); err != nil {
		fmt.Fprintf(os.Stdout, "# warning: cannot create %s (%v) — /var/tmp left as is\n", dir, err)
		return name, args, func() {}
	}
	fmt.Fprintf(os.Stdout, "# /var/tmp → %s in a private mount namespace for blob staging\n", dir)
	wrapped := append([]string{
		"--mount", "--propagation", "private",
		"sh", "-c", `mount --bind "$1" /var/tmp || exit 125; shift; exec "$@"`,
		"fisherman-var-tmp", dir, name,
	}, args...)
	return "unshare", wrapped, func() {}
}

// BootcToDisk installs a bootc image directly to a block device using
// `bootc install to-disk --via-loopback`. Unlike BootcInstall (to-filesystem),
// this handles partitioning, formatting, OS deployment, and bootloader
// installation entirely inside the container. --via-loopback auto-enables
// --generic-image which skips EFI NVRAM writes and the bootupd presence check,
// required for images like Project Bluefin/Dakota that don't ship bootupd.
//
// diskDevice may be:
//   - A loop device (/dev/loopN): the backing file is found, the loop device
//     is detached, --via-loopback is passed to bootc, then the loop device is
//     re-attached with partscan on return.
//   - A raw image file (any path not starting with /dev/): --via-loopback is
//     passed directly; after install the file is loop-attached and the
//     assigned loop device is returned as effectiveDisk.
//   - A real block device (/dev/sda, /dev/nvme…): installed directly. Note
//     that images without bootupd (e.g. Dakota) will fail until
//     bootc adds first-class systemd-boot support without requiring bootupd.
//
// effectiveDisk is the block device to use for post-install mounts (may differ
// from diskDevice when a raw file is auto-loop-attached after install).
func BootcToDisk(opts Options, diskDevice, filesystem string) (effectiveDisk string, err error) {
	if opts.SourceImgref != "" {
		return bootcToDiskViaContainer(opts, diskDevice, filesystem)
	}
	eff, err := bootcToDiskDirect(opts, diskDevice, filesystem)
	return eff, err
}

func bootcToDiskViaContainer(opts Options, diskDevice, filesystem string) (effectiveDisk string, err error) {
	targetImgref := opts.TargetImgref
	if targetImgref == "" {
		targetImgref = opts.SourceImgref
	}

	if opts.NeedsPull {
		if err := pullImage(opts.SourceImgref, opts.LayerCount, "", "", ""); err != nil {
			return "", fmt.Errorf("pulling image: %w", err)
		}
	} else {
		progress.Substep("Image already up to date, skipping pull")
	}

	bootcArgs := []string{"install", "to-disk"}
	if targetImgref != "" {
		bootcArgs = append(bootcArgs, "--target-imgref", targetImgref)
	}
	if filesystem != "" {
		bootcArgs = append(bootcArgs, "--filesystem", filesystem)
	}
	if opts.ComposeFsBackend {
		bootcArgs = append(bootcArgs, "--composefs-backend")
	}
	bootcArgs = append(bootcArgs, "--bootloader", "systemd", "--wipe")

	isFile := !strings.HasPrefix(diskDevice, "/dev/")
	isLoop := !isFile && strings.HasPrefix(filepath.Base(diskDevice), "loop")

	scratch := opts.scratchDir()

	podmanArgs := []string{
		"run", "--rm",
		"--privileged",
		"--pid=host",
		// Same rationale as bootcViaContainer: no container network needed,
		// and host networking avoids netavark's nft dependency.
		"--network", "host",
		"--security-opt", "label=disable",
		"-v", "/dev:/dev",
		"-v", "/sys:/sys",
	}

	// Bind-mount EFI variable store for efibootmgr (same rationale as bootcViaContainer).
	if _, err := os.Stat("/sys/firmware/efi/efivars"); err == nil {
		podmanArgs = append(podmanArgs, "-v", "/sys/firmware/efi/efivars:/sys/firmware/efi/efivars")
	}

	if opts.ComposeFsBackend {
		podmanArgs = append(podmanArgs, "--tmpfs", "/var/tmp")
	} else {
		podmanArgs = append(podmanArgs, "-v", scratch+":/var/tmp:z")
	}

	if opts.ComposeFsBackend {
		// composefs-backend requires raw OCI blobs (compressed layer tarballs)
		// that podman pull does not preserve in containers-storage. Export the
		// image to an OCI directory layout via skopeo so the blobs exist on disk,
		// then bind-mount the cache at containerOCICachePath and pass
		// --source-imgref oci:<containerOCICachePath> to bootc.
		ociDir := filepath.Join(scratch, "oci-cache")
		if err := SkopeoExportOCIFn(opts.SourceImgref, ociDir, scratch); err != nil {
			return "", fmt.Errorf("exporting image to OCI layout: %w", err)
		}
		podmanArgs = append(podmanArgs, "-v", ociDir+":"+containerOCICachePath+":ro")
		bootcArgs = append(bootcArgs, "--source-imgref", "oci:"+containerOCICachePath)
		bootcArgs = append(bootcArgs, diskDevice)
		effectiveDisk = diskDevice
	} else {
		// Standard (grub2/ostree) path: bind containers-storage into the container
		// so bootc can read its image layers directly.
		podmanArgs = append(podmanArgs, "-v", "/var/lib/containers:/var/lib/containers")

		// Additional image stores (same rationale as bootcViaContainer).
		var cleanupConf func()
		podmanArgs, cleanupConf = appendImageStoreArgs(podmanArgs, scratch, opts)
		defer cleanupConf()

		// --via-loopback is required for loop devices (BLKRRPART ioctl fails on
		// loop devices so partition nodes never appear inside the container).
		// For regular block devices on the non-composefs path, install directly.
		switch {
		case isFile:
			bootcArgs = append(bootcArgs, "--via-loopback", diskDevice)
		case isLoop:
			backingFile, ferr := loopBackingFile(diskDevice)
			if ferr != nil {
				return "", fmt.Errorf("querying loop backing file: %w", ferr)
			}
			if ferr := loopDetach(diskDevice); ferr != nil {
				return "", fmt.Errorf("detaching loop device: %w", ferr)
			}
			defer func() {
				if rerr := loopReattach(diskDevice, backingFile); rerr != nil {
					fmt.Fprintf(os.Stderr, "warning: re-attaching loop device: %v\n", rerr)
				}
			}()
			bootcArgs = append(bootcArgs, "--via-loopback", backingFile)
			effectiveDisk = diskDevice
		default:
			bootcArgs = append(bootcArgs, diskDevice)
			effectiveDisk = diskDevice
		}

		// For file-based installs, bind-mount the file's directory so the
		// container can access the path passed to --via-loopback.
		if isFile {
			dir := filepath.Dir(diskDevice)
			podmanArgs = append(podmanArgs, "-v", dir+":"+dir)
		}
	}

	podmanArgs = append(podmanArgs, opts.SourceImgref, "bootc")
	podmanArgs = append(podmanArgs, bootcArgs...)

	name, args := runner.HostArgs("podman", podmanArgs)
	fmt.Fprintf(os.Stdout, "+ %s %s\n", name, strings.Join(args, " "))
	cmd := CommandFn(name, args...)
	if err := runWithSubsteps(cmd); err != nil {
		return "", fmt.Errorf("bootc install to-disk (via container): %w", err)
	}

	// For raw file targets, loop-attach the now-installed image so the caller
	// can find and mount partitions.
	if isFile && !opts.ComposeFsBackend {
		loopDev, lerr := loopAttachFile(diskDevice)
		if lerr != nil {
			return "", fmt.Errorf("loop-attaching installed image file: %w", lerr)
		}
		effectiveDisk = loopDev
	}
	return effectiveDisk, nil
}

// DefaultSkopeoExportOCI is the default implementation of SkopeoExportOCIFn.
var DefaultSkopeoExportOCI SkopeoExportFunc = skopeoExportOCI

// SkopeoExportFunc exports an image from containers-storage to an OCI layout
// under destDir, using tmpdir as TMPDIR for skopeo (so multi-gigabyte
// intermediate files land on disk-backed scratch instead of a tmpfs/overlay
// on live ISOs).
type SkopeoExportFunc func(image, destDir, tmpdir string) error

// SkopeoExportOCIFn is the function used by bootcToDiskViaContainer to export
// a composefs image to an OCI layout. Replace in tests to avoid disk I/O.
var SkopeoExportOCIFn SkopeoExportFunc = skopeoExportOCI

// storageSpaceConstrainedFn decides whether to redirect podman storage to
// the target disk (and thus export the image to an OCI layout) for
// non-composefs installs. A package var so tests can force the redirect
// path deterministically instead of depending on the runner's
// /var/lib/containers free space.
var storageSpaceConstrainedFn = defaultStorageSpaceConstrained

// selectStorageDriverFn is the storage-driver decision, a package var so
// tests can force "overlay" (which triggers the OCI-redirect export path)
// without depending on a real podman overlay probe.
var selectStorageDriverFn = selectStorageDriver

// bareImageRef strips any OCI transport prefix from image, returning the bare
// registry reference. This handles both "scheme://ref" (e.g. "docker://") and
// "scheme:ref" (e.g. "containers-storage:") styles. Live-ISO recipes may carry
// a "containers-storage:" prefix on the Image field; the functions below must
// not double-prepend it.
func bareImageRef(image string) string {
	if idx := strings.Index(image, "://"); idx >= 0 {
		return image[idx+3:]
	}
	if idx := strings.Index(image, ":"); idx > 0 {
		if transport := image[:idx]; !strings.ContainsAny(transport, "/.") {
			return image[idx+1:]
		}
	}
	return image
}

// injectStorageTmpDir returns a copy of the containers/storage TOML config
// string with the tmpdir field in the [storage] section set to newLine
// (e.g. `tmpdir = "/scratch"`). If the field already exists it is replaced;
// otherwise it is inserted after the last key=value line in [storage].
// InjectStorageTmpDir is exported for testing. Use injectStorageTmpDir
// (the var below) for all internal call sites.
func InjectStorageTmpDir(conf, newLine string) string {
	return injectStorageTmpDir(conf, newLine)
}

func injectStorageTmpDir(conf, newLine string) string {
	lines := strings.Split(conf, "\n")
	inStorage := false
	replaced := false
	insertAfter := -1

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			if trimmed == "[storage]" {
				inStorage = true
				insertAfter = i
			} else if inStorage {
				inStorage = false // another section started
			}
		} else if inStorage {
			// Replace an existing tmpdir = "…" line.
			if strings.HasPrefix(strings.ToLower(trimmed), "tmpdir") &&
				strings.Contains(trimmed, "=") {
				lines[i] = newLine
				replaced = true
			} else if trimmed != "" {
				insertAfter = i // track last non-blank line in section
			}
		}
	}

	if !replaced && insertAfter >= 0 {
		// Insert after the last key=value line in [storage].
		result := make([]string, 0, len(lines)+1)
		for i, line := range lines {
			result = append(result, line)
			if i == insertAfter {
				result = append(result, newLine)
			}
		}
		return strings.Join(result, "\n")
	}
	return strings.Join(lines, "\n")
}

// skopeoExportOCI exports an image from containers-storage to an OCI directory
// layout. The composefs-backend requires raw OCI blobs (compressed layer
// tarballs) that podman pull does not preserve; skopeo reconstructs them from
// the tar-split.gz metadata stored alongside the overlay diffs.
func skopeoExportOCI(image, destDir, tmpdir string) error {
	progress.Substep("Exporting image to OCI layout for composefs install")
	// Remove stale export if present.
	if err := os.RemoveAll(destDir); err != nil {
		return fmt.Errorf("removing old OCI cache: %w", err)
	}

	// tmpdir must be disk-backed for multi-gigabyte intermediate files.
	if tmpdir == "" {
		tmpdir = "/var/fisherman-tmp"
	}
	if err := os.MkdirAll(tmpdir, 0o1777); err != nil {
		tmpdir = "/tmp"
	}

	// Redirect /var/tmp to the disk-backed scratch dir before the export
	// (see overrideVarTmp for why TMPDIR alone is not enough).
	skopeoArgs := []string{
		"copy",
		containersStorageSource(image),
		"oci:" + destDir,
	}
	cmdName, cmdArgs, restoreVarTmp := scopeVarTmp(tmpdir, "skopeo", skopeoArgs)
	defer restoreVarTmp()
	name, args := runner.HostArgs(cmdName, cmdArgs)
	fmt.Fprintf(os.Stdout, "+ %s %s\n", name, strings.Join(args, " "))
	fmt.Fprintf(os.Stdout, "# TMPDIR=%s\n", tmpdir)
	cmd := CommandFn(name, args...)
	if err := runWithSubsteps(cmd); err != nil {
		return fmt.Errorf("skopeo copy: %w", err)
	}
	progress.Substep("OCI export complete")
	return nil
}

// containersStorageSource preserves a fully-qualified containers-storage
// reference.  In particular, [driver@graphroot+runroot] identifies a
// redirected Podman store; stripping it makes skopeo look in the default
// store, where a preceding `podman --root ... pull` image does not exist.
func containersStorageSource(image string) string {
	if strings.HasPrefix(image, "containers-storage:") {
		return image
	}
	return "containers-storage:" + bareImageRef(image)
}

// loopBackingFile returns the backing file path for a loop device.
func loopBackingFile(loopDev string) (string, error) {
	out, err := Exec.Command("losetup", "--noheadings", "-O", "BACK-FILE", loopDev).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// loopDetach detaches a loop device.
func loopDetach(loopDev string) error {
	return Exec.Command("losetup", "-d", loopDev).Run()
}

// loopReattach attaches backingFile to loopDev with --partscan so partition
// nodes are visible on the host.
func loopReattach(loopDev, backingFile string) error {
	return Exec.Command("losetup", "-P", loopDev, backingFile).Run()
}

// loopAttachFile attaches file to a free loop device with partscan and returns
// the assigned device path (e.g. /dev/loop2).
func loopAttachFile(file string) (string, error) {
	out, err := Exec.Command("losetup", "--find", "--partscan", "--show", file).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func bootcToDiskDirect(opts Options, diskDevice, filesystem string) (string, error) {
	bootcArgs := []string{"install", "to-disk"}
	if opts.TargetImgref != "" {
		bootcArgs = append(bootcArgs, "--target-imgref", opts.TargetImgref)
	}
	if filesystem != "" {
		bootcArgs = append(bootcArgs, "--filesystem", filesystem)
	}
	if opts.ComposeFsBackend {
		bootcArgs = append(bootcArgs, "--composefs-backend")
	}
	bootcArgs = append(bootcArgs,
		"--bootloader", "systemd",
		"--via-loopback",
		"--wipe",
		diskDevice,
	)

	name, args := runner.HostArgs("bootc", bootcArgs)
	fmt.Fprintf(os.Stdout, "+ %s %s\n", name, strings.Join(args, " "))
	cmd := CommandFn(name, args...)
	if err := runWithSubsteps(cmd); err != nil {
		return "", fmt.Errorf("bootc install to-disk: %w", err)
	}
	return diskDevice, nil
}

// Using podman (rather than skopeo copy) ensures the image lands in the same
// storage location and format that bootc will read from inside its container,
// avoiding "file does not exist" blob errors when CONFIG_OVERLAY_FS_REDIRECT_DIR
// is set on the host kernel.
// layerCount is the expected number of layers from CheckImage, used for progress.
//
// Retries: a registry pull is the single most network-fragile step of an
// install, and it runs on end-user machines with end-user connectivity
// (and, in E2E, on hosts where sibling runs contend for bandwidth — run
// 20260723T0953 died on one transient "exit status 125"). Podman resumes
// already-copied layers on retry, so the cost of another attempt is small.
func pullImage(image string, layerCount int, root, runRoot, storageDriver string) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if err = pullImageOnce(image, layerCount, root, runRoot, storageDriver); err == nil {
			return nil
		}
		if attempt < 3 {
			wait := time.Duration(attempt*15) * time.Second
			progress.Substep(fmt.Sprintf("Pull failed (attempt %d/3): %v — retrying in %s", attempt, err, wait))
			time.Sleep(wait)
		}
	}
	return &PullError{Image: image, Err: err}
}

// PullError is a failed image pull, after its retries. It says which
// operation failed, not why: the reason is in Err.
type PullError struct {
	Image string
	Err   error
}

func (e *PullError) Error() string { return e.Err.Error() }
func (e *PullError) Unwrap() error { return e.Err }

func pullImageOnce(image string, layerCount int, root, runRoot, storageDriver string) error {
	progress.Substep("Pulling container image")
	if layerCount > 0 {
		progress.Substep(fmt.Sprintf("Pulling image: %d layers to download", layerCount))
	}

	podmanArgs := []string{}
	if root != "" {
		podmanArgs = append(podmanArgs, "--root", root)
	}
	if runRoot != "" {
		podmanArgs = append(podmanArgs, "--runroot", runRoot)
	}
	if storageDriver != "" {
		podmanArgs = append(podmanArgs, "--storage-driver", storageDriver)
	}
	podmanArgs = append(podmanArgs, "pull", image)
	name, args := runner.HostArgs("podman", podmanArgs)
	fmt.Fprintf(os.Stdout, "+ %s %s\n", name, strings.Join(args, " "))
	cmd := CommandFn(name, args...)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if runner.Halted() {
		pw.Close()
		return runner.ErrHalted
	}
	if err := cmd.Start(); err != nil {
		pw.Close()
		return err
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		layersDone := 0
		forEachLine(pr, func(line string, continued bool) {
			fmt.Fprintln(os.Stdout, line)
			lower := strings.ToLower(line)

			// podman pull emits "Copying blob sha256:..." lines when not on a TTY.
			if !continued && strings.HasPrefix(lower, "copying blob sha256:") {
				layersDone++
				if layerCount > 0 {
					progress.Substep(fmt.Sprintf("Pulling image: layer %d/%d", layersDone, layerCount))
				} else {
					progress.Substep(fmt.Sprintf("Pulling image: layer %d", layersDone))
				}
			} else if strings.Contains(lower, "copying config") {
				progress.Substep("Pulling image: copying config")
			} else if strings.Contains(lower, "writing manifest") {
				progress.Substep("Pulling image: writing manifest")
			}
		})
	}()

	err := cmd.Wait()
	pw.Close()
	<-done

	if err != nil {
		return fmt.Errorf("podman pull %s: %w", image, err)
	}
	progress.Substep("Image pulled successfully")
	return nil
}

// ImageCheck holds the result of a pre-flight image inspection.
type ImageCheck struct {
	NeedsPull  bool // true if the image is absent or stale in containers-storage
	LayerCount int  // number of layers in the remote image; 0 if unknown
	Offline    bool // true if the registry was unreachable but a local copy was found
	// Source is what the inspection resolved the source to. It is the
	// install source only: the installed system follows targetImgref,
	// which this does not change.
	Source ImageSource
	// Err is set when the source must not be installed: it is known to be
	// unavailable, or it is not a bootc image for this host. The install
	// refuses it before any disk step.
	Err *SourceError
}

// ImageSource is the identity of an install source as the pre-flight saw
// it. A tag can move after the check, and a pull can still fail after it:
// the check refuses what is known to fail, it does not reserve the image.
type ImageSource struct {
	// Ref is the reference that was inspected.
	Ref string
	// ManifestDigest is the digest of the manifest Ref names: an image
	// index for a multi-platform image, else the image manifest.
	ManifestDigest string
	// PlatformDigest is the image manifest for this host's platform. It
	// equals ManifestDigest for a single-platform image, and is empty when
	// it could not be read.
	PlatformDigest string
	// Platform is the os/architecture of the image's configuration.
	Platform string
	// Cached is true when the install uses the copy in local
	// containers-storage.
	Cached bool
}

// SourceError is why an install source is refused before the disk is
// touched. Code is one of the recipe.CodeImage* install-only codes
// (docs/VALIDATE.md).
type SourceError struct {
	Code    string
	Message string
	// Cause is the inspection error, when there is one.
	Cause error
}

func (e *SourceError) Error() string { return e.Message }
func (e *SourceError) Unwrap() error { return e.Cause }

// HostArchitecture is the OCI architecture of this host; tests replace it.
// Go's GOARCH names are the OCI ones for every platform bootc supports.
var HostArchitecture = func() string { return runtime.GOARCH }

// InspectRetryWaits are the pauses between attempts of a remote inspection
// that failed for a reason that can pass (the network, a registry error
// 5xx). Tests set it to zero waits. All attempts end before the disk is
// touched.
var InspectRetryWaits = []time.Duration{2 * time.Second, 5 * time.Second}

// inspectSleep is time.Sleep; tests replace it.
var inspectSleep = time.Sleep

// DefaultSkopeoInspect runs `skopeo inspect <args>` and returns stdout.
func DefaultSkopeoInspect(args ...string) ([]byte, error) {
	fullArgs := append([]string{"inspect"}, args...)
	fmt.Fprintf(os.Stdout, "+ skopeo %s\n", strings.Join(fullArgs, " "))
	return Exec.Command("skopeo", fullArgs...).Output()
}

// SkopeoInspectFn is the function used by CheckImage to call skopeo inspect.
// Replace in tests to avoid network calls.
var SkopeoInspectFn = DefaultSkopeoInspect

func validSHA256Digest(digest string) bool {
	return mediainput.ValidSHA256Digest(digest)
}

// imageInfo is the part of `skopeo inspect` output the pre-flight reads.
type imageInfo struct {
	Digest       string            `json:"Digest"`
	Layers       []string          `json:"Layers"`
	Labels       map[string]string `json:"Labels"`
	Architecture string            `json:"Architecture"`
	Os           string            `json:"Os"`
}

func (m imageInfo) platform() string {
	if m.Os == "" && m.Architecture == "" {
		return ""
	}
	return m.Os + "/" + m.Architecture
}

// IsBootcImage reports whether labels mark a bootc image: containers.bootc=1,
// or the older ostree.bootable label. bootc itself refuses an image with
// neither (https://bootc.dev/bootc/bootc-images.html).
func IsBootcImage(labels map[string]string) bool {
	if labels["containers.bootc"] == "1" {
		return true
	}
	switch labels["ostree.bootable"] {
	case "1", "true":
		return true
	}
	return false
}

// checkImageInfo refuses an image that is for another platform or is not a
// bootc image. where says which copy was read ("the registry", "local
// containers-storage").
func checkImageInfo(ref, where string, m imageInfo) *SourceError {
	arch := HostArchitecture()
	if (m.Os != "" && m.Os != "linux") || (m.Architecture != "" && m.Architecture != arch) {
		return &SourceError{Code: recipe.CodeImagePlatformMismatch, Message: fmt.Sprintf(
			"image %s in %s is for %s; this host is linux/%s: choose the image built for this architecture", ref, where, m.platform(), arch)}
	}
	if !IsBootcImage(m.Labels) {
		return &SourceError{Code: recipe.CodeImageNotBootc, Message: fmt.Sprintf(
			"image %s in %s is not a bootc image: it has neither the containers.bootc=1 nor the ostree.bootable label, and bootc installs only bootc images", ref, where)}
	}
	return nil
}

// inspectDetail is the reason of a failed inspection: skopeo's last stderr
// line, or the error. It is bounded, and holds no credentials: skopeo does
// not print them.
func inspectDetail(err error) string {
	text := err.Error()
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(bytes.TrimSpace(exit.Stderr)) > 0 {
		lines := strings.Split(strings.TrimSpace(string(exit.Stderr)), "\n")
		text = strings.TrimSpace(lines[len(lines)-1])
	}
	const limit = 300
	if len(text) > limit {
		text = text[:limit] + "…"
	}
	return text
}

// classifyInspectError maps a failed remote inspection to a code. It reads
// only what registries and the network stack say in fixed words: the OCI
// distribution error codes (MANIFEST_UNKNOWN, NAME_UNKNOWN, UNAUTHORIZED,
// DENIED), HTTP 401/403/429/5xx, and the Go network errors. Anything else
// is image_inspect_failed. transient is true for a failure another attempt
// can get past.
func classifyInspectError(err error) (code string, transient bool) {
	text := strings.ToLower(err.Error())
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		text += " " + strings.ToLower(string(exit.Stderr))
	}
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(text, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("no image found in manifest list for architecture", "no image found in image index for architecture"):
		return recipe.CodeImagePlatformMismatch, false
	case has("manifest unknown", "name unknown", "manifest_unknown", "name_unknown"):
		return recipe.CodeImageNotFound, false
	case has("unauthorized", "authentication required", "denied", "401 (unauthorized)", "403 (forbidden)"):
		return recipe.CodeImageSourceUnauthorized, false
	case has("no such host", "connection refused", "network is unreachable", "i/o timeout", "tls handshake timeout",
		"temporary failure in name resolution", "connection reset", "dial tcp", "pinging container registry",
		"too many requests", "429", "500 internal server error", "502 bad gateway", "503 service unavailable",
		"504 gateway timeout", "bad gateway", "service unavailable"):
		return recipe.CodeImageSourceUnreachable, true
	}
	return recipe.CodeImageInspectFailed, false
}

// inspectRemote asks the registry for the image's manifest and
// configuration, with bounded retries for a transient failure.
func inspectRemote(ref string, attempts int) ([]byte, error) {
	var out []byte
	var err error
	for i := 0; ; i++ {
		out, err = SkopeoInspectFn("--no-tags", "docker://"+ref)
		if err == nil {
			return out, nil
		}
		if _, transient := classifyInspectError(err); !transient || i+1 >= attempts || i >= len(InspectRetryWaits) {
			return nil, err
		}
		progress.Info(fmt.Sprintf("Image check: %s (attempt %d of %d); trying again", inspectDetail(err), i+1, attempts))
		inspectSleep(InspectRetryWaits[i])
	}
}

// remoteSourceError is the refusal of an image the registry did not give,
// with no copy in local containers-storage.
func remoteSourceError(ref string, err error) *SourceError {
	code, _ := classifyInspectError(err)
	detail := inspectDetail(err)
	var msg string
	switch code {
	case recipe.CodeImageNotFound:
		msg = fmt.Sprintf("image %s is not in its registry (%s): check the name and the tag", ref, detail)
	case recipe.CodeImageSourceUnauthorized:
		msg = fmt.Sprintf("the registry refused access to %s (%s): log in on the host (podman login) or check the name; a registry also answers so for an image that does not exist", ref, detail)
	case recipe.CodeImagePlatformMismatch:
		msg = fmt.Sprintf("image %s has no build for this host, linux/%s (%s): choose the image built for this architecture", ref, HostArchitecture(), detail)
	case recipe.CodeImageSourceUnreachable:
		msg = fmt.Sprintf("the registry of %s cannot be reached (%s), and the image is not in local containers-storage: connect to the network, or pull the image on the host first", ref, detail)
	default:
		msg = fmt.Sprintf("cannot inspect image %s (%s), and it is not in local containers-storage", ref, detail)
	}
	return &SourceError{Code: code, Message: msg, Cause: err}
}

// rawIndex is the part of a raw manifest platformDigest reads: an image
// index lists manifests, an image manifest lists none.
type rawIndex struct {
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform struct {
			Architecture string `json:"architecture"`
			OS           string `json:"os"`
		} `json:"platform"`
	} `json:"manifests"`
}

// rawManifest reads the raw manifest ref names with inspect (`skopeo
// inspect <args>`); ok is false when it cannot be read or parsed.
func rawManifest(inspect func(args ...string) ([]byte, error), ref string) (m rawIndex, ok bool) {
	raw, err := inspect("--raw", "docker://"+ref)
	return m, err == nil && json.Unmarshal(raw, &m) == nil
}

// platformDigest returns the image manifest digest for this host from the
// raw manifest ref names: the matching entry of an image index, or the
// digest of the manifest itself. It is empty when the raw manifest cannot
// be read; a missing entry for this host is a platform mismatch.
func platformDigest(inspect func(args ...string) ([]byte, error), ref, manifestDigest string) (string, *SourceError) {
	m, ok := rawManifest(inspect, ref)
	if !ok {
		return "", nil
	}
	if len(m.Manifests) == 0 {
		return manifestDigest, nil
	}
	arch := HostArchitecture()
	for _, e := range m.Manifests {
		if e.Platform.OS == "linux" && e.Platform.Architecture == arch && validSHA256Digest(e.Digest) {
			return e.Digest, nil
		}
	}
	return "", &SourceError{Code: recipe.CodeImagePlatformMismatch, Message: fmt.Sprintf(
		"image %s lists no build for this host, linux/%s: choose the image built for this architecture", ref, arch)}
}

// sourceKind is how the install reads an image reference.
type sourceKind int

const (
	// sourceRegistryRef: local containers-storage when it has a copy
	// (localCopy), else the registry.
	sourceRegistryRef sourceKind = iota
	// sourceOCILayout: an OCI layout on disk ("oci:<path>"), never a registry.
	sourceOCILayout
	// sourceStore: an explicit "containers-storage:" copy, never a registry.
	sourceStore
)

// routeImage says how the install reads image, and returns what that read
// takes: the layout path for an OCI layout, the "containers-storage:"
// reference itself for an explicit store copy, else the bare registry
// reference. The install preflight (CheckImage) and `plan --read-image`
// (InspectImageForPlan) both route here, so the plan reports the source the
// install uses.
func routeImage(image string) (sourceKind, string) {
	switch {
	case IsOCISource(image):
		// The install takes everything after oci: as the layout's path.
		return sourceOCILayout, strings.TrimPrefix(image, "oci:")
	case strings.HasPrefix(image, "containers-storage:"):
		return sourceStore, image
	}
	return sourceRegistryRef, bareImageRef(image)
}

// localCopy reads the copy that local containers-storage holds of ref (a
// "containers-storage:" reference) with inspect. ok is false unless it is a
// copy the install uses: inspect succeeds, its output parses, and it names a
// sha256 manifest digest, which the receipt and the plan record. CheckImage
// and InspectImageForPlan both decide here whether a local copy exists, for
// an explicit store source and for a bare reference alike.
func localCopy(inspect func(args ...string) ([]byte, error), ref string) (planImageInfo, bool) {
	out, err := inspect(ref)
	var m planImageInfo
	if err != nil || json.Unmarshal(out, &m) != nil || !validSHA256Digest(m.Digest) {
		return planImageInfo{}, false
	}
	return m, true
}

// CheckImage decides whether the install must pull the image, and refuses
// a source that is known to fail before the disk is touched (Err).
//
// An image that containers-storage already has, with a sha256 manifest
// digest (localCopy), is used as it is (NeedsPull=false), whatever the registry now has, because the installer
// deploys the image it was given and `bootc update` brings later ones. The
// registry is then asked once, only to tell an offline install from an
// online one; it need not answer.
//
// An image that is not cached is inspected in the registry, with bounded
// retries for a network or registry-side failure. One the registry does
// not give (unknown, refused, unreachable, a malformed answer) is refused:
// the pull that would follow is known to fail, after the disk is wiped.
//
// Either copy must be a bootc image (IsBootcImage) for this host's
// platform. The check reads manifests and configurations only, never the
// layers.
func CheckImage(image string) ImageCheck {
	kind, ref := routeImage(image)
	switch kind {
	case sourceOCILayout:
		// An explicit local source must never query or fall back to a
		// registry. A read-only OCI layout source is inspected locally only
		// (the same checks as the install preflight). A missing or corrupt
		// layout reports NeedsPull so callers refuse the install before
		// touching any disk.
		layers, err := inspectOCILayout(ref, "")
		if err != nil {
			return ImageCheck{NeedsPull: true}
		}
		return ImageCheck{NeedsPull: false, LayerCount: layers, Offline: true, Source: ImageSource{Ref: image, Cached: true}}
	case sourceStore:
		local, ok := localCopy(SkopeoInspectFn, ref)
		if !ok {
			return ImageCheck{NeedsPull: true}
		}
		check := ImageCheck{NeedsPull: false, LayerCount: len(local.Layers), Offline: true,
			Source: ImageSource{Ref: image, ManifestDigest: local.Digest, Platform: local.platform(), Cached: true}}
		check.Err = checkImageInfo(image, "local containers-storage", local.imageInfo)
		return check
	case sourceRegistryRef:
		// Local containers-storage first, else the registry: below.
	}

	if local, ok := localCopy(SkopeoInspectFn, "containers-storage:"+ref); ok {
		// Cached: one remote attempt, only for the Offline flag.
		_, remoteErr := inspectRemote(ref, 1)
		check := ImageCheck{NeedsPull: false, LayerCount: len(local.Layers), Offline: remoteErr != nil,
			Source: ImageSource{Ref: image, ManifestDigest: local.Digest, Platform: local.platform(), Cached: true}}
		check.Err = checkImageInfo(ref, "local containers-storage", local.imageInfo)
		return check
	}

	remoteOut, remoteErr := inspectRemote(ref, 1+len(InspectRetryWaits))
	if remoteErr != nil {
		return ImageCheck{NeedsPull: true, Err: remoteSourceError(ref, remoteErr)}
	}
	var remote imageInfo
	if err := json.Unmarshal(remoteOut, &remote); err != nil || !validSHA256Digest(remote.Digest) {
		return ImageCheck{NeedsPull: true, Err: &SourceError{Code: recipe.CodeImageInspectMalformed, Message: fmt.Sprintf(
			"the registry's answer for image %s has no usable manifest digest, and the image is not in local containers-storage", ref)}}
	}
	check := ImageCheck{NeedsPull: true, LayerCount: len(remote.Layers),
		Source: ImageSource{Ref: image, ManifestDigest: remote.Digest, Platform: remote.platform()}}
	if check.Err = checkImageInfo(ref, "the registry", remote); check.Err != nil {
		return check
	}
	check.Source.PlatformDigest, check.Err = platformDigest(SkopeoInspectFn, ref, remote.Digest)
	return check
}

// runWithSubsteps runs a command, relays its combined stdout/stderr line-by-line
// to our stdout, and emits JSON substep events when it recognises bootc progress.
func runWithSubsteps(cmd *exec.Cmd) error {
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if runner.Halted() {
		pw.Close()
		return runner.ErrHalted
	}
	if err := cmd.Start(); err != nil {
		pw.Close()
		return err
	}

	// Read lines in a goroutine so we don't block. Retain the last few lines
	// so a failure carries its own reason: bootc/ostree stream their error
	// (e.g. "No space left on device") to this pipe, but it scrolls past in
	// the blob-copy noise and the wrapped error was a bare "exit status 1"
	// with no clue (el10-kde bootc-install failure, GH matrix 20260724T1619).
	// bootupctl dumps its whole command after grub2-install fails, which
	// pushes grub2-install's own reason out of the tail (#565), so those
	// lines are kept apart.
	var output failureOutput
	done := make(chan struct{})
	go func() {
		defer close(done)
		lastSubstep := ""
		forEachLine(pr, func(line string, continued bool) {
			// Always relay the raw line to the VTE terminal.
			fmt.Fprintln(os.Stdout, line)
			output.add(line, continued)
			// Detect bootc / ostree / podman progress keywords and emit substep.
			if sub := ClassifyLine(line); sub != "" && sub != lastSubstep {
				lastSubstep = sub
				progress.Substep(sub)
			}
		})
	}()

	err := cmd.Wait()
	pw.Close()
	<-done
	if err != nil && len(output.grub) > 0 {
		// First: the error event cuts a long message at its end.
		err = fmt.Errorf("%w — grub-install reported: %s", err, strings.Join(output.grub, " / "))
	}
	if err != nil && len(output.tail) > 0 {
		return fmt.Errorf("%w — last output:\n  %s", err, strings.Join(output.tail, "\n  "))
	}
	return err
}

// ClassifyLine maps a raw bootc/ostree/podman output line to a human-readable
// substep description, or "" if the line is not interesting.
func ClassifyLine(line string) string {
	lower := strings.ToLower(line)
	switch {
	case strings.Contains(lower, "installing image:"):
		return "Deploying image"
	case strings.Contains(lower, "layers") && strings.Contains(lower, "needed"):
		// e.g. "layers already present: 0; layers needed: 64 (3.7 GB)"
		// This line fires right before a long silent deployment phase — warn the user.
		if i := strings.Index(lower, "layers needed:"); i >= 0 {
			rest := strings.TrimSpace(line[i+len("layers needed:"):])
			// An over-long line must not make an over-long event.
			rest = strings.ToValidUTF8(rest[:min(len(rest), maxTailLine)], "")
			return "Writing " + rest + " to disk — this may take several minutes"
		}
		return "Writing image layers to disk — this may take several minutes"
	case strings.Contains(lower, "initializing ostree"):
		return "Initializing ostree layout"
	case strings.Contains(lower, "deploying container image"):
		// This line is buffered by bootc and only flushed once deployment is fully
		// done ("Deploying container image...done (N minutes)"). It fires AFTER the
		// long wait, so the message should reflect that the hard work is over.
		return "OS deployed, installing bootloader"
	case strings.Contains(lower, "bootloader:"):
		return "Detected bootloader"
	case strings.Contains(lower, "installing bootloader"):
		return "Installing bootloader"
	case strings.Contains(lower, "efibootmgr"):
		return "Configuring EFI boot entry"
	case strings.Contains(lower, "installed:") && strings.Contains(lower, "grub"):
		return "Configuring GRUB"
	case strings.Contains(lower, "installation complete"):
		return "bootc installation complete"
	case strings.Contains(lower, "selinux"):
		return "Configuring SELinux"
	case strings.Contains(lower, "generating initramfs") || strings.Contains(lower, "dracut"):
		return "Generating initramfs"
	}
	return ""
}
