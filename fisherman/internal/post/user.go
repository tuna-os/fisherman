package post

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tuna-os/fisherman/internal/accounts"
	"github.com/tuna-os/fisherman/internal/deploy"
	"github.com/tuna-os/fisherman/internal/runner"
	"github.com/tuna-os/fisherman/internal/sha512crypt"
)

// UserConfig describes a user account to create in the installed system.
type UserConfig struct {
	Username string
	Fullname string
	Password string
	Groups   []string // additional groups beyond the primary group
}

// CreateUser creates a user account inside the installed system rooted at sysroot.
//
// The account goes into the deployment's /etc/passwd, /etc/shadow and
// /etc/group (found via ResolveDeployment). The sysroot root itself does not
// contain these files.
//
// Returns nil if Username is empty (no-op).
func CreateUser(sysroot string, u UserConfig) error {
	if u.Username == "" {
		return nil
	}

	d, err := ResolveDeployment(sysroot)
	if err != nil {
		return err
	}
	// ostree: d.Root is the deployment. composefs-native: d.Root is the
	// writable deployment root (parent of the state/deploy/<hash>/etc dir).
	root := d.Root
	// useradd exits 6 when a --groups entry does not exist on the target
	// (e.g. libvirt on images without virt-manager), aborting the whole
	// install. Drop missing groups with a warning instead: the account is
	// created with the groups the image actually has.
	groups := filterExistingGroups(root, u.Groups)

	if d.Layout == deploy.ComposeFs {
		err = createComposeFsUser(root, u, groups)
	} else {
		err = createOstreeUser(root, u, groups)
	}
	if err != nil {
		return err
	}

	// No home directory is made here: /home is a link into /var, which the
	// booted system mounts from elsewhere. The first boot creates it.
	if err := writeHomeTmpfiles(root, u.Username); err != nil {
		return err
	}

	fmt.Printf("  created user %q in installed system\n", u.Username)
	return nil
}

// createOstreeUser writes the account into the deployment's /etc in-process.
// The target's useradd and chpasswd are not run: in a chroot during the
// install they can fail ("chpasswd: cannot open /etc/passwd",
// tuna-os/fisherman#627), and `useradd --root` from a booted host fails too
// (see accounts.Add).
func createOstreeUser(root string, u UserConfig, groups []string) error {
	if err := accounts.Add(root, u.Username, u.Fullname, "/bin/bash", groups); err != nil {
		return fmt.Errorf("adding user (%s): %w", root, err)
	}
	if u.Password == "" {
		return nil
	}
	// A pre-hashed crypt(3) setting is stored as it is.
	hash, err := sha512crypt.ShadowHash(u.Password)
	if err != nil {
		return fmt.Errorf("hashing password for %s: %w", u.Username, err)
	}
	return accounts.SetShadowHash(filepath.Join(root, "etc", "shadow"), u.Username, hash)
}

// createComposeFsUser runs the host's useradd and chpasswd with --root: a
// composefs deploy root holds only /etc state, so there is nothing to chroot
// into.
func createComposeFsUser(root string, u UserConfig, groups []string) error {
	// No --create-home: on a composefs-native deploy root, /home is a
	// symlink to a stateroot var that does not exist under --root, so useradd
	// --create-home cannot create the directory and exits 12 (dakota GH
	// matrix 20260724T2128). The passwd entry is written without it, and the
	// tmpfiles.d snippet CreateUser writes builds+labels /var/home/<user> from
	// /etc/skel on first boot.
	//
	// Leaving out --create-home is not enough: useradd also creates the home
	// when /etc/login.defs says CREATE_HOME yes. Gentoo ships that, with
	// /etc/default/useradd HOME=/var/home, so on guppy the call died with
	// "useradd: cannot create directory /var" (exit 12, tunaOS guppy:xfce
	// run 43562471545). --no-create-home overrides login.defs.
	args := []string{"--root", root, "--no-create-home", "--shell", "/bin/bash"}
	if u.Fullname != "" {
		args = append(args, "--comment", u.Fullname)
	}
	if len(groups) > 0 {
		args = append(args, "--groups", strings.Join(groups, ","))
	}
	args = append(args, u.Username)
	if err := runner.Run("useradd", args...); err != nil {
		return fmt.Errorf("useradd (--root %s): %w", root, err)
	}
	if u.Password == "" {
		return nil
	}
	// chpasswd without -e hashes through PAM (pam_chauthtok), and a composefs
	// deploy root holds no PAM modules, so it fails with "pam_chauthtok()
	// failed, error: Module is unknown" (projectbluefin/utah#1129). Hash here
	// instead (ShadowHash keeps a pre-hashed setting as it is) and hand
	// chpasswd the result with -e, which skips PAM entirely. The password goes
	// in on stdin so it does not appear in ps output.
	hash, err := sha512crypt.ShadowHash(u.Password)
	if err != nil {
		return fmt.Errorf("hashing password for %s: %w", u.Username, err)
	}
	input := fmt.Sprintf("%s:%s\n", u.Username, hash)
	if err := runner.RunWithStdin(bytes.NewBufferString(input), "chpasswd", "--root", root, "-e"); err != nil {
		return fmt.Errorf("chpasswd (%s): %w", root, err)
	}
	return nil
}

// filterExistingGroups drops groups absent from <root>/etc/group. When the
// group file cannot be read at all, nothing can be verified, so every group is
// kept rather than silently creating an account with no supplementary groups.
// Account creation then decides: on composefs, useradd gets all of them; on
// ostree, accounts.Add needs the same file and fails the install.
func filterExistingGroups(root string, groups []string) []string {
	if len(groups) == 0 {
		return groups
	}
	data, err := os.ReadFile(filepath.Join(root, "etc", "group"))
	if err != nil {
		return groups
	}
	present := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		if name, _, ok := strings.Cut(line, ":"); ok && name != "" {
			present[name] = true
		}
	}
	kept := make([]string, 0, len(groups))
	for _, g := range groups {
		if present[g] {
			kept = append(kept, g)
		} else {
			fmt.Printf("  warning: group %q not present on target, skipping\n", g)
		}
	}
	return kept
}

// writeHomeTmpfiles drops a tmpfiles.d snippet under <root>/etc/tmpfiles.d that
// makes the first boot create /var/home/<user> from /etc/skel if missing and
// restore ownership + SELinux labels under the live policy — offline useradd
// cannot label correctly, and on composefs-native it cannot create the home at
// all. /home -> var/home is a bootc invariant, so the runtime /var/home path is
// correct for both ostree and composefs deploys.
func writeHomeTmpfiles(root, username string) error {
	tmpfilesDir := filepath.Join(root, "etc", "tmpfiles.d")
	if err := os.MkdirAll(tmpfilesDir, 0o755); err != nil {
		return fmt.Errorf("mkdir tmpfiles.d: %w", err)
	}
	// Z mode "-": fix ownership and restore SELinux contexts recursively but
	// keep each file's own mode — 0700 here would mark every migrated document
	// executable.
	snippet := fmt.Sprintf(
		"C /var/home/%[1]s 0700 %[1]s %[1]s - /etc/skel\nZ /var/home/%[1]s - %[1]s %[1]s -\n",
		username)
	snippetPath := filepath.Join(tmpfilesDir, "fisherman-home-"+username+".conf")
	if err := os.WriteFile(snippetPath, []byte(snippet), 0o644); err != nil {
		return fmt.Errorf("writing home tmpfiles snippet: %w", err)
	}
	return nil
}
