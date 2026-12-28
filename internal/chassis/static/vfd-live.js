// Receiver chassis VFD live wire. Phase 1 / Spec 2.
//
// Subscribes to /ui/events (SSE), routes named events:
//   state -> window.Chassis.State.set(idle|live)
//   vfd   -> textContent updates on data-vfd-{primary,secondary,tertiary,uptime}
//            plus queue-memory slots
//            (overflowing tier rows marquee-scroll; empty tiers collapse)
//
// Loaded after chassis.js (Phase 0) so window.Chassis is populated.
// Each later spec ships its own JS file that hangs off window.Chassis
// the same way.
(() => {
  'use strict';

  if (!window.Chassis) {
    console.warn('vfd-live: window.Chassis missing; chassis.js failed to load?');
    return;
  }

  let source = null;
  const subscriptions = new Map();

  // Optional chassis.js surfaces: tolerate their absence (load order,
  // test fakes) rather than letting a throw abort the event handler.
  function currentState() {
    const s = window.Chassis.State;
    return s && typeof s.current === 'function' ? s.current() : null;
  }

  function syncLinkLamp(on) {
    const lamps = window.Chassis.lamps;
    if (lamps && typeof lamps.sync === 'function') lamps.sync('[data-link-led]', on);
  }

  function subscribe(eventName, handler) {
    if (!subscriptions.has(eventName)) {
      subscriptions.set(eventName, new Set());
    }
    const handlers = subscriptions.get(eventName);
    handlers.add(handler);
    if (source) {
      source.removeEventListener(eventName, handler);
      source.addEventListener(eventName, handler);
    }
    return function unsubscribe() {
      handlers.delete(handler);
      if (source) {
        source.removeEventListener(eventName, handler);
      }
    };
  }

  function attachSubscriptions(nextSource) {
    subscriptions.forEach((handlers, eventName) => {
      handlers.forEach((handler) => {
        nextSource.removeEventListener(eventName, handler);
        nextSource.addEventListener(eventName, handler);
      });
    });
  }

  function handleStateEvent(ev) {
    try {
      const { state } = JSON.parse(ev.data);
      if (state === 'idle' || state === 'live') {
        const prev = currentState();
        window.Chassis.State.set(state);
        // Cast start is announced by the now-playing text; announce the stop.
        if (prev === 'live' && state === 'idle') {
          lastAnnounced = '';
          announce('Cast stopped. Standby.');
        }
        // The .vfd-state element's --idle/--live modifier is only set at
        // server-render time. chassis.css hides the modifier that does not
        // match the body class (body:not(.idle) .vfd-state--idle, and
        // body.idle .vfd-state--live both display:none). Since State.set
        // only flips the body class, the modifier must be re-synced here or
        // the whole VFD block is hidden on the idle->live transition.
        const vfdState = document.querySelector('.vfd-state');
        if (vfdState) {
          vfdState.classList.toggle('vfd-state--live', state === 'live');
          vfdState.classList.toggle('vfd-state--idle', state === 'idle');
        }
      }
    } catch (err) {
      console.warn('vfd-live: bad state payload', ev.data, err);
    }
  }

  function applyTier(attr, text) {
    const el = document.querySelector(`[${attr}]`);
    if (!el) return;
    el.textContent = text || '';
    const row = el.closest('.vfd-row');
    if (row) row.classList.toggle('is-empty', !text);
    measureScroll(row, el);
  }

  // measureScroll toggles the marquee when a tier's text overflows its
  // column. Like a real VFD it advances whole character cells: the
  // distance is the overflow rounded up to cells plus a two-cell gap, the
  // cell count drives CSS steps(), and the travel runs ~150ms per cell
  // across the 80% of the cycle between the start and end dwells.
  const MARQUEE_CELL_S = 0.15;
  const MARQUEE_TRAVEL = 0.8;

  function measureScroll(row, el) {
    if (!row || !el) return;
    row.classList.remove('is-scrolling');
    row.style.removeProperty('--vfd-scroll-dist');
    row.style.removeProperty('--vfd-scroll-dur');
    row.style.removeProperty('--vfd-scroll-steps');
    const overflow = el.scrollWidth - row.clientWidth;
    if (overflow > 4) {
      const cells = Math.max((el.textContent || '').length, 1);
      const cellWidth = el.scrollWidth / cells; // DSEG faces are monospaced
      const steps = Math.ceil(overflow / cellWidth) + 2;
      const dist = +(steps * cellWidth).toFixed(2);
      const dur = Math.max(4, (steps * MARQUEE_CELL_S) / MARQUEE_TRAVEL);
      row.style.setProperty('--vfd-scroll-dist', dist + 'px');
      row.style.setProperty('--vfd-scroll-dur', dur + 's');
      row.style.setProperty('--vfd-scroll-steps', String(steps));
      row.classList.add('is-scrolling');
    }
  }

  function remeasureAllTiers() {
    ['[data-vfd-primary]', '[data-vfd-secondary]', '[data-vfd-tertiary]'].forEach((sel) => {
      const el = document.querySelector(sel);
      if (el) measureScroll(el.closest('.vfd-row'), el);
    });
  }

  const densityClasses = [
    'vfd-density--dense',
    'vfd-density--sparse-two',
    'vfd-density--sparse-one',
    'vfd-density--empty',
  ];

  function densityClass(primary, secondary, tertiary) {
    if (primary && secondary && tertiary) return 'vfd-density--dense';
    if (primary && secondary) return 'vfd-density--sparse-two';
    if (primary) return 'vfd-density--sparse-one';
    return 'vfd-density--empty';
  }

  function applyDensity(primary, secondary, tertiary) {
    const root = document.querySelector('.vfd');
    if (!root) return;
    root.classList.remove(...densityClasses);
    root.classList.add(densityClass(primary, secondary, tertiary));
  }

  function paddedQueueNumber(value) {
    return String(value).padStart(2, '0');
  }

  function normalizedQueueCurrent(current, total) {
    const parsedTotal = Number(total) || 0;
    if (parsedTotal <= 0) return 0;
    const parsedCurrent = Number(current) || 1;
    return Math.min(Math.max(parsedCurrent, 1), parsedTotal);
  }

  function queueWindow(current, total) {
    const parsedTotal = Number(total) || 0;
    if (parsedTotal <= 0) return [];
    const active = normalizedQueueCurrent(current, parsedTotal);
    if (parsedTotal <= 12) {
      return Array.from({ length: parsedTotal }, (_, idx) => idx + 1);
    }
    const windowSize = 5;
    let start = active - 2;
    let end = active + 2;
    if (start < 1) {
      end += 1 - start;
      start = 1;
    }
    if (end > parsedTotal) {
      start -= end - parsedTotal;
      end = parsedTotal;
    }
    start = Math.max(start, 1);
    return Array.from({ length: Math.min(windowSize, end - start + 1) }, (_, idx) => start + idx);
  }

  function makeQueueSlot(text, state) {
    const slot = document.createElement('span');
    slot.classList.add('queue-slot');
    if (state) slot.classList.add(state);
    slot.textContent = text;
    return slot;
  }

  function renderQueue(current, total) {
    const slots = document.querySelector('[data-vfd-queue-slots]');
    const totalLabel = document.querySelector('[data-vfd-queue-total-label]');
    if (!slots) return;
    slots.replaceChildren();
    const parsedTotal = Number(total) || 0;
    const active = normalizedQueueCurrent(current, parsedTotal);
    if (parsedTotal <= 0) {
      for (let idx = 0; idx < 8; idx += 1) {
        slots.appendChild(makeQueueSlot('', 'dormant'));
      }
      if (totalLabel) totalLabel.textContent = '';
      return;
    }
    queueWindow(active, parsedTotal).forEach((item) => {
      let state = 'future';
      if (item < active) state = 'past';
      if (item === active) state = 'current';
      slots.appendChild(makeQueueSlot(paddedQueueNumber(item), state));
    });
    if (totalLabel) {
      totalLabel.textContent = parsedTotal > 1 ? `TOTAL ${paddedQueueNumber(parsedTotal)}` : '';
    }
  }

  // Retune flicker: when the primary title genuinely changes (a new cast or a
  // source switch — not a telemetry tick), pulse the VFD glass so the swap
  // reads like a tuner re-locking. Suppressed while the power-on/off rituals
  // own the glass, and never on the first render (lastPrimary seeds from the
  // server-rendered title).
  let lastPrimary = null;
  let retuneTimer = null;

  function triggerRetune() {
    const vfd = document.querySelector('.vfd');
    if (!vfd) return;
    const body = document.body;
    if (body && (body.classList.contains('warming') || body.classList.contains('cooling'))) {
      return;
    }
    vfd.classList.remove('retune');
    void vfd.offsetWidth; // restart the keyframe on back-to-back changes
    vfd.classList.add('retune');
    if (retuneTimer) clearTimeout(retuneTimer);
    retuneTimer = setTimeout(() => {
      vfd.classList.remove('retune');
      retuneTimer = null;
    }, 400);
  }

  // Screen-reader announcement of now-playing changes. The VFD rows
  // themselves are not live regions (uptime ticks would chatter); this
  // one visually hidden region speaks only when the title text changes.
  let lastAnnounced = null;
  const CAST_FAILED = 'CAST FAILED';

  function announce(text) {
    const el = document.querySelector('[data-vfd-announce]');
    if (el) el.textContent = text;
  }

  function announceNowPlaying(primary, secondary) {
    const text = [primary, secondary].filter(Boolean).join(', ');
    if (text === lastAnnounced) return;
    const first = lastAnnounced === null;
    lastAnnounced = text;
    // Set by the server while idle, when a session ended in error.
    if (!first && primary === CAST_FAILED) {
      announce(['Cast failed', secondary].filter(Boolean).join('. '));
      return;
    }
    if (first || !text || currentState() !== 'live') return;
    announce(`Now playing: ${text}`);
  }

  function notePrimary(primary) {
    const next = primary || '';
    if (lastPrimary !== null && next && next !== lastPrimary) {
      triggerRetune();
    }
    lastPrimary = next;
  }

  function handleVfdEvent(ev) {
    try {
      const data = JSON.parse(ev.data);
      notePrimary(data.primary);
      announceNowPlaying(data.primary, data.secondary);
      latestTiers = { primary: data.primary || '', secondary: data.secondary || '', tertiary: data.tertiary || '', legends: data.legends || 'title' };
      if (castFrom !== null && data.primary !== castFrom && data.primary !== 'STANDBY') endPending();
      if (!flashTimer && castFrom === null) renderTiers(latestTiers);
      const uptime = document.querySelector('[data-vfd-uptime]');
      renderQueue(data.queueCurrent, data.queueTotal);
      if (uptime) uptime.textContent = data.uptime || '';
      // Re-measure once fonts are final (DSEG14 metrics differ from the
      // fallback monospace; a pre-font measurement mis-sizes the marquee).
      if (document.fonts && document.fonts.ready) {
        document.fonts.ready.then(remeasureAllTiers);
      }
    } catch (err) {
      console.warn('vfd-live: bad vfd payload', ev.data, err);
    }
  }

  // Input-key info flash (source-cluster.js): a lamp key press puts that
  // input's name and status on the tiers, the way a receiver shows the
  // selected input. Live tier updates are held (but remembered) while it
  // is up; afterwards the latest live text comes back.
  const FLASH_MS = 4000;
  let latestTiers = null;
  let flashTimer = null;

  // The words above the rows. Tiers without legends are messages from the
  // bridge, which is what TEXT stands for.
  function applyLegends(legends) {
    const lit = (legends || 'text').split(' ');
    document.querySelectorAll('[data-vfd-legend]').forEach((el) => {
      el.classList.toggle('on', lit.includes(el.getAttribute('data-vfd-legend')));
    });
  }

  function renderTiers(tiers) {
    applyLegends(tiers.legends);
    applyTier('data-vfd-primary', tiers.primary);
    applyTier('data-vfd-secondary', tiers.secondary);
    applyTier('data-vfd-tertiary', tiers.tertiary);
    applyDensity(tiers.primary, tiers.secondary, tiers.tertiary);
  }

  function flash(primary, secondary, tertiary) {
    endPending();
    if (flashTimer) clearTimeout(flashTimer);
    renderTiers({ primary: primary || '', secondary: secondary || '', tertiary: tertiary || '' });
    announce([primary, secondary, tertiary].filter(Boolean).join('. '));
    flashTimer = setTimeout(() => {
      flashTimer = null;
      if (latestTiers) renderTiers(latestTiers);
    }, FLASH_MS);
  }

  // Cast in flight: the request (and the source probe behind it) can take
  // seconds, so the display says CASTING from the key press until the new
  // session's title arrives. pending() returns settle(reason): call it when
  // the request ends, with the refusal text or nothing if it was accepted.
  // An accepted cast still gives the display back after PENDING_SETTLE_MS,
  // because recasting the current title changes nothing on screen.
  const PENDING_SETTLE_MS = 5000;
  let castFrom = null; // primary on screen when the cast was asked for
  let castSeq = 0;
  let castTimer = null;

  function endPending() {
    castFrom = null;
    if (castTimer) clearTimeout(castTimer);
    castTimer = null;
  }

  function pending(label) {
    endPending();
    if (flashTimer) clearTimeout(flashTimer);
    flashTimer = null;
    castSeq += 1;
    const seq = castSeq;
    castFrom = latestTiers ? latestTiers.primary : '';
    renderTiers({ primary: 'CASTING', secondary: label || 'CONTACTING SOURCE', tertiary: '' });
    announce(label ? `Casting ${label}` : 'Casting');
    return function settle(reason) {
      if (seq !== castSeq) return; // a later cast owns the display
      if (reason) {
        flash(CAST_FAILED, reason === CAST_FAILED ? 'COULD NOT START PLAYBACK' : reason);
        return;
      }
      if (castFrom === null) return;
      castTimer = setTimeout(() => {
        endPending();
        if (latestTiers && !flashTimer) renderTiers(latestTiers);
      }, PENDING_SETTLE_MS);
    };
  }

  window.Chassis.vfd = { flash, pending };

  function initialVfdRender() {
    const primary = document.querySelector('[data-vfd-primary]');
    const secondary = document.querySelector('[data-vfd-secondary]');
    const tertiary = document.querySelector('[data-vfd-tertiary]');
    lastPrimary = primary ? primary.textContent : '';
    latestTiers = {
      primary: primary ? primary.textContent : '',
      secondary: secondary ? secondary.textContent : '',
      tertiary: tertiary ? tertiary.textContent : '',
      legends: Array.from(document.querySelectorAll('[data-vfd-legend]'))
        .filter((el) => el.classList.contains('on'))
        .map((el) => el.getAttribute('data-vfd-legend'))
        .join(' '),
    };
    // Seed with the server-rendered text so the first SSE frame, which
    // repeats what is already on screen, is not announced.
    lastAnnounced = [primary, secondary]
      .map((el) => (el ? el.textContent : ''))
      .filter(Boolean)
      .join(', ');
    applyDensity(
      primary ? primary.textContent : '',
      secondary ? secondary.textContent : '',
      tertiary ? tertiary.textContent : '',
    );
    const queueRail = document.querySelector('[data-vfd-queue-current]');
    if (queueRail) {
      renderQueue(queueRail.getAttribute('data-vfd-queue-current'), queueRail.getAttribute('data-vfd-queue-total'));
    }
  }

  function connect() {
    source = new EventSource('/ui/events');
    source.addEventListener('state', handleStateEvent);
    source.addEventListener('vfd', handleVfdEvent);
    source.addEventListener('open', () => syncLinkLamp(true));
    source.addEventListener('error', () => {
      syncLinkLamp(false);
      console.info('vfd-live: stream interrupted; browser will retry using the SSE retry directive');
    });
    attachSubscriptions(source);

    if (!window.Chassis.events) {
      window.Chassis.events = {};
    }
    window.Chassis.events.source = source;
    document.dispatchEvent(new CustomEvent('chassis:eventsource', {
      detail: { source },
    }));
  }

  // Expose for the ?dev=1 toggle and integration debugging.
  window.Chassis.events = window.Chassis.events || {};
  Object.assign(window.Chassis.events, {
    subscribe,
    reconnect() {
      if (source) source.close();
      connect();
    },
  });

  // Register the resize re-measure exactly once at load. connect() can run
  // multiple times (reconnect() re-invokes it), so binding inside connect()
  // would stack a new handler per SSE reconnect in a long-running kiosk.
  window.addEventListener('resize', remeasureAllTiers);

  document.addEventListener('DOMContentLoaded', () => {
    initialVfdRender();
    connect();
  });
})();
