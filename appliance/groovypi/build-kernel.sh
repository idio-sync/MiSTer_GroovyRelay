#!/usr/bin/env bash
# Builds the patched Raspberry Pi 4 kernel into out/groovypi-kernel.tar.gz.
#
#   bash build-kernel.sh
#
# Runs on Linux (amd64 with a cross-compiler, or arm64), as a normal user.
# Needs about 6 GB of disk. Set GROOVYPI_WORK to build somewhere else.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=lib.sh
. "$here/lib.sh"
# shellcheck source=versions.env
. "$here/versions.env"

work=${GROOVYPI_WORK:-$here/work}
out=$here/out

[ "$(uname -s)" = Linux ] || die "the kernel can only be built on Linux"
if [ "$(uname -m)" = aarch64 ]; then cross=; else cross=aarch64-linux-gnu-; fi
need git make gcc bc bison flex openssl perl depmod xz gzip "${cross}gcc" "${cross}ld"

mkdir -p "$work" "$out"
work=$(cd "$work" && pwd)
src=$work/linux
obj=$work/linux-build
stage=$work/kernel

# Always name the repository. If $src/.git were missing, plain git would walk up
# and act on the repository that contains this script.
kgit() { git -C "$src" --git-dir="$src/.git" --work-tree="$src" "$@"; }

if [ ! -f "$src/.git/HEAD" ]; then
	git init -q "$src"
fi
if ! kgit cat-file -e "$KERNEL_COMMIT^{commit}" 2>/dev/null; then
	say "Fetching the kernel source (about 250 MB)"
	kgit fetch --depth 1 "$KERNEL_REPO" "$KERNEL_COMMIT"
fi
kgit -c advice.detachedHead=false checkout -q -f --detach "$KERNEL_COMMIT"
kgit clean -fdxq
[ "$(kgit rev-parse HEAD)" = "$KERNEL_COMMIT" ] || die "kernel source is not at $KERNEL_COMMIT"

for patch in "$here"/patches/*.patch; do
	say "Applying $(basename "$patch")"
	kgit apply --whitespace=nowarn "$patch"
done

# LOCALVERSION= on the command line stops the build adding "+" to the release
# name because of the patches.
kmake() { make -C "$src" O="$obj" ARCH=arm64 CROSS_COMPILE="$cross" LOCALVERSION= "$@"; }

say "Configuring"
rm -rf "${obj:?}"
mkdir -p "$obj"
kmake bcm2711_defconfig
"$src/scripts/config" --file "$obj/.config" --set-str LOCALVERSION "$KERNEL_LOCALVERSION"
kmake olddefconfig

# The image has no initramfs, so what is needed to mount the card must be built
# in; the rest must exist at least as modules.
for opt in EXT4_FS VFAT_FS MMC_BLOCK MMC_SDHCI_IPROC BCMGENET TMPFS DEVTMPFS_MOUNT; do
	grep -qx "CONFIG_$opt=y" "$obj/.config" || die "kernel config: $opt is not built in"
done
for opt in DRM_VC4 DRM_SIMPLE_BRIDGE DRM_DISPLAY_CONNECTOR SND_BCM2835 SND_USB_AUDIO; do
	grep -qE "^CONFIG_$opt=[ym]$" "$obj/.config" || die "kernel config: $opt is off"
done

say "Building (this takes a while)"
kmake -j"$(nproc)" Image.gz modules dtbs

say "Packing"
rm -rf "${stage:?}"
mkdir -p "$stage/boot/overlays"
kmake INSTALL_MOD_PATH="$stage/modroot" modules_install >/dev/null
release=$(cat "$obj/include/config/kernel.release")
mv "$stage/modroot/lib/modules" "$stage/modules"
rm -f "${stage:?}/modules/${release:?}/build" "${stage:?}/modules/${release:?}/source"
[ -s "$stage/modules/$release/modules.dep" ] || die "depmod did not run"

dts=$obj/arch/arm64/boot/dts
cp "$obj/arch/arm64/boot/Image.gz" "$stage/boot/kernel8.img"
cp "$dts/broadcom/bcm2711-rpi-4-b.dtb" "$stage/boot/"
cp "$dts"/overlays/*.dtb* "$src/arch/arm/boot/dts/overlays/README" "$stage/boot/overlays/"
cp "$obj/.config" "$stage/config"
echo "$release" >"$stage/RELEASE"

# Write to a temporary name so an interrupted run never leaves half an archive.
tar -C "$stage" --owner=0 --group=0 --numeric-owner -czf "$out/groovypi-kernel.tar.gz.part" RELEASE config boot modules
mv "$out/groovypi-kernel.tar.gz.part" "$out/groovypi-kernel.tar.gz"
say "Built $out/groovypi-kernel.tar.gz ($release)"
