package post

import (
	"fmt"
	"strings"
)

// AddShimBootEntry adds a firmware boot entry for shim on the ESP (partition
// 1 of disk) and then deletes the entries on that ESP that start systemd-boot
// directly: bootctl wrote them, firmware with Secure Boot on refuses them,
// and FindBootNextID would pick the first of them.
func AddShimBootEntry(disk, efiPart, label, loader string) error {
	out, err := Exec.Command("blkid", "-s", "PARTUUID", "-o", "value", efiPart).Output()
	if err != nil {
		return fmt.Errorf("blkid %s: %w", efiPart, err)
	}
	partuuid := strings.ToLower(strings.TrimSpace(string(out)))

	if out, err := Exec.Command("efibootmgr", "--create", "--disk", disk, "--part", "1",
		"--label", label, "--loader", loader).Output(); err != nil {
		return fmt.Errorf("efibootmgr --create: %w %s", err, strings.TrimSpace(string(out)))
	}
	// Without the PARTUUID an entry of another system cannot be told apart.
	if partuuid == "" {
		return nil
	}
	entries, err := Exec.Command("efibootmgr", "-v").Output()
	if err != nil {
		return fmt.Errorf("efibootmgr -v: %w", err)
	}
	for _, line := range strings.Split(string(entries), "\n") {
		if !strings.HasPrefix(line, "Boot") || len(line) < 9 || line[8] != '*' {
			continue
		}
		low := strings.ToLower(line)
		if !strings.Contains(low, partuuid) || !strings.Contains(low, `\efi\systemd\systemd-boot`) {
			continue
		}
		if out, err := Exec.Command("efibootmgr", "-b", line[4:8], "-B").Output(); err != nil {
			return fmt.Errorf("deleting boot entry %s: %w %s", line[4:8], err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}
