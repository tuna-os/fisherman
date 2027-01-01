package post

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tuna-os/fisherman/internal/runner"
	"github.com/tuna-os/fisherman/internal/sha512crypt"
)

// composefs-native has no chrootable rootfs during deploy — useradd must run
// with --root (not chroot), pointed at the deploy root (parent of the
// state/deploy/<hash>/etc dir). dakota exit-127 regression, GH 20260724T1508.
func TestCreateUserComposeFsUsesRootFlag(t *testing.T) {
	sysroot := t.TempDir()
	etcDir := filepath.Join(sysroot, "state", "deploy", "abc123", "etc")
	if err := os.MkdirAll(etcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// isComposeFsNative keys off state/deploy existing (via the ls stub below).
	origEtcFn := ComposeFsDeployEtcDirFn
	defer func() { ComposeFsDeployEtcDirFn = origEtcFn }()
	ComposeFsDeployEtcDirFn = func(string) (string, error) { return etcDir, nil }

	var calls [][]string
	origRunFn := runner.RunFn
	defer func() { runner.RunFn = origRunFn }()
	runner.RunFn = func(_ io.Reader, name string, args ...string) error {
		calls = append(calls, append([]string{name}, args...))
		if name == "ls" {
			_, err := os.Stat(args[len(args)-1])
			return err
		}
		return nil
	}

	if err := CreateUser(sysroot, UserConfig{Username: "carol", Password: "$6$s$h"}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	wantRoot := filepath.Join(sysroot, "state", "deploy", "abc123")
	var sawUseradd bool
	for _, c := range calls {
		if c[0] == "chroot" {
			t.Errorf("composefs must not chroot: %v", c)
		}
		if c[0] == "useradd" && c[1] == "--root" && c[2] == wantRoot {
			sawUseradd = true
			// Falsification: without --no-create-home, an image whose
			// /etc/login.defs says CREATE_HOME yes (Gentoo/guppy) makes
			// useradd try to mkdir /var/home/<user> under the deploy root
			// and exit 12 ("cannot create directory /var").
			if !containsArg(c, "--no-create-home") {
				t.Errorf("composefs useradd must pass --no-create-home (login.defs CREATE_HOME yes): %v", c)
			}
			if containsArg(c, "--create-home") {
				t.Errorf("composefs useradd must not pass --create-home: %v", c)
			}
		}
	}
	if !sawUseradd {
		t.Errorf("expected useradd --root %s; calls: %v", wantRoot, calls)
	}
}

type chpasswdCall struct {
	args  []string
	stdin string
}

// fakeComposeFsUser points CreateUser at a composefs deploy root under a temp
// sysroot and records every chpasswd invocation with its stdin.
func fakeComposeFsUser(t *testing.T) (sysroot, root string, chpasswd *[]chpasswdCall) {
	t.Helper()
	sysroot = t.TempDir()
	etcDir := filepath.Join(sysroot, "state", "deploy", "abc123", "etc")
	if err := os.MkdirAll(etcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	origEtcFn := ComposeFsDeployEtcDirFn
	t.Cleanup(func() { ComposeFsDeployEtcDirFn = origEtcFn })
	ComposeFsDeployEtcDirFn = func(string) (string, error) { return etcDir, nil }

	var calls []chpasswdCall
	origRunFn := runner.RunFn
	t.Cleanup(func() { runner.RunFn = origRunFn })
	runner.RunFn = func(stdin io.Reader, name string, args ...string) error {
		switch name {
		case "ls":
			_, err := os.Stat(args[len(args)-1])
			return err
		case "chroot":
			t.Errorf("composefs must not chroot: %v", args)
		case "chpasswd":
			in, err := io.ReadAll(stdin)
			if err != nil {
				t.Fatal(err)
			}
			calls = append(calls, chpasswdCall{args: args, stdin: string(in)})
		}
		return nil
	}
	return sysroot, filepath.Dir(etcDir), &calls
}

// chpasswd without -e hashes through PAM, and a composefs deploy root has no
// PAM modules: "pam_chauthtok() failed, error: Module is unknown"
// (projectbluefin/utah#1129). A plaintext password must be hashed in-process
// and handed to chpasswd -e as a $6$ crypt string.
func TestCreateUserComposeFsHashesPlaintextPassword(t *testing.T) {
	sysroot, root, calls := fakeComposeFsUser(t)
	const plain = "hunter2-plaintext"

	if err := CreateUser(sysroot, UserConfig{Username: "dave", Password: plain}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("want one chpasswd call, got %v", *calls)
	}
	c := (*calls)[0]
	if want := []string{"--root", root, "-e"}; strings.Join(c.args, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("chpasswd args = %q; want %q", c.args, want)
	}
	for _, a := range c.args {
		if strings.Contains(a, plain) {
			t.Errorf("plaintext password leaked into chpasswd args: %q", c.args)
		}
	}
	hash, ok := strings.CutPrefix(strings.TrimSuffix(c.stdin, "\n"), "dave:")
	if !ok || !strings.HasPrefix(hash, "$6$") || strings.Contains(c.stdin, plain) {
		t.Fatalf("chpasswd stdin = %q; want dave:$6$<salt>$<hash>", c.stdin)
	}
	if again, err := sha512crypt.Crypt(plain, hash); err != nil || again != hash {
		t.Errorf("stdin hash %q does not verify the password (got %q, %v)", hash, again, err)
	}
}

// A pre-hashed crypt string reaches chpasswd -e verbatim, never re-hashed.
func TestCreateUserComposeFsPassesPreHashedPassword(t *testing.T) {
	sysroot, root, calls := fakeComposeFsUser(t)
	const hashed = "$6$saltstring$svn8UoSVapNtMuq1ukKS4tPQd8iKwSMHWjl/O817G3uBnIFNjnQJuesI68u4OTLiBFdcbYEdFCoEOfaS35inz1"

	if err := CreateUser(sysroot, UserConfig{Username: "carol", Password: hashed}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("want one chpasswd call, got %v", *calls)
	}
	c := (*calls)[0]
	if want := []string{"--root", root, "-e"}; strings.Join(c.args, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("chpasswd args = %q; want %q", c.args, want)
	}
	if want := "carol:" + hashed + "\n"; c.stdin != want {
		t.Errorf("chpasswd stdin = %q; want %q", c.stdin, want)
	}
}

// A plaintext password that merely starts with "$" is not a crypt setting:
// it must take the hash-in-process path, not reach chpasswd -e verbatim
// (which would store the literal text and lock the account).
func TestCreateUserComposeFsHashesDollarLeadingPlaintextPassword(t *testing.T) {
	_, _, calls := fakeComposeFsUser(t)
	const plain = "$notacryptsetting"

	if err := CreateUser("sysroot-ignored", UserConfig{Username: "erin", Password: plain}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("want one chpasswd call, got %v", *calls)
	}
	c := (*calls)[0]
	if len(c.args) != 3 || c.args[0] != "--root" || c.args[2] != "-e" {
		t.Errorf("chpasswd args = %q; want [--root <root> -e]", c.args)
	}
	hash, ok := strings.CutPrefix(strings.TrimSuffix(c.stdin, "\n"), "erin:")
	if !ok || !strings.HasPrefix(hash, "$6$") || strings.Contains(c.stdin, plain) {
		t.Fatalf("chpasswd stdin = %q; want erin:$6$<salt>$<hash>", c.stdin)
	}
	if again, err := sha512crypt.Crypt(plain, hash); err != nil || again != hash {
		t.Errorf("stdin hash %q does not verify the password (got %q, %v)", hash, again, err)
	}
}

// A plaintext password shaped like "$id$..." with a non-whitelisted id is
// not a crypt setting either: "$ecret$1" must be hashed in-process, not
// stored verbatim (tuna-os/fisherman#414).
func TestCreateUserComposeFsHashesDollarIdLookalikePassword(t *testing.T) {
	_, _, calls := fakeComposeFsUser(t)
	const plain = "$ecret$1"

	if err := CreateUser("sysroot-ignored", UserConfig{Username: "gina", Password: plain}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("want one chpasswd call, got %v", *calls)
	}
	c := (*calls)[0]
	hash, ok := strings.CutPrefix(strings.TrimSuffix(c.stdin, "\n"), "gina:")
	if !ok || !strings.HasPrefix(hash, "$6$") || strings.Contains(c.stdin, plain) {
		t.Fatalf("chpasswd stdin = %q; want gina:$6$<salt>$<hash>", c.stdin)
	}
	if again, err := sha512crypt.Crypt(plain, hash); err != nil || again != hash {
		t.Errorf("stdin hash %q does not verify the password (got %q, %v)", hash, again, err)
	}
}

// With no etc/group to check against, no group is dropped: useradd gets all of
// them and decides.
func TestCreateUserComposeFsKeepsGroupsWhenGroupFileMissing(t *testing.T) {
	fakeComposeFsUser(t)
	var useradd []string
	inner := runner.RunFn
	runner.RunFn = func(stdin io.Reader, name string, args ...string) error {
		if name == "useradd" {
			useradd = args
		}
		return inner(stdin, name, args...)
	}

	u := UserConfig{Username: "frank", Groups: []string{"wheel", "libvirt"}}
	if err := CreateUser("sysroot-ignored", u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if got := strings.Join(useradd, " "); !strings.Contains(got, "--groups wheel,libvirt ") {
		t.Errorf("useradd args = %q; want --groups wheel,libvirt", got)
	}
}

// accounts.Add needs etc/group, so an ostree install fails without it, before
// any account file is written.
func TestCreateUserOstreeFailsWhenGroupFileMissing(t *testing.T) {
	sysroot := t.TempDir()
	etc := filepath.Join(sysroot, "ostree", "deploy", "default", "deploy", "abc123.0", "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(etc, "passwd"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	origDeployFn := DeploymentDirFn
	defer func() { DeploymentDirFn = origDeployFn }()
	DeploymentDirFn = func(string) (string, error) { return filepath.Dir(etc), nil }
	origRunFn := runner.RunFn
	defer func() { runner.RunFn = origRunFn }()
	runner.RunFn = func(_ io.Reader, name string, args ...string) error {
		if name == "ls" {
			_, err := os.Stat(args[len(args)-1])
			return err
		}
		return nil
	}

	err := CreateUser(sysroot, UserConfig{Username: "ada", Groups: []string{"wheel"}})
	if err == nil || !strings.Contains(err.Error(), filepath.Join(etc, "group")) {
		t.Fatalf("CreateUser = %v; want an error that names etc/group", err)
	}
	if b, err := os.ReadFile(filepath.Join(etc, "passwd")); err != nil || len(b) != 0 {
		t.Errorf("passwd = %q, %v; want it untouched", b, err)
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// The target's useradd and chpasswd can fail in a chroot during the install:
// "chpasswd: cannot open /etc/passwd" (tuna-os/fisherman#627, yellowfin:niri).
// An ostree account is written into the deployment's files in-process.
func TestCreateUserOstreeWritesAccountWithoutChroot(t *testing.T) {
	sysroot := t.TempDir()
	deployDir := filepath.Join(sysroot, "ostree", "deploy", "default", "deploy", "abc123.0")
	etc := filepath.Join(deployDir, "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"passwd":  "root:x:0:0:root:/root:/bin/bash\n",
		"group":   "root:x:0:\nwheel:x:10:\ndialout:x:18:alice\n",
		"shadow":  "root:*:19000:0:99999:7:::\n",
		"gshadow": "root:::\nwheel:::\ndialout:::alice\n",
	} {
		if err := os.WriteFile(filepath.Join(etc, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	origDeployFn := DeploymentDirFn
	defer func() { DeploymentDirFn = origDeployFn }()
	DeploymentDirFn = func(string) (string, error) { return deployDir, nil }

	origRunFn := runner.RunFn
	defer func() { runner.RunFn = origRunFn }()
	runner.RunFn = func(_ io.Reader, name string, args ...string) error {
		switch name {
		case "ls":
			_, err := os.Stat(args[len(args)-1])
			return err
		case "chroot", "useradd", "chpasswd":
			t.Errorf("ostree account must be written in-process: %s %v", name, args)
		}
		return nil
	}

	const plain = "hunter2-plaintext"
	u := UserConfig{Username: "ada", Fullname: "Ada L", Password: plain,
		Groups: []string{"wheel", "libvirt", "dialout", "wheel"}}
	if err := CreateUser(sysroot, u); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(etc, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for file, wants := range map[string][]string{
		"passwd":  {"ada:x:1000:1000:Ada L:/home/ada:/bin/bash\n"},
		"group":   {"ada:x:1000:\n", "wheel:x:10:ada\n", "dialout:x:18:alice,ada\n"},
		"gshadow": {"ada:!::\n", "wheel:::ada\n", "dialout:::alice,ada\n"},
	} {
		for _, want := range wants {
			if got := read(file); !strings.Contains(got, want) {
				t.Errorf("%s lacks %q:\n%s", file, want, got)
			}
		}
	}
	var hash string
	for _, line := range strings.Split(read("shadow"), "\n") {
		if f := strings.Split(line, ":"); f[0] == "ada" {
			hash = f[1]
		}
	}
	if again, err := sha512crypt.Crypt(plain, hash); err != nil || again != hash {
		t.Errorf("shadow hash %q does not verify the password (%v)", hash, err)
	}
	if _, err := os.Stat(filepath.Join(etc, "tmpfiles.d", "fisherman-home-ada.conf")); err != nil {
		t.Errorf("tmpfiles snippet: %v", err)
	}
}

// A pre-hashed crypt setting goes into the ostree shadow file verbatim.
func TestCreateUserOstreeStoresPreHashedPassword(t *testing.T) {
	fx := t.TempDir()
	etc := filepath.Join(fx, "ostree", "deploy", "default", "deploy", "abc123.0", "etc")
	if err := os.MkdirAll(etc, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"passwd": "", "group": "", "shadow": ""} {
		if err := os.WriteFile(filepath.Join(etc, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	origDeployFn := DeploymentDirFn
	defer func() { DeploymentDirFn = origDeployFn }()
	DeploymentDirFn = func(string) (string, error) { return filepath.Dir(etc), nil }
	origRunFn := runner.RunFn
	defer func() { runner.RunFn = origRunFn }()
	runner.RunFn = func(_ io.Reader, name string, args ...string) error {
		if name == "ls" {
			_, err := os.Stat(args[len(args)-1])
			return err
		}
		return nil
	}

	const hashed = "$6$saltstring$svn8UoSVapNtMuq1ukKS4tPQd8iKwSMHWjl/O817G3uBnIFNjnQJuesI68u4OTLiBFdcbYEdFCoEOfaS35inz1"
	if err := CreateUser(fx, UserConfig{Username: "carol", Password: hashed}); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(etc, "shadow"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "carol:"+hashed+":") {
		t.Errorf("shadow = %q; want the setting verbatim", b)
	}
}
