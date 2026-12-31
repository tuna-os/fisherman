package post_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/tuna-os/fisherman/internal/post"
)

// The shim entry is added first, then the entry bootctl wrote for the
// unwrapped systemd-boot on the same ESP goes. Entries of other ESPs stay.
func TestAddShimBootEntry(t *testing.T) {
	m := &mockExecutor{responses: map[string]struct {
		out []byte
		err error
	}{
		"blkid -s PARTUUID -o value /dev/sda1": {out: []byte("AAAA-BBBB\n")},
		"efibootmgr -v": {out: []byte("BootOrder: 0002,0001\n" +
			"Boot0001* Linux Boot Manager\tHD(1,GPT,aaaa-bbbb)/File(\\EFI\\systemd\\systemd-bootx64.efi)\n" +
			"Boot0002* Debian\tHD(1,GPT,aaaa-bbbb)/File(\\EFI\\BOOT\\BOOTX64.EFI)\n" +
			"Boot0003* Linux Boot Manager\tHD(1,GPT,cccc-dddd)/File(\\EFI\\systemd\\systemd-bootx64.efi)\n")},
	}}
	orig := post.Exec
	t.Cleanup(func() { post.Exec = orig })
	post.Exec = m

	if err := post.AddShimBootEntry("/dev/sda", "/dev/sda1", "Debian", `\EFI\BOOT\BOOTX64.EFI`); err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, c := range m.calls {
		calls = append(calls, strings.Join(append([]string{c.name}, c.args...), " "))
	}
	create := `efibootmgr --create --disk /dev/sda --part 1 --label Debian --loader \EFI\BOOT\BOOTX64.EFI`
	if !slices.Contains(calls, create) || !slices.Contains(calls, "efibootmgr -b 0001 -B") {
		t.Errorf("calls = %q", calls)
	}
	if slices.Contains(calls, "efibootmgr -b 0003 -B") || slices.Contains(calls, "efibootmgr -b 0002 -B") {
		t.Errorf("another entry was deleted: %q", calls)
	}
}
