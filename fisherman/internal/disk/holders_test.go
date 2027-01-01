package disk

import (
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/tuna-os/fisherman/internal/runner"
)

// fakeProc is a /proc with the given links and maps files. Each link target
// is a key of stats, so no device node is needed.
type fakeProc struct {
	links map[string]string // "100/fd/0" → target
	maps  map[string]string // "100" → content
	stats map[string]syscall.Stat_t
}

func mkdev(major, minor uint64) uint64 { return major<<8 | minor }

const (
	devtmpfs = 6  // 0:6, the file system every device node is on
	rootfs   = 30 // 0:30
)

func blockNodeStat(major, minor uint64) syscall.Stat_t {
	return syscall.Stat_t{Dev: devtmpfs, Rdev: mkdev(major, minor), Mode: syscall.S_IFBLK | 0o660}
}

// run installs the fake and a runner that records, and returns the calls.
func (p fakeProc) install(t *testing.T) *[]string {
	t.Helper()
	dir := t.TempDir()
	for link := range p.links {
		f := filepath.Join(dir, link)
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for pid, content := range p.maps {
		if err := os.MkdirAll(filepath.Join(dir, pid), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, pid, "maps"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	SetProcPath(dir)
	statHolder = func(path string, st *syscall.Stat_t) error {
		target := path
		if rel, err := filepath.Rel(dir, path); err == nil {
			if to, ok := p.links[rel]; ok {
				target = to
			}
		}
		got, ok := p.stats[target]
		if !ok {
			return syscall.ENOENT
		}
		*st = got
		return nil
	}
	calls := &[]string{}
	runner.RunFn = func(_ io.Reader, name string, args ...string) error {
		*calls = append(*calls, name+" "+strings.Join(args, " "))
		return nil
	}
	t.Cleanup(func() {
		SetProcPath("/proc")
		statHolder = syscall.Stat
		runner.RunFn = runner.DefaultRun
	})
	return calls
}

func liveSession() fakeProc {
	return fakeProc{
		links: map[string]string{
			"1/fd/0":   "/mnt/file", // never pid 1
			"100/fd/0": "/dev/null",
			"100/cwd":  "/",
			"200/fd/7": "/dev/vda", // udisksd
			"300/fd/3": "/mnt/file",
			"400/cwd":  "/mnt",
			"600/fd/3": "/other/file",
		},
		maps: map[string]string{
			"500": "7f00-7f01 r-xp 00000000 fd:01 77 /mnt/lib.so\n",
			"700": "7f00-7f01 rw-p 00000000 00:00 0 \n",
		},
		stats: map[string]syscall.Stat_t{
			"/":           {Dev: rootfs, Mode: syscall.S_IFDIR},
			"/dev/null":   {Dev: devtmpfs, Rdev: mkdev(1, 3), Mode: syscall.S_IFCHR},
			"/dev/vda":    blockNodeStat(253, 0),
			"/mnt":        {Dev: mkdev(253, 1), Mode: syscall.S_IFDIR},
			"/mnt/file":   {Dev: mkdev(253, 1), Mode: syscall.S_IFREG},
			"/other/file": {Dev: mkdev(253, 16), Mode: syscall.S_IFREG},
		},
	}
}

// TestKillHoldersSparesTheLiveSession: busybox fuser killed every process with
// /dev/null open, because /dev/vda and /dev/null are on the same devtmpfs
// (tuna-os/tunaOS#5352).
func TestKillHoldersSparesTheLiveSession(t *testing.T) {
	calls := liveSession().install(t)
	killHolders(map[string]bool{"253:0": true, "253:1": true})
	want := []string{"kill -KILL 300", "kill -KILL 400", "kill -KILL 500"}
	if !reflect.DeepEqual(*calls, want) {
		t.Fatalf("calls = %q, want %q", *calls, want)
	}
}

func TestKillHoldersOfOneDevice(t *testing.T) {
	p := liveSession()
	p.stats["/dev/mapper/root"] = blockNodeStat(253, 16)
	calls := p.install(t)

	KillHolders("/dev/mapper/root")
	if want := []string{"kill -KILL 600"}; !reflect.DeepEqual(*calls, want) {
		t.Fatalf("calls = %q, want %q", *calls, want)
	}
	*calls = nil
	KillHolders("/dev/mapper/gone")
	KillHolders("/mnt/file") // not a block device
	if len(*calls) != 0 {
		t.Fatalf("calls = %q, want none", *calls)
	}
}

const vdaLsblk = `{"blockdevices":[{"name":"%s","maj:min":"253:0","type":"disk","children":[
 {"name":"%sp1","maj:min":"253:1","type":"part"}]}]}`

// TestUnmountAllKillsOnlyUsersOfTheDisk: partitions count, and the server of a
// network block device survives (the wootc VHDX-over-NBD failure).
func TestUnmountAllKillsOnlyUsersOfTheDisk(t *testing.T) {
	for disk, wantKill := range map[string]bool{"vda": true, "nbd0": false} {
		t.Run(disk, func(t *testing.T) {
			calls := liveSession().install(t)
			oldOut := runner.OutputFn
			runner.OutputFn = func(name string, args ...string) ([]byte, error) {
				if name == "lsblk" {
					return []byte(strings.ReplaceAll(vdaLsblk, "%s", disk)), nil
				}
				return nil, nil
			}
			t.Cleanup(func() { runner.OutputFn = oldOut })
			empty := filepath.Join(t.TempDir(), "empty")
			if err := os.WriteFile(empty, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			SetProcMountsPath(empty)
			SetProcSwapsPath(empty)
			t.Cleanup(func() { SetProcMountsPath("/proc/mounts"); SetProcSwapsPath("/proc/swaps") })

			if err := unmountAll("/dev/" + disk); err != nil {
				t.Fatal(err)
			}
			got := strings.Contains(strings.Join(*calls, "\n"), "kill -KILL 300")
			if got != wantKill {
				t.Fatalf("killed = %v, want %v; calls %q", got, wantKill, *calls)
			}
		})
	}
}
