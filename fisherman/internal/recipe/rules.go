package recipe

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/tuna-os/fisherman/internal/sha512crypt"
)

// This file is the one place the recipe rules live. Validate(), the install
// path and `fisherman validate --json` all run them, so a frontend that asks
// fisherman before it writes a recipe gets exactly the answer the install
// would give, before any disk is touched. docs/VALIDATE.md is the contract.

// Problem is one rule a recipe breaks.
//
// Field is the JSON path of the offending recipe field ("hostname",
// "user.username", "encryption.passphrase", "customMounts[0].fstype"), or ""
// when the recipe as a whole could not be read. Code is stable: frontends key
// their copy on it, so a code is never renamed or reused for another meaning
// (add a new one instead). Message is English for logs and CLI users; it may
// change.
type Problem struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Error makes a Problem usable as the error Validate returns.
func (p Problem) Error() string { return p.Message }

// Problem codes. See docs/VALIDATE.md for what each one means.
const (
	CodeRecipeUnreadable = "recipe_unreadable"
	CodeRecipeMalformed  = "recipe_malformed"
	// CodeRecipeUnknownField: a key the Recipe type does not have. See
	// UnknownFields.
	CodeRecipeUnknownField = "recipe_unknown_field"

	CodeDiskRequired = "disk_required"
	CodeDiskNotFound = "disk_not_found"

	CodeFilesystemUnsupported         = "filesystem_unsupported"
	CodeBtrfsSubvolumesRequireBtrfs   = "btrfs_subvolumes_require_btrfs"
	CodeComposeFsRequiresFsVerity     = "composefs_requires_fsverity"
	CodeCustomMountPartitionRequired  = "custom_mount_partition_required"
	CodeCustomMountPartitionNotFound  = "custom_mount_partition_not_found"
	CodeCustomMountFstypeUnsupported  = "custom_mount_fstype_unsupported"
	CodeCustomMountsNoRoot            = "custom_mounts_no_root"
	CodeVarDiskRequired               = "var_disk_required"
	CodeVarDiskNotFound               = "var_disk_not_found"
	CodeVarDiskSameAsDisk             = "var_disk_same_as_disk"
	CodeVarDiskUnsupportedComposeFs   = "var_disk_unsupported_composefs"
	CodeImageRequired                 = "image_required"
	CodeImageInvalid                  = "image_invalid"
	CodeTargetImgrefInvalid           = "target_imgref_invalid"
	CodeImageTypeUnsupported          = "image_type_unsupported"
	CodeBootloaderUnsupported         = "bootloader_unsupported"
	CodeEncryptionUnsupported         = "encryption_unsupported"
	CodeEncryptionUnsupportedOnZFS    = "encryption_unsupported_on_zfs"
	CodeEncryptionUnsupportedOnManual = "encryption_unsupported_on_manual_layout"
	CodeEncryptionPassphraseRequired  = "encryption_passphrase_required"
	CodeEncryptionTPMUnavailable      = "encryption_tpm_unavailable"
	CodeHostnameRequired              = "hostname_required"
	CodeHostnameTooLong               = "hostname_too_long"
	CodeHostnameLabelEmpty            = "hostname_label_empty"
	CodeHostnameLabelTooLong          = "hostname_label_too_long"
	CodeHostnameInvalidChar           = "hostname_invalid_char"
	CodeHostnameLabelHyphen           = "hostname_label_hyphen"
	CodeUsernameTooLong               = "username_too_long"
	CodeUsernameInvalidStart          = "username_invalid_start"
	CodeUsernameInvalidChar           = "username_invalid_char"
	CodeUsernameReserved              = "username_reserved"
	CodeFullnameInvalid               = "fullname_invalid"
	CodePasswordInvalid               = "password_invalid"
	CodePassphraseInvalid             = "encryption_passphrase_invalid"
	CodeDistroIDInvalid               = "distro_id_invalid"
	CodeBrewTapInvalid                = "brew_tap_invalid"
	CodeCustomMountTargetInvalid      = "custom_mount_target_invalid"
	CodeTargetMountInvalid            = "target_mount_invalid"
	CodeFlatpakVarPathInvalid         = "flatpak_var_path_invalid"

	// Target eligibility (CheckTarget). The reason part is probe's
	// excluded_reason / unmet identifier.
	CodeDiskUnverified      = "disk_unverified"
	CodeDiskNotDisk         = "disk_not_disk"
	CodeDiskBootDisk        = "disk_boot_disk"
	CodeDiskReadOnly        = "disk_read_only"
	CodeDiskTooSmall        = "disk_too_small"
	CodeFirmwareNotUEFI     = "firmware_not_uefi"
	CodeVarDiskUnverified   = "var_disk_unverified"
	CodeVarDiskNotDisk      = "var_disk_not_disk"
	CodeVarDiskBootDisk     = "var_disk_boot_disk"
	CodeVarDiskReadOnly     = "var_disk_read_only"
	CodeOverrideUnsupported = "override_unsupported"
	// CodeDiskIdentityInvalid: diskIdentity sets no field, a negative
	// size, or is given with customMounts (which names no disk).
	CodeDiskIdentityInvalid = "disk_identity_invalid"
	// CodeDiskIdentityMismatch: the device `disk` names no longer has the
	// serial, WWN or size the recipe's diskIdentity holds. Full mode only.
	CodeDiskIdentityMismatch = "disk_identity_mismatch"
	// CodePlanBindingInvalid: planBinding.digest is not a sha256 digest.
	CodePlanBindingInvalid = "plan_binding_invalid"
	// CodePlanStale: the plan of the recipe on this machine now is not the
	// plan planBinding.digest names (the one the user confirmed). Full mode
	// and the install only.
	CodePlanStale = "plan_stale"

	CodeLocaleInvalid          = "locale_invalid"
	CodeKeyboardLayoutRequired = "keyboard_layout_required"
	CodeKeyboardLayoutInvalid  = "keyboard_layout_invalid"
	CodeKeyboardVariantInvalid = "keyboard_variant_invalid"
	CodeKeyboardModelInvalid   = "keyboard_model_invalid"
	CodeTimezoneInvalid        = "timezone_invalid"

	// CodeZFSExperimental: filesystem "zfs" without "zfs" in `experimental`.
	CodeZFSExperimental = "zfs_experimental"
	// CodeExperimentalUnsupported: an `experimental` entry fisherman does
	// not know.
	CodeExperimentalUnsupported = "experimental_unsupported"

	CodeAdditionalImageStoreInvalid  = "additional_image_store_invalid"
	CodeAdditionalImageStoreNotFound = "additional_image_store_not_found"
	CodeZFSPoolNameInvalid           = "zfs_pool_name_invalid"
	CodeLuksMapperNameInvalid        = "luks_mapper_name_invalid"

	CodeUnifiedStorageUnsupported = "unified_storage_unsupported"

	CodeCustomMountsNoESP  = "custom_mounts_no_esp"
	CodeCustomMountsNoBoot = "custom_mounts_no_boot"

	// A separate /var disk is not encrypted, and a data mount of a manual
	// layout must be one the installed system can mount again (#406, #372).
	CodeVarDiskEncryptionUnsupported  = "var_disk_encryption_unsupported"
	CodeCustomMountTargetDuplicate    = "custom_mount_target_duplicate"
	CodeCustomMountPartitionDuplicate = "custom_mount_partition_duplicate"
	CodeCustomMountNotPersistable     = "custom_mount_not_persistable"
	// CodeKeptFilesystemUnusable is install-only: it needs blkid, so root.
	CodeKeptFilesystemUnusable = "kept_filesystem_unusable"

	// Install-only: reported in the install's error event, not by validate,
	// which needs no root and does not look for host tools.
	CodeNotRoot               = "not_root"
	CodeHostToolMissing       = "host_tool_missing"
	CodeInstallAlreadyRunning = "install_already_running"
	// CodeSelinuxWorkaroundUnavailable: the install needs the SELinux label
	// workaround (the target disables SELinux, the host enforces it) and
	// the host cannot build it.
	CodeSelinuxWorkaroundUnavailable = "selinux_workaround_unavailable"

	// Install-only: the image source check before the first disk step
	// (install.CheckImage). It reads the registry or local
	// containers-storage, which validate does not.
	CodeImageNotFound           = "image_not_found"
	CodeImageSourceUnauthorized = "image_source_unauthorized"
	CodeImageSourceUnreachable  = "image_source_unreachable"
	CodeImageInspectFailed      = "image_inspect_failed"
	CodeImageInspectMalformed   = "image_inspect_malformed"
	CodeImagePlatformMismatch   = "image_platform_mismatch"
	CodeImageNotBootc           = "image_not_bootc"
)

// Filesystems is the set of root filesystems the auto-partition path can
// create (disk.FormatRoot and the ZFS path), in the order frontends offer
// them. A manual layout uses customMounts[].fstype instead.
var Filesystems = []string{"xfs", "ext4", "btrfs", "zfs"}

// EncryptionChoice describes one encryption.type value. EncryptionChoices is
// the single table the encryption.type enum, the passphrase rule, the TPM
// rule and data/encryption-choices.json all come from.
type EncryptionChoice struct {
	// Type is the encryption.type value written into the recipe.
	Type string `json:"type"`
	// Encrypted: the root is a LUKS2 volume.
	Encrypted bool `json:"encrypted"`
	// NeedsPassphrase: encryption.passphrase must be non-empty.
	NeedsPassphrase bool `json:"needs_passphrase"`
	// NeedsTPM2: a usable TPM 2.0 is required (probe's tpm.usable); offer
	// the choice only when it is true.
	NeedsTPM2 bool `json:"needs_tpm2"`
	// CopyKey is the branding copy-key stem: the label is CopyKey+"_label",
	// the description CopyKey+"_description" (bootc-installer
	// shared/branding/README.md, "Encryption choices").
	CopyKey string `json:"copy_key"`
}

// EncryptionChoices lists every encryption.type fisherman accepts, in the
// order frontends offer them. An empty type means "none".
var EncryptionChoices = []EncryptionChoice{
	{Type: "none", CopyKey: "encryption_none"},
	{Type: "luks-passphrase", Encrypted: true, NeedsPassphrase: true, CopyKey: "encryption_luks_passphrase"},
	{Type: "tpm2-luks", Encrypted: true, NeedsTPM2: true, CopyKey: "encryption_tpm2_luks"},
	{Type: "tpm2-luks-passphrase", Encrypted: true, NeedsPassphrase: true, NeedsTPM2: true, CopyKey: "encryption_tpm2_luks_passphrase"},
}

// LookupEncryption returns the choice for an encryption.type ("" is "none").
func LookupEncryption(t string) (EncryptionChoice, bool) {
	if t == "" {
		t = "none"
	}
	for _, c := range EncryptionChoices {
		if c.Type == t {
			return c, true
		}
	}
	return EncryptionChoice{}, false
}

// IsEncrypted reports whether t is a known type that encrypts the root.
func IsEncrypted(t string) bool {
	c, ok := LookupEncryption(t)
	return ok && c.Encrypted
}

// NeedsTPM2 reports whether t is a known type that enrols a TPM 2.0.
func NeedsTPM2(t string) bool {
	c, ok := LookupEncryption(t)
	return ok && c.NeedsTPM2
}

// Hostname limits. The kernel holds at most HOST_NAME_MAX (64) bytes, and
// systemd's hostname_is_valid() applies the same bound to /etc/hostname;
// each dot-separated label is an RFC 1123 label of at most 63 characters.
const (
	HostnameMaxLen      = 64
	HostnameLabelMaxLen = 63
)

// CheckHostname applies the hostname rule: required; at most 64 characters;
// one or more dot-separated RFC 1123 labels, each 1-63 characters of ASCII
// letters, digits and hyphens that neither starts nor ends with a hyphen.
func CheckHostname(h string) []Problem {
	const f = "hostname"
	if h == "" {
		return []Problem{{f, CodeHostnameRequired, "hostname is required"}}
	}
	if len(h) > HostnameMaxLen {
		return []Problem{{f, CodeHostnameTooLong,
			fmt.Sprintf("hostname is %d characters; the maximum is %d", len(h), HostnameMaxLen)}}
	}
	for _, r := range h {
		if r != '.' && r != '-' && !isASCIIAlnum(r) {
			return []Problem{{f, CodeHostnameInvalidChar,
				fmt.Sprintf("hostname %q contains %q; use only letters, digits, hyphens and dots", h, r)}}
		}
	}
	for _, label := range strings.Split(h, ".") {
		switch {
		case label == "":
			return []Problem{{f, CodeHostnameLabelEmpty,
				fmt.Sprintf("hostname %q has an empty label (a leading, trailing or doubled dot)", h)}}
		case len(label) > HostnameLabelMaxLen:
			return []Problem{{f, CodeHostnameLabelTooLong,
				fmt.Sprintf("hostname label %q is %d characters; the maximum is %d", label, len(label), HostnameLabelMaxLen)}}
		case label[0] == '-' || label[len(label)-1] == '-':
			return []Problem{{f, CodeHostnameLabelHyphen,
				fmt.Sprintf("hostname label %q starts or ends with a hyphen", label)}}
		}
	}
	return nil
}

// UsernameMaxLen is shadow-utils' limit on Linux (the utmp ut_user field).
const UsernameMaxLen = 32

// ReservedUsernames are names useradd refuses on the images fisherman
// installs, because the target already has a user or group by that name
// (useradd also creates a same-named group, so a group name collides too).
// It covers the base passwd/group of Fedora, EL and Debian, the system
// accounts systemd and common desktop services create, and the groups
// frontends add the first user to. It cannot be exhaustive for every image;
// it exists so the common collisions fail before partitioning instead of in
// the configure step, after the OS is on disk. Names starting with
// "systemd-" are reserved as a prefix.
var ReservedUsernames = []string{
	// base passwd/group
	"root", "bin", "daemon", "adm", "lp", "sync", "shutdown", "halt", "mail",
	"operator", "games", "ftp", "nobody", "nogroup", "sys", "tty", "disk",
	"mem", "kmem", "wheel", "cdrom", "dialout", "floppy", "tape", "video",
	"audio", "input", "kvm", "render", "sgx", "utmp", "lock", "users",
	"man", "uucp", "news", "proxy", "backup", "list", "irc", "src", "shadow",
	"staff", "sudo", "plugdev", "netdev", "www-data", "ssh_keys",
	// service accounts on desktop images
	"dbus", "polkitd", "tss", "chrony", "avahi", "rtkit", "pipewire",
	"geoclue", "colord", "gdm", "sddm", "flatpak", "sshd", "rpc", "rpcuser",
	"dnsmasq", "unbound", "usbmuxd", "nm-openvpn", "nm-openconnect", "qemu",
	"saslauth", "setroubleshoot", "sssd", "gnome-initial-setup", "brlapi",
	"printadmin", "openvpn", "lightdm", "messagebus",
	// groups frontends add the first user to
	"docker", "incus-admin", "libvirt",
}

// CheckUsername applies the user.username rule. Empty is valid (it skips
// user creation). Otherwise it is what useradd accepts on every target
// image: 1-32 characters, a lowercase letter or underscore first, then
// lowercase letters, digits, underscores and hyphens, and not a name the
// image already has (ReservedUsernames, or the "systemd-" prefix).
func CheckUsername(u string) []Problem {
	const f = "user.username"
	if u == "" {
		return nil
	}
	if len(u) > UsernameMaxLen {
		return []Problem{{f, CodeUsernameTooLong,
			fmt.Sprintf("username is %d characters; the maximum is %d", len(u), UsernameMaxLen)}}
	}
	if c := rune(u[0]); !isLower(c) && c != '_' {
		return []Problem{{f, CodeUsernameInvalidStart,
			fmt.Sprintf("username %q must start with a lowercase letter or an underscore", u)}}
	}
	for _, r := range u {
		if !isLower(r) && !isDigit(r) && r != '_' && r != '-' {
			return []Problem{{f, CodeUsernameInvalidChar,
				fmt.Sprintf("username %q contains %q; use only lowercase letters, digits, underscores and hyphens", u, r)}}
		}
	}
	if strings.HasPrefix(u, "systemd-") || contains(ReservedUsernames, u) {
		return []Problem{{f, CodeUsernameReserved,
			fmt.Sprintf("username %q is already a system user or group on the target", u)}}
	}
	return nil
}

// hasControl reports whether s contains an ASCII or Unicode control character
// (newline, carriage return, NUL, ...). Anything reaching the account files,
// useradd, chpasswd or the LUKS unlock prompt must be free of them: a newline
// in a password adds a second user:password line to chpasswd's stdin (composefs
// targets), and a control character in a passphrase cannot be typed at the
// boot prompt.
func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

// CheckFullname applies the user.fullname rule. Empty is valid (no comment is
// set); otherwise no ":" (the passwd field separator, which account creation
// rejects after the OS is already deployed) and no control characters.
func CheckFullname(f string) []Problem {
	if f == "" {
		return nil
	}
	if strings.Contains(f, ":") || hasControl(f) {
		return []Problem{{"user.fullname", CodeFullnameInvalid,
			fmt.Sprintf("fullname must not contain %q or control characters, got %q", ":", f)}}
	}
	return nil
}

// CheckPassword applies the user.password rule. Empty is valid (no password is
// set); otherwise no control characters (on a composefs target a newline would
// inject a second chpasswd line and set another account's password), and a
// leading "$" is only accepted as a complete pre-hashed crypt setting with a
// whitelisted scheme id: other "$..." text is not taken for a setting.
func CheckPassword(pw string) []Problem {
	if pw == "" {
		return nil
	}
	if hasControl(pw) {
		return []Problem{{"user.password", CodePasswordInvalid,
			"password must not contain control characters"}}
	}
	if strings.HasPrefix(pw, "$") && !sha512crypt.IsHashSetting(pw) {
		return []Problem{{"user.password", CodePasswordInvalid,
			"a password starting with \"$\" must be a complete pre-hashed crypt setting (e.g. \"$6$salt$hash\"); otherwise change the first character"}}
	}
	return nil
}

// CheckPassphraseControl applies the control-character rule to an LUKS
// passphrase: it must be typeable at the boot unlock prompt.
func CheckPassphraseControl(field, pw string) []Problem {
	if hasControl(pw) {
		return []Problem{{field, CodePassphraseInvalid,
			fmt.Sprintf("%s must not contain control characters", field)}}
	}
	return nil
}

// distroIDPattern and brewTapPattern bound two recipe strings the install
// writes into generated files: distroID names /etc/<distroID>/oem/, the
// <distroID>-oem-setup.service unit, its preset and the GRUB fallback
// entry; brewTap is interpolated into the OEM setup shell script as
// `brew tap <brewTap>`. Anything outside these sets (a "/" or "..", a
// newline, a shell metacharacter, a leading "-") would let a recipe write
// outside those paths, inject unit directives or run commands as root.
var (
	distroIDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	brewTapPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// CheckDistroID applies the distroID rule. Empty is valid (the install uses
// "bootc"); otherwise 1-63 characters, a lowercase letter first, then
// lowercase letters, digits and hyphens.
func CheckDistroID(id string) []Problem {
	if id == "" || distroIDPattern.MatchString(id) {
		return nil
	}
	return []Problem{{"distroID", CodeDistroIDInvalid,
		fmt.Sprintf("distroID must start with a lowercase letter and contain only lowercase letters, digits and hyphens (at most 63 characters), got %q", id)}}
}

// CheckBrewTap applies the brewTap rule. Empty is valid (no tap is added);
// otherwise an owner/name pair, each part starting with a letter or digit
// and containing only letters, digits, ".", "_" and "-".
func CheckBrewTap(tap string) []Problem {
	if tap == "" || brewTapPattern.MatchString(tap) {
		return nil
	}
	return []Problem{{"brewTap", CodeBrewTapInvalid,
		fmt.Sprintf("brewTap must be an owner/name pair of letters, digits, \".\", \"_\" and \"-\", got %q", tap)}}
}

// CheckFilesystem applies the auto-layout filesystem rule.
func CheckFilesystem(fs string) []Problem {
	if contains(Filesystems, fs) {
		return nil
	}
	return []Problem{{"filesystem", CodeFilesystemUnsupported,
		fmt.Sprintf("filesystem must be \"xfs\", \"ext4\", \"btrfs\", or \"zfs\", got %q", fs)}}
}

// CheckEncryption applies the encryption.type enum and the passphrase rule.
func CheckEncryption(e Encryption) []Problem {
	c, ok := LookupEncryption(e.Type)
	if !ok {
		return []Problem{{"encryption.type", CodeEncryptionUnsupported,
			"encryption.type must be \"none\", \"luks-passphrase\", \"tpm2-luks\", or \"tpm2-luks-passphrase\""}}
	}
	if c.NeedsPassphrase && e.Passphrase == "" {
		return []Problem{{"encryption.passphrase", CodeEncryptionPassphraseRequired,
			fmt.Sprintf("encryption.passphrase required for %s", e.Type)}}
	}
	if c.NeedsPassphrase {
		if ps := CheckPassphraseControl("encryption.passphrase", e.Passphrase); ps != nil {
			return ps
		}
	}
	return nil
}

// CheckLayoutCombos applies the auto-layout rules that tie the filesystem to
// other fields: btrfsSubvolumes needs btrfs, composefs needs fs-verity (not
// XFS), and ZFS cannot be LUKS-encrypted.
func CheckLayoutCombos(r *Recipe) []Problem {
	var ps []Problem
	if r.BtrfsSubvolumes && r.Filesystem != "btrfs" {
		ps = append(ps, Problem{"btrfsSubvolumes", CodeBtrfsSubvolumesRequireBtrfs,
			"btrfsSubvolumes requires filesystem=btrfs"})
	}
	if r.ComposeFsBackend && r.Filesystem == "xfs" {
		ps = append(ps, Problem{"composeFsBackend", CodeComposeFsRequiresFsVerity,
			"composefs-backend requires fs-verity, which XFS does not support; use ext4 or btrfs instead"})
	}
	if r.Filesystem == "zfs" && IsEncrypted(r.Encryption.Type) {
		ps = append(ps, Problem{"encryption.type", CodeEncryptionUnsupportedOnZFS,
			"ZFS filesystem does not support LUKS encryption in this version"})
	}
	return ps
}

// CheckUnifiedStorage applies the unifiedStorage rule: an explicit true is
// refused. The field asks for bootc's --experimental-unified-storage, which
// fisherman does not pass: it runs bootc inside `podman run --privileged`,
// where bootc's unified storage does not resolve (install.Options has the
// detail). A recipe that set true used to install without what it asked
// for, and report success. false and absent are unchanged.
//
// It is not composeFsBackend, and it is not additionalImageStores; those
// are separate features and are supported. Do not turn this rule off
// because a bootc version or its help text changed: the flag needs a tested
// storage profile first.
func CheckUnifiedStorage(unified bool) []Problem {
	if !unified {
		return nil
	}
	return []Problem{{"unifiedStorage", CodeUnifiedStorageUnsupported,
		"unifiedStorage is not supported: fisherman does not pass bootc's --experimental-unified-storage, " +
			"so the install would complete without it; set it to false or leave it out"}}
}

// CheckVarDiskBackend applies the varDisk backend rule: a separate /var disk
// is refused on a composefs-native target, which is composeFsBackend or
// filesystem=zfs (the install forces composefs for zfs). On those targets
// the initramfs (composefs-setup-root) bind-mounts the deployment's
// state/os/default/var over /var, so the fstab /var entry never takes effect
// and the disk is formatted but unused. Refusing here stops the install
// before it partitions or formats either disk (#252).
func CheckVarDiskBackend(r *Recipe) []Problem {
	if r.VarDisk == nil || (!r.ComposeFsBackend && r.Filesystem != "zfs") {
		return nil
	}
	return []Problem{{"varDisk", CodeVarDiskUnsupportedComposeFs,
		"varDisk is not supported on composefs-native targets (composeFsBackend or filesystem=zfs): " +
			"the initramfs mounts the deployment's own /var, so the separate disk would not be used " +
			"(see https://github.com/tuna-os/fisherman/issues/252)"}}
}

// CheckVarDiskEncryption applies the varDisk encryption rule: fisherman has
// no LUKS step for the /var disk, so with an encrypted root it would stay
// plain text. On bootc /var holds /var/home: every user file would be
// readable from the disk while the recipe asked for encryption. Fail closed,
// like encryption_unsupported_on_manual_layout (#406).
func CheckVarDiskEncryption(r *Recipe) []Problem {
	if r.VarDisk == nil || !IsEncrypted(r.Encryption.Type) {
		return nil
	}
	return []Problem{{"varDisk", CodeVarDiskEncryptionUnsupported,
		fmt.Sprintf("varDisk is not supported with encryption %q: fisherman does not encrypt the /var disk, "+
			"so /var (and /var/home on it) would be stored in plain text beside an encrypted root", r.Encryption.Type)}}
}

// CheckImageType applies the imageType rule.
func CheckImageType(t string) []Problem {
	switch t {
	case "", "bootc":
		return nil
	case "ostree":
		return []Problem{{"imageType", CodeImageTypeUnsupported,
			"imageType \"ostree\" is not yet supported; only \"bootc\" is implemented"}}
	default:
		return []Problem{{"imageType", CodeImageTypeUnsupported,
			fmt.Sprintf("imageType must be \"bootc\" (or empty), got %q", t)}}
	}
}

// CheckImageRefs applies the reference syntax rule to image and
// targetImgref: an empty value is not judged here (ValidateImage and the
// sourceReuse rules decide whether one is needed); any other value has no
// whitespace or control character and does not start with "-". image is an
// argument of skopeo, podman and bootc, and targetImgref of bootc's
// --target-imgref; both are read after the disk is partitioned, so a
// newline, a space or a leading "-" (read as a flag) failed the install
// with the disk already wiped (#414). With sourceReuse the sourceReuse
// rules judge both fields instead: image must be empty, and targetImgref
// has the stricter checkReuseUpdateRef.
func CheckImageRefs(r *Recipe) []Problem {
	if r.SourceReuse != nil {
		return nil
	}
	var ps []Problem
	if r.Image != "" && !refSyntaxOK(r.Image) {
		ps = append(ps, Problem{"image", CodeImageInvalid,
			fmt.Sprintf("image must be an image reference without spaces or control characters, not starting with \"-\", got %q", r.Image)})
	}
	if r.TargetImgref != "" && !refSyntaxOK(r.TargetImgref) {
		ps = append(ps, Problem{"targetImgref", CodeTargetImgrefInvalid,
			fmt.Sprintf("targetImgref must be an image reference without spaces or control characters, not starting with \"-\", got %q", r.TargetImgref)})
	}
	return ps
}

func refSyntaxOK(ref string) bool {
	if strings.HasPrefix(ref, "-") {
		return false
	}
	for _, c := range ref {
		if unicode.IsSpace(c) || unicode.IsControl(c) {
			return false
		}
	}
	return true
}

// CheckBootloader applies the bootloader rule.
func CheckBootloader(b string) []Problem {
	switch b {
	case "", "grub2", "systemd":
		return nil
	default:
		return []Problem{{"bootloader", CodeBootloaderUnsupported,
			fmt.Sprintf("bootloader must be \"grub2\" or \"systemd\", got %q", b)}}
	}
}

// CheckTPM applies the TPM rule: a tpm2-* encryption type needs a usable
// TPM 2.0 on this machine. tpm2Usable is the probe's tpm.usable. It is a
// separate check because it reads the machine, not the recipe; the install
// path and `validate` run it, `validate --partial` does not.
func (r *Recipe) CheckTPM(tpm2Usable bool) []Problem {
	if r.IsManualLayout() || !r.HasTPM2() || tpm2Usable {
		return nil
	}
	return []Problem{{"encryption.type", CodeEncryptionTPMUnavailable,
		fmt.Sprintf("encryption %q needs a TPM 2.0, and this machine has none usable", r.Encryption.Type)}}
}

// The three path rules below exist because each path is used by root, before
// or during disk work, by joining it to a host directory (#333):
//
//   - customMounts[].target is appended to targetMount, so "/../../etc"
//     would make fisherman mkdir and mount a partition over the host's /etc,
//     and a relative "etc" would land beside the target ("/mnt/fisherman-targetetc").
//   - targetMount is where the root filesystem is mounted and every
//     post-install write goes, so "/" would mount it over the running host.
//   - flatpakVarPath is joined under the installed root for the flatpak
//     copy, so "../../etc" would send that copy outside the target.
//
// They reject ".." components rather than every non-canonical spelling, so a
// recipe that was valid before (a trailing slash, say) still is.

// hasDotDot reports whether any "/"-separated component of p is "..".
func hasDotDot(p string) bool {
	for _, c := range strings.Split(p, "/") {
		if c == ".." {
			return true
		}
	}
	return false
}

// CheckCustomMountTarget applies the customMounts[i].target rule: "" and
// "swap" are the documented special values; anything else is an absolute
// path inside the target with no ".." component.
func CheckCustomMountTarget(i int, target string) []Problem {
	if target == "" || target == "swap" {
		return nil
	}
	if strings.HasPrefix(target, "/") && !hasDotDot(target) {
		return nil
	}
	return []Problem{{fmt.Sprintf("customMounts[%d].target", i), CodeCustomMountTargetInvalid,
		fmt.Sprintf("customMounts[%d]: target must be \"swap\" or an absolute path without \"..\" components, got %q", i, target)}}
}

// CheckCustomMountsLayout applies the rules a manual layout must meet as a
// whole, beyond "one entry targets /" (which Problems reports itself):
//
//   - An entry targets /boot/efi. fisherman installs UEFI boot loaders only;
//     bootc writes the loader to the ESP mounted there, and the install
//     reads that entry to find the EFI boot entry afterwards. Without it
//     bootc fails after the root is formatted, or installs a disk that
//     cannot boot.
//   - For GRUB (bootloader "" or "grub2") with an XFS root, an entry targets
//     /boot and is not XFS itself. GRUB cannot read modern XFS features
//     (nrext64, exchange, rmapbt), which is why the auto layout always
//     makes an ext4 /boot (the AGENTS.md invariant). systemd-boot reads the
//     kernel from the ESP and needs no /boot.
//
// The fstype of a partition kept as it is ("unformatted" or "") is not
// known here, so only a declared "xfs" counts.
func CheckCustomMountsLayout(r *Recipe) []Problem {
	var root, boot *CustomMount
	hasESP := false
	for i := range r.CustomMounts {
		switch filepath.Clean(r.CustomMounts[i].Target) {
		case "/":
			if r.CustomMounts[i].Target != "" {
				root = &r.CustomMounts[i]
			}
		case "/boot":
			boot = &r.CustomMounts[i]
		case "/boot/efi":
			hasESP = true
		}
	}
	var ps []Problem
	if !hasESP {
		ps = append(ps, Problem{"customMounts", CodeCustomMountsNoESP,
			"customMounts: no EFI system partition (target /boot/efi) specified"})
	}
	grub := r.Bootloader == "" || r.Bootloader == "grub2"
	if grub && root != nil && root.Fstype == "xfs" && (boot == nil || boot.Fstype == "xfs") {
		ps = append(ps, Problem{"customMounts", CodeCustomMountsNoBoot,
			"customMounts: GRUB cannot read an XFS root; add a separate /boot partition that is not XFS (ext4), or use bootloader \"systemd\""})
	}
	return ps
}

// CheckTargetMount applies the targetMount rule. Empty is valid (the default,
// /mnt/fisherman-target); otherwise an absolute path with no ".." component
// that is not the host root.
func CheckTargetMount(p string) []Problem {
	if p == "" {
		return nil
	}
	if strings.HasPrefix(p, "/") && !hasDotDot(p) && filepath.Clean(p) != "/" {
		return nil
	}
	return []Problem{{"targetMount", CodeTargetMountInvalid,
		fmt.Sprintf("targetMount must be an absolute path other than / without \"..\" components, got %q", p)}}
}

// CheckFlatpakVarPath applies the flatpakVarPath rule. Empty is valid
// (auto-detect); otherwise a path under the installed root with no ".."
// component.
func CheckFlatpakVarPath(p string) []Problem {
	if p == "" || !hasDotDot(p) {
		return nil
	}
	return []Problem{{"flatpakVarPath", CodeFlatpakVarPathInvalid,
		fmt.Sprintf("flatpakVarPath must stay inside the installed root (no \"..\" components), got %q", p)}}
}

// CheckAdditionalImageStores applies the additionalImageStores syntax rule:
// every entry is an absolute path with no ".." component, no ":" or ","
// and no control character. Each store is bind-mounted into the bootc
// container as `-v <store>:<store>:ro` and listed in a generated
// storage.conf, so a relative path, or one with ":", fails `podman run`
// after the disk is partitioned. Whether the directory exists is a host
// fact: the CLI checks it (additional_image_store_not_found).
func CheckAdditionalImageStores(stores []string) []Problem {
	var ps []Problem
	for i, store := range stores {
		bad := !strings.HasPrefix(store, "/") || hasDotDot(store) || strings.ContainsAny(store, ":,")
		for _, r := range store {
			bad = bad || unicode.IsControl(r)
		}
		if bad {
			ps = append(ps, Problem{fmt.Sprintf("additionalImageStores[%d]", i), CodeAdditionalImageStoreInvalid,
				fmt.Sprintf("additionalImageStores[%d] must be an absolute path without \"..\", \":\", \",\" or control characters, got %q", i, store)})
		}
	}
	return ps
}

// zfsPoolNamePattern is the subset of zpool(8)'s naming rule fisherman
// accepts: a letter first, then letters, digits, "_", "-" and ".". zpool
// also allows ":" and " ", which are left out because the name goes into a
// kernel command line (root=zfs:<pool>/…) and dataset paths. The name is an
// argument of `zpool create`; "-f" would be read as a flag.
var zfsPoolNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,62}$`)

// zfsReservedPoolPrefixes are names zpool refuses: vdev type keywords, and
// "c[0-9]" (a Solaris disk name).
var zfsReservedPoolPrefixes = []string{"mirror", "raidz", "draid", "spare"}

// CheckZFSPoolName applies the zfsPoolName rule. Empty is valid (the install
// uses "rpool").
func CheckZFSPoolName(name string) []Problem {
	if name == "" {
		return nil
	}
	ok := zfsPoolNamePattern.MatchString(name) && name != "log"
	for _, prefix := range zfsReservedPoolPrefixes {
		ok = ok && !strings.HasPrefix(name, prefix)
	}
	if ok && len(name) >= 2 && name[0] == 'c' && isDigit(rune(name[1])) {
		ok = false
	}
	if ok {
		return nil
	}
	return []Problem{{"zfsPoolName", CodeZFSPoolNameInvalid,
		fmt.Sprintf("zfsPoolName must start with a letter, contain only letters, digits, \"_\", \"-\" and \".\" (at most 63 characters), "+
			"and not be a name zpool reserves (mirror*, raidz*, draid*, spare*, log, c0-c9…), got %q", name)}}
}

// luksMapperNamePattern bounds the device-mapper name: it becomes the node
// /dev/mapper/<name> and the rd.luks.name=<uuid>=<name> kernel argument, so
// it has no "/", no space and no leading "." or "-" ("../sda" would point
// the install at another device node).
var luksMapperNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+-]{0,62}$`)

// CheckLuksMapperName applies the luksMapperName rule. Empty is valid (the
// install uses "fisherman-root"). "control" is the device-mapper control
// node.
func CheckLuksMapperName(name string) []Problem {
	if name == "" || (luksMapperNamePattern.MatchString(name) && name != "control") {
		return nil
	}
	return []Problem{{"luksMapperName", CodeLuksMapperNameInvalid,
		fmt.Sprintf("luksMapperName must start with a letter or digit and contain only letters, digits, \"_\", \".\", \"+\" and \"-\" "+
			"(at most 63 characters), got %q", name)}}
}

// CheckOverride applies the override rule: every entry is one of Overrides.
// An unknown entry is refused rather than ignored, for the reason unknown
// keys are: the caller believes it switched a check off.
func CheckOverride(override []string) []Problem {
	for i, o := range override {
		if !contains(Overrides, o) {
			return []Problem{{fmt.Sprintf("override[%d]", i), CodeOverrideUnsupported,
				fmt.Sprintf("override accepts only \"too_small\" and \"uefi\", got %q", o)}}
		}
	}
	return nil
}

// CheckExperimental applies the experimental rule: every entry is one of
// Experimentals. An unknown entry is refused, as an unknown override is: the
// caller believes it accepted something.
func CheckExperimental(experimental []string) []Problem {
	for i, e := range experimental {
		if !contains(Experimentals, e) {
			return []Problem{{fmt.Sprintf("experimental[%d]", i), CodeExperimentalUnsupported,
				fmt.Sprintf("experimental accepts only %s, got %q", quoteList(Experimentals), e)}}
		}
	}
	return nil
}

// CheckExperimentalFilesystem refuses filesystem "zfs" unless the recipe
// opts in with "experimental": ["zfs"]. The ZFS path has no VM test: no
// matrix entry installs it and boots the result (tuna-os/fisherman#413).
// The opt-in is the caller's statement that it knows.
func CheckExperimentalFilesystem(r *Recipe) []Problem {
	if r.IsZFS() && !r.AcceptsExperimental(ExperimentalZFS) {
		return []Problem{{"filesystem", CodeZFSExperimental,
			"filesystem \"zfs\" is experimental: no VM test installs and boots it. " +
				"Add \"experimental\": [\"zfs\"] to the recipe to accept that, or use xfs, ext4 or btrfs"}}
	}
	return nil
}

// Locale, keyboard and time zone are written as root into /etc files of the
// installed system, and the keymap onto the kernel command line. The
// patterns admit every real name and nothing that could add a line, a
// second argument or a path component.
var (
	// A glibc locale name: language[_TERRITORY][.codeset][@modifier], or
	// C / POSIX with an optional codeset. "de_DE.UTF-8", "sr_RS@latin",
	// "C.UTF-8", "ca_ES.UTF-8@valencia".
	localePattern = regexp.MustCompile(`^([a-z]{2,3}(_[A-Z]{2,3})?|C|POSIX)(\.[A-Za-z0-9][A-Za-z0-9_-]*)?(@[A-Za-z0-9]+)?$`)
	// XKB layout list: names of letters, digits, "_" and "-", comma-separated
	// ("us", "us,ru", "de").
	xkbLayoutPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+(,[A-Za-z0-9_-]+)*$`)
	// XKB variant list: one per layout, any may be empty (",phonetic").
	xkbVariantPattern = regexp.MustCompile(`^[A-Za-z0-9_.+-]*(,[A-Za-z0-9_.+-]*)*$`)
	xkbModelPattern   = regexp.MustCompile(`^[A-Za-z0-9_.+-]+$`)
	// An IANA zone: components of letters, digits, "_", "+" and "-", joined
	// by "/". No ".", so no "..". "Europe/Berlin", "Etc/GMT+1", "UTC",
	// "America/Argentina/Buenos_Aires".
	timezonePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)
)

// CheckLocale applies the locale rule. Empty is valid (the image's locale
// is kept). Whether the installed image has the locale is not checked: the
// image is not on the disk yet.
func CheckLocale(locale string) []Problem {
	if locale == "" || (len(locale) <= 64 && localePattern.MatchString(locale)) {
		return nil
	}
	return []Problem{{"locale", CodeLocaleInvalid,
		fmt.Sprintf("locale must be a locale name such as \"en_US.UTF-8\" or \"de_DE.UTF-8\", got %q", locale)}}
}

// CheckKeyboard applies the keyboard rules. A nil keyboard is valid (the
// image's is kept); a present one needs a layout.
func CheckKeyboard(k *KeyboardSpec) []Problem {
	if k == nil {
		return nil
	}
	var ps []Problem
	switch {
	case k.Layout == "":
		ps = append(ps, Problem{"keyboard.layout", CodeKeyboardLayoutRequired,
			"keyboard.layout is required when keyboard is set (an XKB layout such as \"us\" or \"de\")"})
	case len(k.Layout) > 64 || !xkbLayoutPattern.MatchString(k.Layout):
		ps = append(ps, Problem{"keyboard.layout", CodeKeyboardLayoutInvalid,
			fmt.Sprintf("keyboard.layout must be an XKB layout name such as \"us\" or \"de\" "+
				"(letters, digits, \"_\" and \"-\"; several separated by \",\"), got %q", k.Layout)})
	}
	if len(k.Variant) > 64 || !xkbVariantPattern.MatchString(k.Variant) {
		ps = append(ps, Problem{"keyboard.variant", CodeKeyboardVariantInvalid,
			fmt.Sprintf("keyboard.variant must be an XKB variant name such as \"nodeadkeys\" "+
				"(letters, digits, \"_\", \".\", \"+\" and \"-\"; one per layout, separated by \",\"), got %q", k.Variant)})
	}
	if k.Model != "" && (len(k.Model) > 64 || !xkbModelPattern.MatchString(k.Model)) {
		ps = append(ps, Problem{"keyboard.model", CodeKeyboardModelInvalid,
			fmt.Sprintf("keyboard.model must be an XKB model name such as \"pc105\" "+
				"(letters, digits, \"_\", \".\", \"+\" and \"-\"), got %q", k.Model)})
	}
	return ps
}

// CheckTimezone applies the time zone rule. Empty is valid (the image's
// zone is kept). Whether the installed image has the zone is checked after
// the install, when its /usr/share/zoneinfo can be read.
func CheckTimezone(tz string) []Problem {
	if tz == "" || (len(tz) <= 64 && timezonePattern.MatchString(tz)) {
		return nil
	}
	return []Problem{{"timezone", CodeTimezoneInvalid,
		fmt.Sprintf("timezone must be an IANA time zone name such as \"Europe/Berlin\" or \"UTC\", got %q", tz)}}
}

// TargetFacts is what the machine says about one path a recipe names as a
// disk: probe.Target's verdict, in the recipe package's own terms so the
// rules stay free of host reads.
type TargetFacts struct {
	// Err: the verdict could not be reached (lsblk failed).
	Err error
	// Device is the path with symlinks resolved.
	Device string
	// Loop: a whole loop device (an image for another machine).
	Loop      bool
	SizeBytes int64
	MinBytes  int64
	// NotDisk, BootDisk, ReadOnly, TooSmall are probe's excluded reasons.
	NotDisk, BootDisk, ReadOnly, TooSmall bool
	// Serial and WWN are the identity the device reports now (probe's
	// Target); empty when it reports none.
	Serial, WWN string
}

// CheckDiskIdentity is the rule for the shape of diskIdentity, which needs
// no machine. Whether the device matches is CheckTarget's.
func CheckDiskIdentity(r *Recipe) []Problem {
	id := r.DiskIdentity
	if id == nil {
		return nil
	}
	switch {
	case r.IsManualLayout():
		return []Problem{{"diskIdentity", CodeDiskIdentityInvalid,
			"diskIdentity binds the disk of the automatic layout; customMounts names partitions, not a disk"}}
	case id.SizeBytes < 0:
		return []Problem{{"diskIdentity.sizeBytes", CodeDiskIdentityInvalid,
			fmt.Sprintf("diskIdentity.sizeBytes is %d; it must be the disk size in bytes", id.SizeBytes)}}
	case strings.TrimSpace(id.Serial) == "" && strings.TrimSpace(id.WWN) == "" && id.SizeBytes == 0:
		return []Problem{{"diskIdentity", CodeDiskIdentityInvalid,
			"diskIdentity sets none of serial, wwn and sizeBytes, so it binds nothing"}}
	}
	return nil
}

// planDigestPattern is the form of plan.binding.digest.
var planDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// CheckPlanBinding is the rule for the shape of planBinding, which needs no
// machine. Whether the plan still matches is the full validate's and the
// install's (it needs the plan, which cmd/fisherman builds).
func CheckPlanBinding(r *Recipe) []Problem {
	b := r.PlanBinding
	if b == nil || planDigestPattern.MatchString(b.Digest) {
		return nil
	}
	return []Problem{{"planBinding.digest", CodePlanBindingInvalid,
		"planBinding.digest must be the plan.binding.digest `fisherman plan --json` printed: sha256: and 64 lowercase hex digits"}}
}

// checkDiskIdentityMatch compares the recipe's diskIdentity with what the
// device reports now. A field the recipe sets and the device no longer
// reports is a mismatch: a binding fails closed.
func (r *Recipe) checkDiskIdentityMatch(f *TargetFacts) []Problem {
	id := r.DiskIdentity
	if id == nil || len(CheckDiskIdentity(r)) > 0 {
		return nil
	}
	now := func(v string) string {
		if v == "" {
			return "none"
		}
		return fmt.Sprintf("%q", v)
	}
	var ps []Problem
	if want := strings.TrimSpace(id.Serial); want != "" && want != f.Serial {
		ps = append(ps, Problem{"diskIdentity.serial", CodeDiskIdentityMismatch,
			fmt.Sprintf("disk %s reports serial %s, not %q: it is not the disk the install was planned for", r.Disk, now(f.Serial), want)})
	}
	if want := strings.TrimSpace(id.WWN); want != "" && !strings.EqualFold(want, f.WWN) {
		ps = append(ps, Problem{"diskIdentity.wwn", CodeDiskIdentityMismatch,
			fmt.Sprintf("disk %s reports WWN %s, not %q: it is not the disk the install was planned for", r.Disk, now(f.WWN), want)})
	}
	if id.SizeBytes != 0 && id.SizeBytes != f.SizeBytes {
		ps = append(ps, Problem{"diskIdentity.sizeBytes", CodeDiskIdentityMismatch,
			fmt.Sprintf("disk %s is %d bytes, not %d: it is not the disk the install was planned for", r.Disk, f.SizeBytes, id.SizeBytes)})
	}
	return ps
}

// RecheckDiskIdentity is the diskIdentity rule alone, for the install to
// run again right before it writes the partition table: between the
// pre-flight and that write, the device a path names can change (a disk
// swapped or the disks renumbered after a replug). f is what the device
// `disk` names reports now. It returns nothing for a recipe without a
// diskIdentity, or with a manual layout, and fails closed otherwise: a
// device that is gone is a mismatch (disk_identity_mismatch), and one lsblk
// cannot read is disk_unverified.
func (r *Recipe) RecheckDiskIdentity(f *TargetFacts) []Problem {
	if r.DiskIdentity == nil || r.IsManualLayout() {
		return nil
	}
	switch {
	case f == nil:
		return []Problem{{"diskIdentity", CodeDiskIdentityMismatch,
			fmt.Sprintf("disk %s no longer exists: it is not the disk the install was planned for", r.Disk)}}
	case f.Err != nil:
		return []Problem{{"disk", CodeDiskUnverified,
			fmt.Sprintf("disk %s: cannot tell whether it is still the disk the install was planned for: %v", r.Disk, f.Err)}}
	}
	return r.checkDiskIdentityMatch(f)
}

// CheckTarget applies the target-eligibility rules to `disk` and
// `varDisk.disk`. The install and the full `validate` run it; it is separate
// from Problems because it reads the machine. A manual layout (customMounts)
// names partitions, not a disk, so only the firmware rule applies to it.
//
//   - not a whole-disk block device, the disk the running system (or the
//     live medium) is on, or read-only: always an error. An install there
//     either destroys the system that is running it or fails after the
//     partition table is gone.
//   - a diskIdentity the device no longer matches: always an error
//     (disk_identity_mismatch).
//   - smaller than the minimum, or a machine that did not boot through
//     UEFI: an error unless the recipe lists it in `override`. Neither
//     applies to a loop device, which is an image for another machine.
//   - a grub2 install (not systemd-boot, not genericImage) on a machine
//     that did not boot through UEFI: always an error, on a loop device
//     and with `override` too. bootc runs `bootupctl backend install
//     --auto`, which then installs the BIOS component, and grub2-install
//     cannot embed it: the layouts have no BIOS boot partition (#565).
//
// disk and varDisk are nil when the recipe names none, or the path does not
// exist (Problems has reported that).
func (r *Recipe) CheckTarget(disk, varDisk *TargetFacts, uefi bool) []Problem {
	var ps []Problem
	manual := r.IsManualLayout()
	loop := false
	if disk != nil && !manual {
		loop = disk.Loop
		switch {
		case disk.Err != nil:
			ps = append(ps, Problem{"disk", CodeDiskUnverified,
				fmt.Sprintf("disk %s: cannot tell whether it is safe to install to: %v", r.Disk, disk.Err)})
		case disk.NotDisk:
			ps = append(ps, Problem{"disk", CodeDiskNotDisk,
				fmt.Sprintf("disk %s is not a whole disk (a partition, a file or another kind of device); name the disk itself, for example /dev/sda", r.Disk)})
		default:
			if disk.BootDisk {
				ps = append(ps, Problem{"disk", CodeDiskBootDisk,
					fmt.Sprintf("disk %s holds the system that is running now (or the live medium); installing to it would destroy it", r.Disk)})
			}
			if disk.ReadOnly {
				ps = append(ps, Problem{"disk", CodeDiskReadOnly,
					fmt.Sprintf("disk %s is read-only", r.Disk)})
			}
			if disk.TooSmall && !r.Overridden(OverrideTooSmall) {
				ps = append(ps, Problem{"disk", CodeDiskTooSmall,
					fmt.Sprintf("disk %s is %d bytes; the minimum is %d (add \"too_small\" to \"override\" to install anyway)",
						r.Disk, disk.SizeBytes, disk.MinBytes)})
			}
			ps = append(ps, r.checkDiskIdentityMatch(disk)...)
		}
	}
	if varDisk != nil && r.VarDisk != nil {
		switch {
		case varDisk.Err != nil:
			ps = append(ps, Problem{"varDisk.disk", CodeVarDiskUnverified,
				fmt.Sprintf("varDisk.disk %s: cannot tell whether it is safe to use: %v", r.VarDisk.Disk, varDisk.Err)})
		case varDisk.NotDisk:
			ps = append(ps, Problem{"varDisk.disk", CodeVarDiskNotDisk,
				fmt.Sprintf("varDisk.disk %s is not a whole disk (a partition, a file or another kind of device)", r.VarDisk.Disk)})
		default:
			if disk != nil && disk.Err == nil && varDisk.Device == disk.Device && r.VarDisk.Disk != r.Disk {
				// Two spellings of one device; Problems compares the strings.
				ps = append(ps, Problem{"varDisk.disk", CodeVarDiskSameAsDisk,
					"varDisk.disk must differ from the system disk"})
			}
			if varDisk.BootDisk {
				ps = append(ps, Problem{"varDisk.disk", CodeVarDiskBootDisk,
					fmt.Sprintf("varDisk.disk %s holds the system that is running now (or the live medium)", r.VarDisk.Disk)})
			}
			if varDisk.ReadOnly {
				ps = append(ps, Problem{"varDisk.disk", CodeVarDiskReadOnly,
					fmt.Sprintf("varDisk.disk %s is read-only", r.VarDisk.Disk)})
			}
		}
	}
	switch grub2 := !r.UsesSystemdBoot() && !r.GenericImage; {
	case uefi:
	case grub2:
		ps = append(ps, Problem{"", CodeFirmwareNotUEFI,
			"this machine did not boot through UEFI, so a grub2 install would fail after the image is deployed: " +
				"bootupd would run the BIOS grub2-install, which cannot embed without a BIOS boot partition. " +
				"Boot the installer in UEFI mode (\"override\" does not apply to grub2)"})
	case !loop && !r.Overridden(OverrideUEFI):
		ps = append(ps, Problem{"", CodeFirmwareNotUEFI,
			"this machine did not boot through UEFI, and fisherman installs UEFI boot loaders only " +
				"(add \"uefi\" to \"override\" to install anyway, for a disk that another machine will boot)"})
	}
	return ps
}

// MountBacking is the machine's answer for one customMounts partition.
type MountBacking struct {
	Index int      // index into customMounts
	Disks []string // resolved device nodes of the whole disks behind it
	Err   error    // the disks could not be read
}

// CheckVarDiskMounts refuses a varDisk that holds a customMounts partition:
// formatting /var wipes the whole disk, and a manual layout has no `disk`
// for Problems to compare it with (#606). It fails closed when the disks
// behind a partition could not be read. varDisk is nil as in CheckTarget.
func (r *Recipe) CheckVarDiskMounts(varDisk *TargetFacts, mounts []MountBacking) []Problem {
	if r.VarDisk == nil || varDisk == nil || varDisk.Err != nil {
		return nil // nothing to compare, or CheckTarget reports it
	}
	for _, m := range mounts {
		partition := r.CustomMounts[m.Index].Partition
		if m.Err != nil {
			return []Problem{{"varDisk.disk", CodeVarDiskUnverified,
				fmt.Sprintf("varDisk.disk %s: cannot tell whether it holds customMounts[%d] partition %s: %v",
					r.VarDisk.Disk, m.Index, partition, m.Err)}}
		}
		if contains(m.Disks, varDisk.Device) {
			return []Problem{{"varDisk.disk", CodeVarDiskSameAsDisk,
				fmt.Sprintf("varDisk.disk %s holds customMounts[%d] partition %s; formatting /var would wipe it",
					r.VarDisk.Disk, m.Index, partition)}}
		}
	}
	return nil
}

func isLower(r rune) bool { return r >= 'a' && r <= 'z' }
func isDigit(r rune) bool { return r >= '0' && r <= '9' }

func isASCIIAlnum(r rune) bool {
	return isLower(r) || (r >= 'A' && r <= 'Z') || isDigit(r)
}

// quoteList renders values as "a", "b" for a message.
func quoteList(values []string) string {
	q := make([]string, len(values))
	for i, v := range values {
		q[i] = fmt.Sprintf("%q", v)
	}
	return strings.Join(q, ", ")
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
