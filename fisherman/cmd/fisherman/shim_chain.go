package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/tuna-os/fisherman/internal/disk"
	"github.com/tuna-os/fisherman/internal/install"
	"github.com/tuna-os/fisherman/internal/post"
	"github.com/tuna-os/fisherman/internal/progress"
	"github.com/tuna-os/fisherman/internal/recipe"
	"github.com/tuna-os/fisherman/internal/runner"
)

var addShimBootEntry = post.AddShimBootEntry

// hostImageRoot is where the running system's files are.
func hostImageRoot() string {
	if runner.InFlatpak() {
		return "/run/host"
	}
	return "/"
}

// installTargetShim installs the Secure Boot shim chain on a systemd-boot
// target (#617) when the source image provides one, and makes the firmware
// start shim. The source's files are the target's ostree deployment or, with
// sourceIsHost, the running system (a composefs deployment has no tree to
// read). Only a failed copy is an error: the disk boots shim from the
// fallback path without an NVRAM entry.
func installTargetShim(r *recipe.Recipe, target string, sourceIsHost bool) error {
	roots := install.DeploymentRoots(target)
	if sourceIsHost {
		roots = append(roots, hostImageRoot())
	}
	loader, root, err := install.InstallShimChain(filepath.Join(target, "boot", "efi"), roots)
	if err != nil || loader == "" {
		return err
	}
	label := install.OSRelease(root, "NAME")
	if label == "" {
		label = "Linux"
	}
	if err := addShimBootEntry(r.Disk, disk.PartName(r.Disk, 1), label, loader); err != nil {
		progress.Info(fmt.Sprintf("Warning: the firmware boot entry for shim could not be written: %v", err))
	}
	return nil
}

// hostShipsShim tells whether the running system has a distro shim to offer.
func hostShipsShim() bool {
	_, err := os.Stat(filepath.Join(hostImageRoot(), install.DistroShimDir))
	return err == nil
}
