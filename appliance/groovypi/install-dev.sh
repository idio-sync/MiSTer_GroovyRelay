#!/usr/bin/env bash
# Puts the GroovyPi kernel and receiver on a running, ordinary Raspberry Pi OS
# Lite (64-bit) card, for development. Run it on the Pi:
#
#   sudo bash install-dev.sh groovypi-kernel.tar.gz groovypi-receiver
#   sudo bash install-dev.sh --uninstall
#
# Unlike the image, it leaves the card writable and does not touch users, SSH,
# the hostname or the wired network settings. It does turn Wi-Fi off, and the Pi
# has no console on any screen afterwards, so SSH over the network cable is the
# only way in.
set -euo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=lib.sh
. "$here/lib.sh"

boot=/boot/firmware
saved=$boot/config.txt.before-groovypi

[ "$(id -u)" -eq 0 ] || die "run this with sudo"
check_target / "$boot"
[[ "$(tr -d '\0' </proc/device-tree/model)" == "Raspberry Pi 4"* ]] || die "this is not a Raspberry Pi 4"
[ "$(dpkg --print-architecture)" = arm64 ] || die "this needs the 64-bit Raspberry Pi OS"
[ -w /etc ] || die "the card is read-only; this script is not for the finished GroovyPi image"

if [ "${1:-}" = --uninstall ]; then
	[ -f "$saved" ] || die "$saved is missing, so there is nothing to go back to"
	mv -f "$saved" "$boot/config.txt"
	systemctl disable --now groovypi-receiver.service groovypi-fieldtest.service || true
	(cd "$here/rootfs/common" && find . -type f -printf '%P\0') |
		while IFS= read -r -d '' f; do rm -f "/${f:?}"; done
	rm -f /usr/local/bin/groovypi-receiver
	systemctl daemon-reload
	sync
	say "Restart to go back to the normal kernel. Left behind: $boot/groovypi, $boot/groovypi.toml and the kernel modules"
	exit 0
fi

[ $# -eq 2 ] || die "usage: sudo bash install-dev.sh groovypi-kernel.tar.gz groovypi-receiver"
[ -f "$1" ] || die "no such file: $1"
check_arm64_binary "$2"
# The new config.txt disables Wi-Fi. Without a working cable, the Pi could not be
# reached after the restart.
[ "$(cat /sys/class/net/eth0/carrier 2>/dev/null)" = 1 ] ||
	die "no network cable is connected (eth0). This turns Wi-Fi off, so connect a cable first. Nothing was changed"
[ -n "$(ip -o addr show dev eth0 scope global)" ] ||
	die "the wired network (eth0) has no address yet. This turns Wi-Fi off, so the cable must work first. Nothing was changed"
systemctl is-active --quiet ssh.service || systemctl is-active --quiet ssh.socket ||
	die "SSH is not running. Turn it on first (sudo raspi-config): after this there is no console on screen"

tmp=$(mktemp -d /var/tmp/groovypi.XXXXXX)
trap 'rm -rf "${tmp:?}"' EXIT
tar -C "$tmp" --no-same-owner -xzf "$1"

say "Installing the kernel"
install_kernel / "$boot" "$tmp"
say "Installing the receiver"
systemctl stop groovypi-receiver.service groovypi-fieldtest.service 2>/dev/null || true
install_receiver / "$boot" "$2"
systemctl daemon-reload

# Last, because it is what switches kernels. Keep the first original only.
if [ ! -e "$saved" ]; then cp "$boot/config.txt" "$saved"; fi
cp "$here/boot/config.txt" "$boot/config.txt.new"
mv -f "$boot/config.txt.new" "$boot/config.txt"
sync
say "Done. Restart, then: journalctl -fu groovypi-receiver"
say "To undo: sudo bash $0 --uninstall"
