# GroovyPi: a Raspberry Pi 4 as a second CRT target

GroovyPi turns a Raspberry Pi 4 with a VGA666 adapter into a receiver for
MiSTer_GroovyRelay. It shows what the relay sends on a 15 kHz RGB monitor, in
480i or 240p, and plays the sound through the headphone jack. The relay treats
it like a MiSTer.

**Nothing here has been tried on a real Pi yet.** Expect the first start to need
some back and forth, and see [If something is wrong](#if-something-is-wrong).

## What you need

- Raspberry Pi 4 Model B, its power supply, and a wired gigabit network
  connection. Wi-Fi is not supported.
- A VGA666 adapter and the cable that already works with your monitor.
- A microSD card of 8 GB or more. **Use a separate card. Flashing erases it, so
  do not use your Recalbox card.**

Only connect a monitor that accepts 15 kHz RGB, such as a PVM. A normal VGA
monitor will not show the picture.

## 1. Get the image

The image is built by GitHub, because building it needs Linux.

1. On the repository's GitHub page, open **Actions**, then **GroovyPi image**.
   (It is only listed once this workflow is on the main branch.)
2. Press **Run workflow** and wait for it to finish. It compiles a whole kernel,
   so leave it running and come back.
3. Open the finished run and download **groovypi-image** at the bottom. GitHub
   deletes it after 3 days.
4. Unzip the download. Inside is `groovypi.img.xz`. Do not unpack that one.

## 2. Flash the card

1. Install [Raspberry Pi Imager](https://www.raspberrypi.com/software/) and put
   the card in your PC.
2. Choose your device (Raspberry Pi 4), then under the operating systems choose
   **Use custom** and pick `groovypi.img.xz`.
3. Choose the card and write it. If Imager offers to customise the settings
   (user name, Wi-Fi and so on), say **no**. GroovyPi does not use them.

## 3. Prepare the card

Take the card out and put it back in. A drive named **bootfs** appears. If
Windows also offers to format another drive, press **Cancel**.

If you want to change settings, open `groovypi.toml` on that drive with Notepad.
Each one is explained in the file. The defaults are fine to start with.

For a USB sound adapter, set `audio_device` to its card name. The log lists the
names it found if the one you set does not exist.

**Before the very first start**, also create an empty file named `savelogs` on
that drive (right-click, New, Text Document; `savelogs.txt` is fine). The Pi then
saves a log there, which shows what went wrong if the start fails.

Eject the drive when you are done.

## 4. Wire up and start

1. With the power off, plug the VGA666 onto the Pi's pins and connect the
   monitor, the network cable, and the sound cable to the headphone jack.
2. Put the card in and connect the power.
3. A bouncing logo should appear, usually in under a minute. The screen stays
   without a signal until then.

To turn it off, pull the power. Without a `savelogs` file, the card is not
written to in normal use.

After the first start, check these too:

- Leave the Pi on for **at least 3 minutes**, pull the power, and open
  `groovypi-log.txt` on the **bootfs** drive in your PC. Search for
  `output mode`: that line should also say `mode=480i`. If the log says
  `480i is not available`, the kernel patch did not take effect. Report it.
- Start it once with no network cable. The logo should still appear.

If all is well, delete the `savelogs` file.

## 5. Check the picture first

1. Put the card in your PC and create an empty file named `fieldtest` on the
   **bootfs** drive (`fieldtest.txt` is fine).
2. Start the Pi. It shows a test pattern instead of waiting for video. If it says
   that 480i needs the GroovyPi kernel, [save the log](#get-the-logs-without-logging-in)
   and report it.
3. Wait a few seconds after the pattern appears, then look for:
   - **A steady green block that says OK.** The picture is shown in two halves
     that take turns. A red block that says LATE means the Pi is running late, or
     is wrong about which half is showing at the moment.
   - **A bar that moves smoothly** from side to side, without a comb-like edge
     and without jumping.
   - **Slanted lines that look straight**, not like a staircase that shimmers.
   - Correct colours, and a picture that does not roll or tear.
4. Delete the `fieldtest` file to go back to normal.

If the slanted lines look jagged or have teeth, set `swap_fields = true` in
`groovypi.toml` and try again.

If the block stays red or flickers after the first few seconds, leave
`swap_fields` alone: it cannot change the block's colour. The picture can still
be right, so [save the log](#get-the-logs-without-logging-in) while the pattern is
showing, and report it.

## 6. Send video to it

For now, each screen needs its own copy of the relay.

1. Start a second relay the same way as the first, with its **own** config
   folder. In Docker that means another container name and another folder for
   `/config`.
2. In the second `config.toml`, under `[bridge.mister]`, set `host` to the Pi's
   name or address (`groovypi.local`, or the address your router shows for it).
   Keep `port = 32100`.
3. If both copies run on the same machine, give the second one its own
   `http_port` and `source_port`, and turn off or change the ports of any
   adapters that listen on a fixed port, such as AirPlay.
4. Try 240p first: in the second `config.toml`, under `[bridge.video]`, set
   `modeline = "NTSC_240p"`, and restart that relay. Then open its web page and
   cast something.
5. When that works, set `modeline = "NTSC_480i"` (the default), restart the relay
   again, and cast.

The relay's **Load core** and **Launch core** buttons cannot work on a Pi. It has
no cores and is always ready, so ignore them.

If `groovypi.local` does not work, use the address. Names ending in `.local` do
not resolve inside many Docker containers.

## If something is wrong

| What you see | What to try |
|---|---|
| No signal, and the green light on the Pi blinks a repeating pattern | The card did not boot. Flash it again. |
| No signal, green light flickers normally | Check the adapter and cable, then get the logs. |
| No signal, and no `groovypi-log.txt` after 5 minutes with a `savelogs` file | The new kernel did not start, or could not open the card. Try a [development card](#for-developers): it keeps the normal kernel, so you can go back to it. |
| Logo appears, but casting does nothing | Check the address in the second relay, and that both are on the same network. |
| Motion looks jagged in 480i | Run the [picture check](#5-check-the-picture-first). If its slanted lines are jagged too, set `swap_fields = true`. |
| The picture check is fine, but 480i casts look jagged | Get the logs while casting and report it. The relay's field order setting (`tff`/`bff`) should make no difference: the Pi puts each half of the picture on its own lines either way. |
| Red or flickering block in the picture check | Leave `swap_fields` alone. Get the logs and report it. |
| No sound | Check the plug is in the headphone jack, and `audio_device`. |

### Get the logs without logging in

1. Create an empty file named `savelogs` on the **bootfs** drive
   (`savelogs.txt` is fine).
2. Start the Pi and make the problem happen. It saves `groovypi-log.txt` to that
   drive 2 minutes after starting, and about every 5 minutes after that.
3. Pull the power no earlier than **3 minutes after starting**. If the problem
   came later than the first save, wait **6 minutes after the problem**.
4. Read the card in your PC. The log contains your Pi's network addresses. If
   there is no log, try again and wait 5 minutes. If there is still none, the new
   kernel did not start, or could not open the card.
5. Delete the `savelogs` file afterwards, so the card is no longer written to.

### Log in with SSH

In Windows PowerShell, with the card in the PC and `D:` replaced by the letter
of the **bootfs** drive:

```powershell
ssh-keygen -t ed25519
Copy-Item "$env:USERPROFILE\.ssh\id_ed25519.pub" D:\authorized_keys
```

Skip the first line if you already have a key. Then set `ssh = true` in
`groovypi.toml`, start the Pi, and run `ssh root@groovypi.local`. There is no
password to guess: without the key file, nobody can log in.

```sh
journalctl -b -u groovypi-receiver     # the receiver's log since power-on
journalctl -b -u groovypi-setup        # hostname and SSH settings
cat /sys/kernel/debug/clk/dpi/clk_rate # actual pixel clock
```

## For developers

Everything the image is built from is pinned in `versions.env`.

**Kernel source:** the image and the development kit contain a modified Linux
kernel, licensed GPL-2.0. Its source is <https://github.com/raspberrypi/linux> at
the commit named `KERNEL_COMMIT` in `versions.env`, plus our changes in
[patches](patches/README.md). `build-kernel.sh` downloads, patches and builds
exactly that. `/etc/groovypi-release` on the card names both commits.

| File | Purpose |
|---|---|
| `build-kernel.sh` | Patched kernel, as `out/groovypi-kernel.tar.gz` |
| `build-image.sh` | Card image, as `out/groovypi.img.xz` |
| `install-dev.sh` | The same kernel and receiver on an ordinary Pi OS Lite card |
| `boot/` | Files for the boot partition |
| `rootfs/common/` | Files for both the image and a development card |
| `rootfs/image/` | Files for the image only: read-only root, network, SSH |

To build on Debian or Ubuntu, install Go and these packages, then run
`bash build-image.sh`. It asks for `sudo` to mount the image.

```sh
sudo apt-get install git curl make gcc libc6-dev bc bison flex libssl-dev libelf-dev \
  gcc-aarch64-linux-gnu libc6-dev-arm64-cross kmod xz-utils dosfstools e2fsprogs
```

A development card is **wired only**: the install turns Wi-Fi off, and leaves no
console on any screen. Start from Raspberry Pi OS Lite (64-bit) with SSH working
over a network cable; the script stops if there is no cable. Download
**groovypi-dev** from the workflow run, copy `groovypi-dev.tar.gz` to the Pi, and
run:

```sh
tar -xzf groovypi-dev.tar.gz && cd groovypi
sudo bash install-dev.sh groovypi-kernel.tar.gz groovypi-receiver
```

`sudo bash install-dev.sh --uninstall` goes back to the normal kernel.

The `savelogs` file and the `hostname` and `ssh` settings only work on the
finished image. On a development card, use its own login and hostname, and
`journalctl -b -u groovypi-receiver` for the log. Its first lines name the
version, on both kinds of card.

If you cannot reach the Pi after the restart, put the card in a PC. On the
**bootfs** drive, delete `config.txt`, make a copy of
`config.txt.before-groovypi`, and name the copy `config.txt`. Keep the original:
the next step needs it. The Pi then starts its normal kernel again, with Wi-Fi.
Once you can log in, run this in the `groovypi` folder to remove the rest, then
restart:

```sh
sudo bash install-dev.sh --uninstall
```

The kernel boots from its own `groovypi/` folder on the boot partition through
`os_prefix` in `config.txt`, so package updates cannot replace it.
