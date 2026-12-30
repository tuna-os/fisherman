package varlinkapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An erase of a disk that cannot be released must stop before the first
// write: wipefs --force succeeds on a busy disk, and the install then fails
// with the old data gone.
func TestRealInstallEraseStopsOnADiskInUse(t *testing.T) {
	fx := newInstallFixture(t, false)
	var released []string
	fx.real.Release = func(disk string) error {
		released = append(released, disk)
		return errors.New("still in use by md127 (raid1)")
	}
	err := fx.real.Install(context.Background(),
		fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("pw 123456"))}), &recReporter{})
	if err == nil || !strings.Contains(err.Error(), "was not changed") {
		t.Fatalf("Install = %v, want a refusal", err)
	}
	if len(released) != 1 || released[0] != "/dev/fake1" {
		t.Errorf("released %v, want /dev/fake1", released)
	}
	cmds := fx.cmd.normalized()
	for _, banned := range []string{"wipefs", "systemd-repart"} {
		if strings.Contains(cmds, banned) {
			t.Errorf("%s ran on a disk in use:\n%s", banned, cmds)
		}
	}
}

// An install into free space keeps the other systems, so it releases nothing,
// and it gives each existing partition of a shared type its own definition.
func TestRealInstallFreeSpaceKeepsExistingPartitions(t *testing.T) {
	fx := newInstallFixture(t, false)
	fx.real.Release = func(string) error {
		t.Error("an install into free space released the disk")
		return nil
	}
	const esp = "c12a7328-f81f-11d2-ba4b-00a0c93ec93b"
	var keep []string
	fx.cmd.hook = func(_ context.Context, name string, args []string, _ CmdOpts) ([]byte, error, bool) {
		switch {
		case name == "sfdisk" && args[len(args)-1] == "/dev/fake1":
			return []byte(`{"partitiontable":{"label":"gpt","sectorsize":512,"firstlba":34,"lastlba":209715166,` +
				`"partitions":[{"node":"/dev/fake1p1","type":"` + strings.ToUpper(esp) + `","uuid":"a","start":2048,"size":204800}]}}`), nil, true
		case name == "systemd-repart":
			for _, a := range args {
				if dir, ok := strings.CutPrefix(a, "--definitions="); ok {
					files, _ := filepath.Glob(filepath.Join(dir, "00-keep-*.conf"))
					for _, f := range files {
						b, _ := os.ReadFile(f)
						keep = append(keep, string(b))
					}
				}
			}
			return nil, errors.New("stop here"), true
		}
		return nil, nil, false
	}
	plan := fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("pw 123456"))})
	plan.Erase = false
	_ = fx.real.Install(context.Background(), plan, &recReporter{})
	if len(keep) != 1 || !strings.Contains(keep[0], "Type="+esp+"\n") {
		t.Errorf("keep definitions = %q, want one for the existing ESP\n%s", keep, fx.cmd.normalized())
	}
}

// A Cancel while cryptsetup opens the root must not leave the mapping open.
func TestRealInstallCancelDuringOpenClosesTheVolume(t *testing.T) {
	fx := newInstallFixture(t, false)
	ctx, cancel := context.WithCancel(context.Background())
	var openCtxErr error
	fx.cmd.hook = func(c context.Context, name string, args []string, _ CmdOpts) ([]byte, error, bool) {
		if name == "cryptsetup" && args[0] == "open" && args[1] == "--type" {
			cancel()
			openCtxErr = c.Err()
		}
		return nil, nil, false
	}
	err := fx.real.Install(ctx,
		fixturePlan(Encryption{Type: "luks_passphrase", Passphrase: ptr(Secret("pw 123456"))}), &recReporter{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Install = %v, want a cancel", err)
	}
	if openCtxErr != nil {
		t.Errorf("the open ran on a context that Cancel ends: %v", openCtxErr)
	}
	if !strings.Contains(fx.cmd.normalized(), "cryptsetup close $MAPPER") {
		t.Errorf("the volume was left open:\n%s", fx.cmd.normalized())
	}
}
