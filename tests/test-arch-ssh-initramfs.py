#!/usr/bin/env python3
"""Verify Arch SSH image prep preserves bootc's /usr/lib/modules initramfs layout.

When `pacman -Syu --noconfirm openssh` upgrades `linux` in an Arch bootc
container, Arch's 90-dracut-install.hook writes /boot/vmlinuz-<pkgbase> and
/boot/initramfs-<pkgbase>.img while 60-dracut-remove.hook drops the old
kernel's initramfs — leaving /usr/lib/modules/<kver>/initramfs.img missing and
/boot non-empty, which causes `bootc install` to fail.

No network or podman required; run with:
  python3 tests/test-arch-ssh-initramfs.py
"""

import os
import pathlib
import re
import stat
import subprocess
import tempfile
import unittest

REPO = pathlib.Path(__file__).resolve().parents[1]
CONTAINERFILE = REPO / "scripts" / "Containerfile.ssh-enable"
PREPARE_SCRIPT = REPO / "scripts" / "prepare-ssh-image.sh"


def extract_containerfile_arch_block() -> str:
    text = CONTAINERFILE.read_text()
    m = re.search(
        r"elif command -v pacman >/dev/null 2>&1; then\s*\\\s*\n(.*?)\n\s*elif command -v zypper",
        text,
        re.DOTALL,
    )
    if not m:
        raise AssertionError("pacman branch not found in scripts/Containerfile.ssh-enable")
    lines = []
    for raw in m.group(1).splitlines():
        stripped = raw.strip()
        if stripped.startswith("#"):
            continue
        if stripped.endswith("\\"):
            stripped = stripped[:-1].rstrip()
        lines.append(stripped)
    return "\n".join(lines)


def extract_prepare_script_arch_block() -> str:
    text = PREPARE_SCRIPT.read_text()
    m = re.search(
        r"elif command -v pacman >/dev/null 2>&1; then\n(.*?)\n\s*fi\n\s*if ! command -v sshd",
        text,
        re.DOTALL,
    )
    if not m:
        raise AssertionError("pacman branch not found in scripts/prepare-ssh-image.sh")
    return m.group(1)


def write_executable(path: pathlib.Path, content: str) -> None:
    path.write_text(content)
    path.chmod(path.stat().st_mode | stat.S_IXUSR)


class ArchSSHInitramfsTest(unittest.TestCase):
    def _run_arch_block(self, raw_block: str, simulate_kernel_upgrade: bool, simulate_dracut_hook: bool) -> dict:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            bindir = root / "bin"
            bootdir = root / "boot"
            moddir = root / "usr" / "lib" / "modules"
            pacman_log = root / "pacman.calls"
            bindir.mkdir()
            bootdir.mkdir()

            if not simulate_kernel_upgrade:
                kdir = moddir / "7.3.11-arch1-2"
                kdir.mkdir(parents=True)
                (kdir / "pkgbase").write_text("linux\n")
                (kdir / "vmlinuz").write_text("vmlinuz-existing")
                (kdir / "initramfs.img").write_text("initramfs-existing")
            else:
                old_kdir = moddir / "7.2.2-arch1-1"
                old_kdir.mkdir(parents=True)
                (old_kdir / "pkgbase").write_text("linux\n")
                (old_kdir / "vmlinuz").write_text("old-vmlinuz")
                (old_kdir / "initramfs.img").write_text("old-initramfs")

            # Fake pacman: records invocations and optionally simulates a kernel upgrade
            # where 90-dracut-install.hook writes /boot/initramfs-linux.img.
            write_executable(
                bindir / "pacman",
                f"""#!/bin/sh
echo "$*" >> "{pacman_log}"
case " $* " in
  *" -Syu "*)
    if [ "{int(simulate_kernel_upgrade)}" = "1" ]; then
      rm -rf "{moddir}/7.2.2-arch1-1"
      mkdir -p "{moddir}/7.3.9-arch1-1"
      printf 'linux\\n' > "{moddir}/7.3.9-arch1-1/pkgbase"
      printf 'new-vmlinuz' > "{moddir}/7.3.9-arch1-1/vmlinuz"
      if [ "{int(simulate_dracut_hook)}" = "1" ]; then
        printf 'new-vmlinuz' > "{bootdir}/vmlinuz-linux"
        printf 'hook-initramfs' > "{bootdir}/initramfs-linux.img"
      fi
    fi
    ;;
esac
exit 0
""",
            )
            write_executable(bindir / "systemctl", "#!/bin/sh\nexit 0\n")
            write_executable(
                bindir / "dracut",
                """#!/bin/sh
# Accept: dracut --force <out> --kver <kver>
out=""
for arg in "$@"; do
  case "$arg" in
    --force|--kver) ;;
    *)
      if [ -z "$out" ]; then
        out="$arg"
      fi
      ;;
  esac
done
printf 'dracut-generated' > "$out"
exit 0
""",
            )

            script = raw_block.replace("/usr/lib/modules", str(moddir)).replace("/boot", str(bootdir))
            env = os.environ.copy()
            env["PATH"] = f"{bindir}:{env['PATH']}"
            res = subprocess.run(
                ["sh", "-e", "-c", script],
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res.returncode, 0, f"script failed:\nstdout={res.stdout}\nstderr={res.stderr}")

            boot_entries = sorted(p.name for p in bootdir.iterdir())
            mod_files = {}
            for kdir in sorted(moddir.iterdir()):
                mod_files[kdir.name] = {p.name: p.read_text() for p in kdir.iterdir()}

            return {
                "boot": boot_entries,
                "modules": mod_files,
                "pacman_calls": pacman_log.read_text().splitlines() if pacman_log.exists() else [],
            }

    def test_kernel_upgrade_relocates_initramfs_and_cleans_boot_and_cache(self):
        for name, extractor in [
            ("Containerfile.ssh-enable", extract_containerfile_arch_block),
            ("prepare-ssh-image.sh", extract_prepare_script_arch_block),
        ]:
            with self.subTest(script=name):
                out = self._run_arch_block(
                    extractor(), simulate_kernel_upgrade=True, simulate_dracut_hook=True
                )
                self.assertEqual(out["boot"], [], f"{name}: /boot must be empty, got {out['boot']}")
                self.assertIn("7.3.9-arch1-1", out["modules"])
                self.assertEqual(
                    out["modules"]["7.3.9-arch1-1"].get("initramfs.img"),
                    "hook-initramfs",
                    f"{name}: missing /usr/lib/modules/7.3.9-arch1-1/initramfs.img",
                )
                self.assertTrue(
                    any("-Scc" in c for c in out["pacman_calls"]),
                    f"{name}: expected pacman -Scc cache cleanup, got {out['pacman_calls']}",
                )

    def test_dracut_fallback_when_hook_did_not_create_boot_initramfs(self):
        for name, extractor in [
            ("Containerfile.ssh-enable", extract_containerfile_arch_block),
            ("prepare-ssh-image.sh", extract_prepare_script_arch_block),
        ]:
            with self.subTest(script=name):
                out = self._run_arch_block(
                    extractor(), simulate_kernel_upgrade=True, simulate_dracut_hook=False
                )
                self.assertEqual(out["boot"], [])
                self.assertEqual(
                    out["modules"]["7.3.9-arch1-1"].get("initramfs.img"),
                    "dracut-generated",
                )

    def test_no_kernel_upgrade_preserves_existing_initramfs(self):
        for name, extractor in [
            ("Containerfile.ssh-enable", extract_containerfile_arch_block),
            ("prepare-ssh-image.sh", extract_prepare_script_arch_block),
        ]:
            with self.subTest(script=name):
                out = self._run_arch_block(
                    extractor(), simulate_kernel_upgrade=False, simulate_dracut_hook=False
                )
                self.assertEqual(out["boot"], [])
                self.assertEqual(
                    out["modules"]["7.3.11-arch1-2"].get("initramfs.img"),
                    "initramfs-existing",
                )


if __name__ == "__main__":
    unittest.main()
