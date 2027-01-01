package varlinkapi

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// The recovery key of an install.
//
// An install that gets its final credentials (TPM only, or a passphrase)
// enrols a recovery key itself, in the luks step, and returns it in the
// complete event. A TPM-only disk thus has a second way in from the moment
// that the key file of systemd-repart goes: no frontend has to act for it
// (tuna-os/installer#502). An install with an empty passphrase, such as
// io.systemd.SysInstall.Run, leaves the key to the frontend: its stream has no
// field that could carry one.
//
// A frontend that does not know the field makes its own key and enrols it with
// io.systemd.CryptEnroll. The key of the daemon was then shown to nobody, so
// the new one replaces it. For that the daemon keeps the number of the slot,
// never the key, by LUKS UUID on its tmpfs.

const recoverySlotDir = "recovery-slot"

func (r Real) recoverySlotPath(uuid string) (string, bool) {
	if !luksUUIDRe.MatchString(uuid) {
		return "", false
	}
	return filepath.Join(r.workDir(), recoverySlotDir, uuid), true
}

func (r Real) writeRecoverySlot(uuid string, slot int64) error {
	path, ok := r.recoverySlotPath(uuid)
	if !ok {
		return errors.New("unexpected LUKS UUID")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(strconv.FormatInt(slot, 10)), 0o600)
}

// recoverySlotFor returns the slot of the recovery key that this live session
// enrolled on the volume node names, and the file that says so. Nil: none.
func (r Real) recoverySlotFor(ctx context.Context, node string) (*int64, string) {
	_, uuid, err := r.enroller().LUKSUUID(ctx, node)
	if err != nil {
		return nil, ""
	}
	path, ok := r.recoverySlotPath(uuid)
	if !ok {
		return nil, ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, ""
	}
	slot, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return nil, ""
	}
	return &slot, path
}

func (r Real) forgetRecoverySlot(uuid string) error {
	path, ok := r.recoverySlotPath(uuid)
	if !ok {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	_ = os.Remove(filepath.Dir(path)) // only when empty
	return nil
}
