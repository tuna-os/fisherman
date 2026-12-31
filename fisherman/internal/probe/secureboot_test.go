package probe

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSecureBoot(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value []byte
		want  bool
	}{
		{"enforced", []byte{6, 0, 0, 0, 1}, true},
		{"off", []byte{6, 0, 0, 0, 0}, false},
		{"short", []byte{6, 0, 0, 0}, false},
		{"no variable", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Prober{Root: t.TempDir()}
			if tc.value != nil {
				path := p.local(secureBootVar)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, tc.value, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if got := p.secureBoot(); got != tc.want {
				t.Fatalf("secureBoot() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSecureBootAsksTheHostFromAFlatpak(t *testing.T) {
	p := &Prober{
		Root:      t.TempDir(),
		Sandboxed: func() bool { return true },
		Run: func(name string, args ...string) ([]byte, error) {
			if name == "cat" && len(args) == 1 && args[0] == secureBootVar {
				return []byte{6, 0, 0, 0, 1}, nil
			}
			return nil, errors.New("unexpected command")
		},
	}
	if !p.secureBoot() {
		t.Fatal("secureBoot() = false, want the host's answer")
	}
}
