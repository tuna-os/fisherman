package main

import (
	"fmt"
	"path/filepath"

	"github.com/tuna-os/fisherman/internal/disk"
	"github.com/tuna-os/fisherman/internal/install"
	"github.com/tuna-os/fisherman/internal/post"
	"github.com/tuna-os/fisherman/internal/progress"
	"github.com/tuna-os/fisherman/internal/recipe"
	"github.com/tuna-os/fisherman/internal/runner"
)

var addShimBootEntry = post.AddShimBootEntry

// hostImageRoot is where the running system's files are; tests replace it.
var hostImageRoot = func() string {
	if runner.InFlatpak() {
		return "/run/host"
	}
	return "/"
}

// installTargetShim installs the Secure Boot shim chain on a systemd-boot
// target (#617) when the source image provides one, and makes the firmware
// start shim. The source's files are the target's ostree deployment, else
// imageCopy, what was copied out of the source image (a composefs deployment
// has no tree to read), else, with sourceIsHost, the running system. Only a
// failed copy is an error: the disk boots shim from the fallback path without
// an NVRAM entry.
func installTargetShim(r *recipe.Recipe, target, imageCopy string, sourceIsHost bool) error {
	roots := install.DeploymentRoots(target)
	if imageCopy != "" {
		roots = append(roots, imageCopy)
	}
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
