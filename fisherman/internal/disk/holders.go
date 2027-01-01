package disk

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/tuna-os/fisherman/internal/progress"
	"github.com/tuna-os/fisherman/internal/runner"
)

// procPath is the proc file system KillHolders reads. Overridden in tests.
var procPath = "/proc"

// SetProcPath overrides the proc file system, for tests.
func SetProcPath(p string) { procPath = p }

// statHolder is stat(2). Tests replace it: they cannot make a device node.
var statHolder = syscall.Stat

// devMajMin formats a device number the way lsblk and /proc/<pid>/maps
// number devices, as decimal MAJ:MIN.
func devMajMin(dev uint64) string {
	major := (dev>>8)&0xfff | (dev>>32)&^uint64(0xfff)
	minor := dev&0xff | (dev>>12)&^uint64(0xff)
	return fmt.Sprintf("%d:%d", major, minor)
}

// killHolders kills every process that uses a file on a file system of one of
// the block devices in devs (MAJ:MIN), and names the processes that hold one
// of the devices itself open. Those are left alone: udisksd and udev open a
// disk for a moment as part of their work.
//
// It replaces `fuser -km <disk>`. fuser from psmisc compares the number of the
// block device; fuser from busybox compares the file system the device node is
// on. That is devtmpfs, which every process with /dev/null open uses, so it
// killed the whole live session and fishermand with it (tuna-os/tunaOS#5352).
//
// Like fuser, it cannot see the users of a btrfs file system, whose files
// carry an anonymous device number.
func killHolders(devs map[string]bool) {
	entries, err := os.ReadDir(procPath)
	if err != nil {
		progress.Info(fmt.Sprintf("looking for processes on the disk: %v", err))
		return
	}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 1 || pid == os.Getpid() {
			continue
		}
		onFS, open := usesDevice(pid, devs)
		if !onFS && !open {
			continue
		}
		name := strings.TrimSpace(readProc(pid, "comm"))
		if !onFS {
			fmt.Fprintf(os.Stdout, "+ %s (pid %d) has the disk open\n", name, pid)
			continue
		}
		fmt.Fprintf(os.Stdout, "+ %s (pid %d) uses a file on the disk\n", name, pid)
		// Through the runner, so that a test with a fake runner can never
		// signal a real process.
		_ = runner.Run("kill", "-KILL", strconv.Itoa(pid))
	}
}

// KillHolders is killHolders for one block device, such as a LUKS mapping.
// A path that is not a block device has no holders.
func KillHolders(dev string) {
	var st syscall.Stat_t
	if err := statHolder(dev, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFBLK {
		return
	}
	killHolders(map[string]bool{devMajMin(uint64(st.Rdev)): true})
}

// usesDevice reports whether the process uses a file on a file system of devs
// (working directory, root, program, open file or mapped file), and whether it
// has one of the devices itself open. A process that ends meanwhile uses
// nothing.
func usesDevice(pid int, devs map[string]bool) (onFS, open bool) {
	dir := filepath.Join(procPath, strconv.Itoa(pid))
	links := []string{"cwd", "root", "exe"}
	if fds, err := os.ReadDir(filepath.Join(dir, "fd")); err == nil {
		for _, fd := range fds {
			links = append(links, filepath.Join("fd", fd.Name()))
		}
	}
	for _, l := range links {
		var st syscall.Stat_t
		if err := statHolder(filepath.Join(dir, l), &st); err != nil {
			continue
		}
		if devs[devMajMin(uint64(st.Dev))] {
			return true, open
		}
		if st.Mode&syscall.S_IFMT == syscall.S_IFBLK && devs[devMajMin(uint64(st.Rdev))] {
			open = true
		}
	}
	// 7f0c5e000000-7f0c5e028000 r--p 00000000 fd:01 1234 /usr/lib/libc.so.6
	for _, line := range strings.Split(readProc(pid, "maps"), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		major, minor, ok := strings.Cut(f[3], ":")
		maj, err1 := strconv.ParseUint(major, 16, 32)
		mnr, err2 := strconv.ParseUint(minor, 16, 32)
		if ok && err1 == nil && err2 == nil && devs[fmt.Sprintf("%d:%d", maj, mnr)] {
			return true, open
		}
	}
	return false, open
}

func readProc(pid int, file string) string {
	data, err := os.ReadFile(filepath.Join(procPath, strconv.Itoa(pid), file))
	if err != nil {
		return ""
	}
	return string(data)
}
