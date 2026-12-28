#!/usr/bin/env bash
# Builds the GroovyPi SD card image into out/groovypi.img.xz.
#
#   bash build-image.sh
#
# Runs on Linux, as a normal user with sudo (loop devices and mounting need
# it) or as root. Uses out/groovypi-kernel.tar.gz if it exists, otherwise runs
# build-kernel.sh first; delete that file after changing a patch or the pinned
# kernel. Needs about 12 GB of disk in total.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd "$here/../.." && pwd)
# shellcheck source=lib.sh
. "$here/lib.sh"
# shellcheck source=versions.env
. "$here/versions.env"

work=${GROOVYPI_WORK:-$here/work}
out=$here/out
kernel_tar=$out/groovypi-kernel.tar.gz
binary=$out/groovypi-receiver

[ "$(uname -s)" = Linux ] || die "the image can only be built on Linux"
need go curl sha256sum xz tar losetup mountpoint udevadm e2fsck fsck.vfat fstrim
[ "$(id -u)" -eq 0 ] || need sudo
mkdir -p "$work" "$out"
work=$(cd "$work" && pwd)
img=$work/groovypi.img

[ -f "$kernel_tar" ] || bash "$here/build-kernel.sh"

version=$(source_version "$repo")
say "Building the receiver ($version)"
(cd "$repo" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -buildvcs=false -trimpath -ldflags="-s -w -X main.version=$version" -o "$binary" ./cmd/groovypi-receiver)
check_arm64_binary "$binary"

base=$work/$(basename "$OS_IMAGE_URL")
if ! echo "$OS_IMAGE_SHA256  $base" | sha256sum -c --status 2>/dev/null; then
	say "Downloading Raspberry Pi OS Lite (about 530 MB)"
	curl -fL --retry 3 -o "$base.part" "$OS_IMAGE_URL"
	echo "$OS_IMAGE_SHA256  $base.part" | sha256sum -c --status || die "the downloaded OS image has the wrong checksum"
	mv "$base.part" "$base"
fi
say "Unpacking it"
xz -dc "$base" >"$img"

kernel=$work/kernel-unpacked
rm -rf "${kernel:?}"
mkdir -p "$kernel"
tar -C "$kernel" --no-same-owner -xzf "$kernel_tar"

loop=
mnt=
unmount_all() {
	local failed=0
	if [ -n "$mnt" ]; then
		if mountpoint -q "$mnt/boot/firmware"; then as_root umount "$mnt/boot/firmware" || failed=1; fi
		if mountpoint -q "$mnt"; then as_root umount "$mnt" || failed=1; fi
		# rmdir, never a recursive remove: if an unmount failed, nothing
		# may be deleted.
		rmdir "$mnt" || failed=1
		mnt=
	fi
	return "$failed"
}
cleanup() {
	local status=$?
	trap - EXIT
	set +e
	unmount_all
	if [ -n "$loop" ]; then as_root losetup -d "$loop"; fi
	exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

loop=$(as_root losetup --find --show --partscan "$img")
[[ $loop =~ ^/dev/loop[0-9]+$ ]] || die "losetup returned \"$loop\""
as_root udevadm settle || true
for _ in $(seq 20); do
	[ -b "${loop}p2" ] && break
	sleep 0.5
done
[ -b "${loop}p1" ] && [ -b "${loop}p2" ] || die "no partitions appeared on $loop (containers usually cannot do this)"

mnt=$(mktemp -d)
as_root mount "${loop}p2" "$mnt"
as_root mount "${loop}p1" "$mnt/boot/firmware"
boot=$mnt/boot/firmware
check_target "$mnt" "$boot"

say "Installing GroovyPi"
install_kernel "$mnt" "$boot" "$kernel"
install_receiver "$mnt" "$boot" "$binary"
install_tree "$here/rootfs/image" "$mnt"
as_root cp --no-preserve=mode,ownership "$here/boot/config.txt" "$boot/config.txt"

# Read-only root. Keep the partition IDs the OS image came with.
root_dev=$(awk '$2 == "/" { print $1 }' "$mnt/etc/fstab")
boot_dev=$(awk '$2 == "/boot/firmware" { print $1 }' "$mnt/etc/fstab")
[[ $root_dev == PARTUUID=* && $boot_dev == PARTUUID=* ]] || die "unexpected fstab in the OS image"
grep -q "root=$root_dev " "$boot/groovypi/cmdline.txt" || die "fstab and cmdline.txt disagree about the root partition"
sed -e "s|@ROOT@|$root_dev|" -e "s|@BOOT@|$boot_dev|" "$here/rootfs/image/etc/fstab.in" | as_root tee "$mnt/etc/fstab" >/dev/null

# Empty, rather than "uninitialized": systemd then uses a temporary ID for each
# boot, and does not treat every boot as the first one.
as_root truncate -s 0 "$mnt/etc/machine-id"
echo groovypi | as_root tee "$mnt/etc/hostname" >/dev/null
as_root sed -i 's/^127\.0\.1\.1.*/127.0.1.1\tgroovypi/' "$mnt/etc/hosts"

for unit in systemd-networkd.service systemd-networkd.socket avahi-daemon.service ssh.service; do
	[ -f "$mnt/usr/lib/systemd/system/$unit" ] || die "the OS image has no $unit"
done
enable_unit "$mnt" groovypi-setup.service multi-user.target
enable_unit "$mnt" groovypi-savelogs.timer timers.target
as_root ln -sfn /usr/lib/systemd/system/systemd-networkd.service "$mnt/etc/systemd/system/multi-user.target.wants/systemd-networkd.service"
as_root ln -sfn /usr/lib/systemd/system/systemd-networkd.socket "$mnt/etc/systemd/system/sockets.target.wants/systemd-networkd.socket"

# Things that ask questions, expect a writable card, or are not needed.
#  - first boot: account creation dialog, card resize, SSH key and switch
#  - login prompts, and services replaced by networkd
#  - housekeeping timers and firmware updates
mask() { # DIR NAME...
	local dir=$1 name
	shift
	as_root mkdir -p "$mnt/etc/systemd/$dir"
	for name in "$@"; do as_root ln -sfn /dev/null "$mnt/etc/systemd/$dir/$name"; done
}
mask system \
	userconfig.service rpi-resize.service sshswitch.service \
	regenerate_ssh_host_keys.service sshd-keygen.service \
	getty@tty1.service getty-static.service \
	NetworkManager.service NetworkManager-wait-online.service \
	NetworkManager-dispatcher.service wpa_supplicant.service \
	systemd-networkd-wait-online.service bluetooth.service \
	rpi-eeprom-update.service cron.service e2scrub_reap.service \
	apt-daily.timer apt-daily-upgrade.timer dpkg-db-backup.timer \
	e2scrub_all.timer fstrim.timer logrotate.timer man-db.timer
# No swap of any kind.
mask system-generators rpi-swap-generator zram-generator

# Its banner tells people to create a user, which this image does not have.
as_root rm -f "${mnt:?}/etc/ssh/sshd_config.d/rename_user.conf"

# With the stock kernels gone, a missing groovypi folder means no boot, instead
# of a silent boot into a system that cannot show 480i.
for f in kernel8.img kernel_2712.img initramfs8 initramfs_2712 cmdline.txt \
	user-data meta-data network-config; do
	as_root rm -f "${boot:?}/$f"
done

{
	echo "GroovyPi $version, built $(date -u +%Y-%m-%d)"
	echo "Kernel $(cat "$kernel/RELEASE"), GPL-2.0. Its source:"
	echo "  $KERNEL_REPO commit $KERNEL_COMMIT"
	echo "  with the patches in appliance/groovypi/patches of"
	echo "  https://github.com/idio-sync/MiSTer_GroovyRelay commit $version"
	echo "OS image $(basename "$OS_IMAGE_URL")"
} | as_root tee "$mnt/etc/groovypi-release" >/dev/null

say "Checking"
# Release the space of deleted files so it compresses to nothing.
as_root fstrim "$mnt" || true
as_root fstrim "$boot" || true
unmount_all || die "could not unmount the image"
# Status 1 means small inconsistencies were repaired.
as_root e2fsck -fp "${loop}p2" || [ $? -eq 1 ] || die "the root filesystem has errors"
as_root fsck.vfat -a "${loop}p1" || [ $? -eq 1 ] || die "the boot filesystem has errors"
as_root losetup -d "$loop"
loop=

say "Compressing"
xz -T0 -6 -c "$img" >"$out/groovypi.img.xz.part"
mv "$out/groovypi.img.xz.part" "$out/groovypi.img.xz"
rm -f "${img:?}"
(cd "$out" && sha256sum groovypi.img.xz >groovypi.img.xz.sha256)
say "Built $out/groovypi.img.xz"
