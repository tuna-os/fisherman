package post

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUnescapeMountinfo(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
	}{
		{"plain", "/mnt/target", "/mnt/target"},
		{"space", `/mnt/a\040b`, "/mnt/a b"},
		{"tab", `/mnt/a\011b`, "/mnt/a\tb"},
		{"newline", `/mnt/a\012b`, "/mnt/a\nb"},
		{"backslash", `/mnt/a\134b`, `/mnt/a\b`},
		{"escape at end", `/mnt/a\040`, "/mnt/a "},
		{"consecutive", `\040\134040`, ` \040`},
		{"trailing backslash", `/mnt/a\`, `/mnt/a\`},
		{"incomplete escape", `/mnt/a\04`, `/mnt/a\04`},
		{"non-octal digits", `/mnt/a\089b`, `/mnt/a\089b`},
		{"over one byte", `/mnt/a\400b`, `/mnt/a\400b`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := unescapeMountinfo(tc.in); got != tc.want {
				t.Errorf("unescapeMountinfo(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// useMountinfo makes isMountPoint read path for the rest of the test.
func useMountinfo(t *testing.T, path string) {
	t.Helper()
	old := mountinfoPath
	mountinfoPath = path
	t.Cleanup(func() { mountinfoPath = old })
}

func TestIsMountPoint(t *testing.T) {
	// Resolved first, so a symlinked TMPDIR does not change the expected paths.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(dir, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatal(err)
	}

	fixture := filepath.Join(dir, "mountinfo")
	lines := "short line\n" +
		"36 35 98:0 / /fixture/target rw,noatime master:1 - ext4 /dev/sda1 rw\n" +
		`37 35 98:1 / /fixture/with\040space rw - ext4 /dev/sda2 rw` + "\n" +
		"38 35 98:2 / " + realDir + " rw - ext4 /dev/sda3 rw\n"
	if err := os.WriteFile(fixture, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	useMountinfo(t, fixture)

	for _, tc := range []struct {
		name, path string
		want       bool
	}{
		{"exact match", "/fixture/target", true},
		{"unclean path", "/fixture//target/", true},
		{"path with a space", "/fixture/with space", true},
		{"symlinked path", link, true},
		{"parent of a mount", "/fixture", false},
		{"string prefix of a mount", "/fixture/targ", false},
		{"child of a mount", "/fixture/target/child", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isMountPoint(tc.path); got != tc.want {
				t.Errorf("isMountPoint(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestIsMountPointUnreadableMountinfo(t *testing.T) {
	useMountinfo(t, filepath.Join(t.TempDir(), "missing"))
	if isMountPoint("/") {
		t.Error("isMountPoint(/) = true with no mountinfo, want false")
	}
}
