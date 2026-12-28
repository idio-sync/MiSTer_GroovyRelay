# Shared by build-kernel.sh, build-image.sh and install-dev.sh. Source it.
#
# Every function that writes takes the target root as an argument and refuses
# to run unless it looks like Raspberry Pi OS, so that a mistake while building
# an image cannot install these files on the build machine. Removals use
# "${var:?}", which stops the script if the variable is empty.

# On Debian, losetup, e2fsck and friends are not on a normal user's PATH.
PATH=$PATH:/usr/sbin:/sbin

say() { printf '==> %s\n' "$*"; }
die() {
	printf 'error: %s\n' "$*" >&2
	exit 1
}

need() {
	local cmd missing=()
	for cmd in "$@"; do
		command -v "$cmd" >/dev/null 2>&1 || missing+=("$cmd")
	done
	[ ${#missing[@]} -eq 0 ] || die "missing commands: ${missing[*]} (package list: README.md)"
}

as_root() {
	if [ "$(id -u)" -eq 0 ]; then "$@"; else sudo "$@"; fi
}

# source_version prints the short commit of the source being built, with -dirty if
# it has changes, or "unknown" without git or outside a checkout. Looking for
# .git first stops git from answering for a repository further up.
source_version() { # REPO
	local commit changes
	if [ -e "$1/.git" ] && commit=$(git -C "$1" rev-parse --short HEAD 2>/dev/null) &&
		changes=$(git -C "$1" status --porcelain 2>/dev/null); then
		echo "$commit${changes:+-dirty}"
	else
		echo unknown
	fi
}

check_target() { # ROOT BOOT
	[ $# -eq 2 ] && [ -n "$1" ] && [ -n "$2" ] || die "check_target: need a root and a boot directory"
	[ -f "$1/etc/rpi-issue" ] || die "$1 is not a Raspberry Pi OS root filesystem"
	mountpoint -q "$2" || die "$2 is not a mounted boot partition"
	[ -f "$2/start4.elf" ] || die "$2 has no Raspberry Pi 4 firmware on it"
}

check_arm64_binary() { # FILE
	[ -f "$1" ] || die "no such file: $1"
	# ELF magic, then e_machine 183 (AArch64, little endian) at offset 18.
	[ "$(od -An -tx1 -N4 "$1" | tr -d ' \n')" = 7f454c46 ] || die "$1 is not a Linux program"
	[ "$(od -An -tx1 -j18 -N2 "$1" | tr -d ' \n')" = b700 ] || die "$1 is not built for arm64"
}

# install_tree copies SRC/** to ROOT/**. Modes are set here because a Windows
# checkout does not carry them.
install_tree() { # SRC ROOT
	local src=$1 root=$2 file mode
	while IFS= read -r -d '' file; do
		case $file in
		*.in) continue ;;
		usr/local/sbin/*) mode=0755 ;;
		*) mode=0644 ;;
		esac
		as_root install -D -o root -g root -m "$mode" "$src/$file" "$root/$file" </dev/null ||
			die "could not install $file"
	done < <(cd "$src" && find . -type f -printf '%P\0')
}

# enable_unit does what "systemctl enable" does, without needing a systemctl
# that understands the target's units.
enable_unit() { # ROOT UNIT TARGET
	as_root mkdir -p "$1/etc/systemd/system/$3.wants"
	as_root ln -sfn "/etc/systemd/system/$2" "$1/etc/systemd/system/$3.wants/$2"
}

# install_kernel installs an unpacked groovypi-kernel.tar.gz next to the stock
# kernel: modules under their own release name, boot files in groovypi/.
install_kernel() { # ROOT BOOT KERNEL_DIR
	local root=$1 boot=$2 dir=$3 release root_arg f mods
	check_target "$root" "$boot"
	release=$(cat "$dir/RELEASE")
	[[ $release =~ ^[0-9]+\.[0-9]+\.[0-9]+[A-Za-z0-9._+-]*-groovypi$ ]] || die "unexpected kernel release \"$release\""
	[ -d "$dir/modules/$release" ] || die "kernel archive has no modules for $release"
	# README must be there: without it the firmware silently loads the stock
	# overlays instead of ours.
	for f in kernel8.img bcm2711-rpi-4-b.dtb overlays/README overlays/overlay_map.dtb \
		overlays/vc4-kms-v3d-pi4.dtbo overlays/vc4-kms-vga666.dtbo overlays/disable-wifi.dtbo; do
		[ -s "$dir/boot/$f" ] || die "kernel archive has no boot/$f"
	done

	root_arg=$(grep -oE 'root=PARTUUID=[0-9a-fA-F-]+' "$boot/cmdline.txt") ||
		die "cannot find root=PARTUUID=... in $boot/cmdline.txt"

	# /lib is a symlink to usr/lib on the target; use the real path.
	mods=$root/usr/lib/modules
	[ -d "$mods" ] || die "$mods does not exist"
	as_root rm -rf "${mods:?}/${release:?}.new"
	as_root cp -r --preserve=mode,timestamps,links "$dir/modules/$release" "$mods/$release.new"
	as_root rm -rf "${mods:?}/${release:?}"
	as_root mv "$mods/$release.new" "$mods/$release"

	as_root rm -rf "${boot:?}/groovypi"
	as_root mkdir -p "$boot/groovypi"
	as_root cp -r --no-preserve=mode,ownership "$dir/boot/." "$boot/groovypi/"
	sed "s|@ROOT@|$root_arg|" "$here/boot/cmdline.txt" | as_root tee "$boot/groovypi/cmdline.txt" >/dev/null
}

# install_receiver installs the program and the files that both the image and a
# development card need. config.txt is left to the caller.
install_receiver() { # ROOT BOOT BINARY
	local root=$1 boot=$2 binary=$3
	check_target "$root" "$boot"
	check_arm64_binary "$binary"
	as_root install -D -o root -g root -m 0755 "$binary" "$root/usr/local/bin/groovypi-receiver"
	install_tree "$here/rootfs/common" "$root"
	enable_unit "$root" groovypi-receiver.service multi-user.target
	enable_unit "$root" groovypi-fieldtest.service multi-user.target
	if [ ! -e "$boot/groovypi.toml" ]; then
		as_root cp --no-preserve=mode,ownership "$here/boot/groovypi.toml" "$boot/groovypi.toml"
	fi
}
