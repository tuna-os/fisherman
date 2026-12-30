package post_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tuna-os/fisherman/internal/deploy/deploytest"
	"github.com/tuna-os/fisherman/internal/post"
)

// An fstab line is fstab(5): an entry starts on its own line, and space, tab,
// newline and backslash in the mountpoint are octal escapes (#590).
func TestAppendFstabEntry_NewlineAndEscapes(t *testing.T) {
	const old = "LABEL=x /var/log ext4 defaults 0 0"
	entry := func(mountpoint string) string {
		return "UUID=abcd\t" + mountpoint + "\text4\tdefaults\t0 0\n"
	}
	for name, tc := range map[string]struct{ before, mountpoint, want string }{
		"no final newline":           {old, "/var/data", old + "\n" + entry("/var/data")},
		"final newline":              {old + "\n", "/var/data", old + "\n" + entry("/var/data")},
		"empty file":                 {"", "/var/data", entry("/var/data")},
		"space":                      {"", "/var/my data", entry(`/var/my\040data`)},
		"tab, newline and backslash": {"", "/var/a\tb\nc\\d", entry(`/var/a\011b\012c\134d`)},
	} {
		t.Run(name, func(t *testing.T) {
			dep := deploytest.Ostree(t)
			fstab := filepath.Join(dep.Etc, "fstab")
			if err := os.MkdirAll(dep.Etc, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fstab, []byte(tc.before), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := post.AppendFstabEntry(dep.Path, "abcd", tc.mountpoint, "ext4", ""); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(fstab)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("fstab =\n%q\nwant\n%q", got, tc.want)
			}
		})
	}
}
