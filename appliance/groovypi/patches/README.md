# Kernel patches

Our own changes to raspberrypi/linux, for the commit in `../versions.env`
(6.12.25, the same one Recalbox builds).
`build-kernel.sh` applies every `*.patch` here.

`0001` allows interlaced modes on the Pi 4's DPI output. The reasoning is in its
commit message.

The patches are licensed GPL-2.0-only, like the kernel file they change
(`drivers/gpu/drm/vc4/vc4_dpi.c`).

## Why there is no pixel clock patch

The design expected a second patch, to `drivers/clk/bcm/clk-bcm2835.c`. The
pinned source does not need one.

The suspected fault was this: the DPI clock's divisor is truncated, so the
resulting rate is slightly above the request, and a parent clock that is "too
fast" is rejected. Kernels before 5.17 did have that test
(`rate > best_rate && rate <= req->rate`). Upstream replaced it with "closest
rate, higher or lower" in commit 5517357a4733, and stopped rounding divisors up
in 8ca011ef4af4. The pinned source contains both, so slightly fast is accepted.

What the pinned source does on a Pi 4 (BCM2711), where the DPI divider has 4
integer and 8 fractional bits, so at most 4095/256 = 15.996:

| Request | Parent | Exact divisor x 256 | Divisor used | Result | Error |
|---|---|---|---|---|---|
| 13.846 MHz (480i) | 54 MHz crystal | 998.41 | 998 (3 + 230/256) | 13,851,703 Hz | +412 ppm |
| 13.875 MHz (240p) | 54 MHz crystal | 996.32 | 996 (3 + 228/256) | 13,879,518 Hz | +326 ppm |

- A parent must be below about 221 MHz to be divided this far. `plld_per` is
  normally 750 MHz on a Pi 4 and would give 46.9 MHz at the largest divisor. The
  driver skips `pllc_per` unless the clock already uses it.
- Rounding the divisor to nearest gives the same 998 and 996. Rounding up gives
  999 and 997, which are further off (-590 and -678 ppm). So no change to the
  rounding would help.
- The clock framework calls the driver again with the achieved rate. That
  produces the same divisor, so the error does not build up.

Resulting refresh: 13,851,703 / (880 x 262.5) = 59.964 fields/s in 480i, and
13,879,518 / (880 x 263) = 59.971 frames/s in 240p. The relay follows the Pi's
refresh, so this small offset from 59.94 does not matter.

The divisor has a fraction, so the hardware alternates between dividing by 3 and
by 4. Edges can therefore be up to one crystal period (18.5 ns, a quarter of a
pixel) from ideal. If vertical edges on the CRT look slightly rough, this is the
first thing to suspect.

### Why Recalbox has a clock patch and we do not

Recalbox restores the rounding up of divisors that 8ca011ef4af4 removed. It does
not affect which parent is accepted: the pinned driver already takes the closest
rate, higher or lower. It only moves each divisor up by one, which helps some
modes and hurts others:

| Pixel clock | Used by | Pinned source | With Recalbox's patch |
|---|---|---|---|
| 13,846,000 Hz | our 480i | 998, +412 ppm | 999, -590 ppm |
| 13,875,000 Hz | our 240p | 996, +326 ppm | 997, -678 ppm |
| 13,054,080 Hz | Recalbox 480i | 1058, +926 ppm | 1059, -20 ppm |

So it is right for Recalbox's own 480i mode, and would make both of ours worse.

These figures come from the source and arithmetic, not from a measurement. On a
running Pi, `/sys/kernel/debug/clk/dpi/clk_rate` shows the actual rate, and
`savelogs` records it.
