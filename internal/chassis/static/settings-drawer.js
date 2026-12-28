// settings-drawer.js — Phase 4A
// Wires the chassis settings drawer:
//   - gear button + close button toggle body.settings-open
//   - tab clicks switch active .settings-pane purely client-side
//   - blur on text/number/password/path/select fields POSTs to
//     /ui/settings/bridge (added in Task 24)
//   - switch click optimistically toggles and reverts on 4xx (Task 25)
//   - probe button single-flights against /ui/settings/action/probe-mister (Task 26)
//   - field-error JSON paints inline; chip JSON renders into the
//     drawer-local #settings-notice slot (Task 27)
//
// IMPORTANT: Sec-Fetch-Site is browser-controlled (forbidden request
// header). Client code must NOT attempt to set it.

(function () {
  'use strict';
  const body = document.body;
  const drawer = document.querySelector('.settings-panel');
  if (!drawer) return;

  // Open/close. The drawer expands inline below the transport, which on a
  // phone (or a short desktop viewport) lands below the fold — so opening
  // scrolls it into view and moves focus to the active tab; closing hands
  // focus back to the gear. aria-expanded mirrors body.settings-open.
  const gear = document.querySelector('[data-settings-toggle], #gear-btn');
  const reduceMotion = () => window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  function isOpen() { return body.classList.contains('settings-open'); }
  function syncGear() {
    if (gear) gear.setAttribute('aria-expanded', isOpen() ? 'true' : 'false');
  }
  function setOpen(open, opts) {
    const focus = !opts || opts.focus !== false;
    body.classList.toggle('settings-open', open);
    syncGear();
    if (open) {
      if (focus) {
        const active = drawer.querySelector('.settings-tab.active');
        if (active) active.focus({ preventScroll: true });
      }
      // Wait for the expand transition to give the panel real geometry.
      setTimeout(() => {
        if (!isOpen() || !drawer.scrollIntoView) return;
        const r = drawer.getBoundingClientRect();
        if (r.top < 0 || r.top > window.innerHeight * 0.5) {
          drawer.scrollIntoView({ block: 'start', behavior: reduceMotion() ? 'auto' : 'smooth' });
        }
      }, 80);
    } else {
      stopAllPolls(); // stop any active PIN polls when drawer hides
      if (focus && gear) gear.focus();
    }
  }
  syncGear(); // setup mode can server-render the drawer open
  if (gear) {
    gear.addEventListener('click', () => setOpen(!isOpen()));
  }

  // Close button always closes.
  const close = document.getElementById('settings-close');
  if (close) {
    close.addEventListener('click', () => setOpen(false));
  }

  // Escape closes the drawer from anywhere inside it (or with nothing
  // focused), unless a nested overlay such as the Local Files browser is
  // open — that overlay gets the key first.
  document.addEventListener('keydown', (ev) => {
    if (ev.key !== 'Escape' || ev.defaultPrevented || !isOpen()) return;
    const ae = document.activeElement;
    if (ae && ae !== document.body && !drawer.contains(ae) && ae !== gear) return;
    if (drawer.querySelector('[data-localfiles-browse-modal]:not([hidden])')) return;
    ev.preventDefault();
    setOpen(false);
  });

  // Tabs — WAI-ARIA tabs pattern. Each tab's data-tab names its
  // .settings-pane[data-pane]; aria-selected and a roving tabindex track
  // the active one, and Left/Right/Home/End move between tabs.
  const tabs = Array.from(drawer.querySelectorAll('.settings-tab'));
  const panes = drawer.querySelectorAll('.settings-pane');
  function activateTab(t, focus) {
    tabs.forEach(x => {
      const on = x === t;
      x.classList.toggle('active', on);
      x.setAttribute('aria-selected', on ? 'true' : 'false');
      x.tabIndex = on ? 0 : -1;
    });
    panes.forEach(x => x.classList.remove('active'));
    const target = drawer.querySelector(`.settings-pane[data-pane="${t.dataset.tab}"]`);
    if (target) target.classList.add('active');
    if (focus) t.focus();
    stopAllPolls(); // leaving the Sources pane (or any pane) stops stale polls
  }
  tabs.forEach(t => {
    t.addEventListener('click', () => activateTab(t, false));
    t.addEventListener('keydown', (ev) => {
      const i = tabs.indexOf(t);
      let next = null;
      if (ev.key === 'ArrowRight') next = tabs[(i + 1) % tabs.length];
      else if (ev.key === 'ArrowLeft') next = tabs[(i - 1 + tabs.length) % tabs.length];
      else if (ev.key === 'Home') next = tabs[0];
      else if (ev.key === 'End') next = tabs[tabs.length - 1];
      if (!next) return;
      ev.preventDefault();
      activateTab(next, true);
    });
  });

  // Sources cards — one expanded at a time. Each header toggle names its
  // body via aria-controls; opening one closes the rest so the pane stays
  // a scannable list instead of a 3,000px scroll.
  const sourceToggles = drawer.querySelectorAll('[data-source-toggle]');
  function setSourceOpen(btn, open) {
    btn.setAttribute('aria-expanded', open ? 'true' : 'false');
    const bodyEl = document.getElementById(btn.getAttribute('aria-controls'));
    if (bodyEl) bodyEl.hidden = !open;
    const card = btn.closest('.source-card');
    if (card) card.classList.toggle('open', open);
  }
  sourceToggles.forEach(btn => {
    btn.addEventListener('click', () => {
      const open = btn.getAttribute('aria-expanded') !== 'true';
      sourceToggles.forEach(other => { if (other !== btn) setSourceOpen(other, false); });
      setSourceOpen(btn, open);
    });
  });

  // openSection opens settings at one source's fields (the lamp shortcut).
  function openSection(id) {
    const section = drawer.querySelector(`[data-adapter-section="${id === 'input' ? 'url' : id}"]`);
    const pane = section && section.closest('.settings-pane');
    const tab = tabs.find((t) => t.dataset.tab === (pane ? pane.dataset.pane : 'sources'));
    setOpen(true, { focus: false });
    if (tab) activateTab(tab, !section);
    const toggle = section && section.querySelector('[data-source-toggle]');
    if (toggle) {
      sourceToggles.forEach((other) => setSourceOpen(other, other === toggle));
      toggle.focus({ preventScroll: true });
    }
    // After setOpen's own scroll, once the panel has its height.
    if (section) setTimeout(() => section.scrollIntoView({ block: 'start' }), 120);
  }

  window.Chassis = window.Chassis || {};
  window.Chassis.settings = { open: openSection }; // shared namespace for sub-modules

  // Notify setup.js that a setting was saved; setup.js uses this to refresh
  // the first-run checklist status after bridge/adapter field saves.
  function notifySettingsSaved() {
    document.dispatchEvent(new CustomEvent('chassis:settings-saved'));
  }

  // ─── Controls ─────────────────────────────────────────────────────────────
  // Every setting is one element: an input, a select, a switch button or a
  // radio group (.seg). read/write hide the difference; saved holds what the
  // bridge last accepted, so an untouched field is never posted and a
  // refused change can be put back.
  const CONTROL = '[data-field], [data-adapter], [data-catalog-provider], [data-catalog-direct-hls]';
  const saved = new Map();

  function keyOf(el) {
    return el.dataset.field || el.dataset.key || el.getAttribute('name') || el.dataset.catalogField || '';
  }
  function isSwitch(el) { return el.classList.contains('switch'); }
  function isChoice(el) { return isSwitch(el) || el.tagName === 'SELECT' || el.classList.contains('seg'); }
  function read(el) {
    if (isSwitch(el)) return el.classList.contains('on') ? 'true' : 'false';
    if (el.classList.contains('seg')) {
      const on = Array.from(el.querySelectorAll('input')).find((r) => r.checked);
      return on ? on.value : '';
    }
    return el.value;
  }
  function write(el, value) {
    if (isSwitch(el)) {
      el.classList.toggle('on', value === 'true');
      el.setAttribute('aria-pressed', value);
    } else if (el.classList.contains('seg')) {
      el.querySelectorAll('input').forEach((r) => { r.checked = r.value === value; });
    } else {
      el.value = value;
    }
  }
  // Byte ceilings edit in MB/GB while the wire value stays raw bytes. A blank
  // or non-numeric value goes through unchanged so the bridge explains it.
  function wireValue(el, value) {
    const scale = Number(el.dataset.bytesScale);
    const human = parseFloat(value);
    return scale && Number.isFinite(human) ? String(Math.round(human * scale)) : value;
  }
  function endpoint(el) {
    if (el.hasAttribute('data-catalog-direct-hls')) {
      return ['/ui/settings/catalog/direct-stream-hls-buffer', 'disabled'];
    }
    if (el.dataset.catalogProvider) {
      return [`/ui/settings/catalog/provider/${encodeURIComponent(el.dataset.catalogProvider)}`, keyOf(el)];
    }
    if (el.dataset.adapter) {
      return [`/ui/settings/adapter/${encodeURIComponent(el.dataset.adapter)}`, keyOf(el)];
    }
    return ['/ui/settings/bridge', keyOf(el)];
  }
  drawer.querySelectorAll(CONTROL).forEach((el) => saved.set(el, read(el)));

  function findRow(input) {
    let el = input;
    while (el && !el.classList.contains('field-row')) el = el.parentElement;
    return el;
  }

  // Field errors land inside the row, right after the control.
  function clearFieldErrorOn(el) {
    const row = findRow(el);
    if (!row) return;
    row.classList.remove('has-err');
    const err = row.querySelector('.field-err');
    if (err) err.remove();
  }
  function paintFieldErrorOn(el, msg) {
    const row = findRow(el);
    if (!row) { showNotice(msg, 'err'); return; }
    row.classList.add('has-err');
    let err = row.querySelector('.field-err');
    if (!err) {
      err = document.createElement('div');
      err.className = 'field-err';
      el.insertAdjacentElement('afterend', err);
    }
    err.textContent = msg;
  }
  // Drawer-local notice slot (#settings-notice).
  const notice = document.getElementById('settings-notice');
  let noticeTimer = null;

  // Server chips are terse wire codes; the operator gets the problem and
  // the recovery. Unknown chips pass through unchanged.
  const CHIP_TEXT = {
    'NETWORK ERROR': "Couldn't reach the bridge, so nothing was saved. Check the connection and try again.",
    'WRITE FAILED': "The bridge couldn't write config.toml. Check that the data directory is writable and has free space.",
    'BAD INPUT': "That value wasn't accepted. Check the highlighted field and try again.",
    'BUSY': 'The bridge is busy with another change. Try again in a moment.',
    'NOT READY': "The bridge isn't ready to handle this yet. Wait for it to finish starting, then try again.",
    'LINK FAILED': 'Linking failed. Try again, or check the server address.',
    'UNKNOWN ADAPTER': 'This source is not available in the running bridge.',
  };
  function noticeText(text) {
    return CHIP_TEXT[text] || text;
  }

  function showNotice(text, variant) {
    if (!notice) return;
    notice.className = 'settings-notice ' + (variant || '');
    notice.textContent = noticeText(text);
    notice.hidden = false;
    if (noticeTimer) clearTimeout(noticeTimer);
    // Errors linger long enough to read the recovery step.
    noticeTimer = setTimeout(() => {
      notice.hidden = true;
    }, variant === 'err' ? 10000 : 5000);
  }

  // Screen-reader echo for saves that otherwise only show a visual tick.
  const announcer = document.getElementById('settings-announce');
  function announce(text) {
    if (!announcer) return;
    announcer.textContent = '';
    // Re-set after a tick so repeated identical messages re-announce. (Not
    // requestAnimationFrame: it is throttled in background tabs.)
    setTimeout(() => { announcer.textContent = text; }, 30);
  }

  // Human label for a control: the field-row label's own text (not its
  // help span), else the control's aria-label, else its name. Adapter
  // fields are prefixed with their source card ("DLNA · Device Name") so
  // same-named fields across adapters stay distinguishable.
  function labelFor(el) {
    const labelEl = el.closest('.field-row')?.querySelector('label');
    let text = labelEl?.childNodes[0]?.textContent?.trim() || labelEl?.textContent?.trim() ||
      el.getAttribute('aria-label') || el.getAttribute('name') || 'Setting';
    const card = el.closest('.source-card')?.querySelector('.source-name')?.textContent?.trim();
    if (card && !text.includes(card)) text = `${card} · ${text}`;
    return text;
  }

  // Per-row "Saved" confirmation (see .save-tick in chassis.css).
  function flashSaved(el) {
    const host = el.closest('.field-row, .source-head, .provider-row');
    if (host) {
      let tick = host.querySelector(':scope > .save-tick');
      if (!tick) {
        tick = document.createElement('span');
        tick.className = 'save-tick';
        tick.setAttribute('aria-hidden', 'true');
        tick.textContent = 'Saved';
        host.appendChild(tick);
      }
      host.classList.remove('just-saved');
      void host.offsetWidth; // restart the animation on back-to-back saves
      host.classList.add('just-saved');
      clearTimeout(host._savedTimer);
      host._savedTimer = setTimeout(() => host.classList.remove('just-saved'), 1800);
    }
    announce(`${labelFor(el)} saved`);
  }

  // Restart reminder. A setting that only loads at startup carries the value
  // the bridge is running with (data-running), so the list is simply every
  // saved value that differs: it survives a reload, and clears when the
  // bridge restarts or the old value is put back. A reset to defaults has no
  // single field, so it is remembered for this boot.
  const restartBar = document.getElementById('settings-restart');
  const restartList = document.getElementById('settings-restart-list');
  const RESET_KEY = 'chassis.settings.resetPending';
  const bootStamp = drawer.getAttribute('data-boot') || '';
  let resetPending = false;
  try { resetPending = localStorage.getItem(RESET_KEY) === bootStamp; } catch (_) { /* storage unavailable */ }
  function noteReset() {
    resetPending = true;
    try { localStorage.setItem(RESET_KEY, bootStamp); } catch (_) { /* best effort */ }
    renderPendingRestart();
  }
  function pendingRestart() {
    return Array.from(drawer.querySelectorAll('[data-running]'))
      .filter((el) => saved.has(el) && saved.get(el) !== el.dataset.running);
  }
  function renderPendingRestart() {
    if (!restartBar) return;
    const names = resetPending ? ['All settings (reset to defaults)'] : pendingRestart().map(labelFor);
    restartBar.hidden = names.length === 0;
    if (restartList) restartList.textContent = names.join(', ') + '.';
  }
  renderPendingRestart();
  function clearNotice() {
    if (!notice) return;
    notice.hidden = true;
    notice.className = 'settings-notice';
    notice.textContent = '';
    if (noticeTimer) { clearTimeout(noticeTimer); noticeTimer = null; }
  }

  // ─── Playback ─────────────────────────────────────────────────────────────
  // Some settings can only apply by ending a cast. data-stops says whose:
  // "any" (bridge and Plex settings) or "own" (that source's).
  let onAir = null;
  if (window.Chassis.events && window.Chassis.events.subscribe) {
    window.Chassis.events.subscribe('transport', (ev) => {
      let data = {};
      try { data = JSON.parse(ev.data); } catch (_) { return; }
      const active = data.state && data.state !== 'stopped' && data.state !== 'idle';
      onAir = active ? { source: data.source || '', ref: data.adapterRef || '' } : null;
    });
  }
  function stopsPlayback(el) {
    const stops = el.dataset.stops;
    if (!stops || !onAir) return false;
    if (stops === 'any') return true;
    const own = el.dataset.adapter || 'streams';
    return onAir.source === own || onAir.ref.startsWith(own + ':');
  }

  function closeAsk(el) {
    const row = findRow(el);
    const box = row && row.querySelector('.field-ask');
    if (box) box.remove();
  }
  function ask(el) {
    closeAsk(el);
    const text = "Saving this stops what's playing.";
    const box = document.createElement('div');
    box.className = 'field-ask';
    box.setAttribute('role', 'group');
    box.setAttribute('aria-label', 'Confirm change');
    const line = document.createElement('p');
    line.textContent = text;
    const yes = document.createElement('button');
    yes.className = 'action-btn primary';
    yes.type = 'button';
    yes.textContent = 'Save and stop';
    yes.addEventListener('click', () => commit(el, true));
    const no = document.createElement('button');
    no.className = 'action-btn';
    no.type = 'button';
    no.textContent = 'Keep playing';
    no.addEventListener('click', () => {
      write(el, saved.get(el));
      closeAsk(el);
      if (el.focus) el.focus();
    });
    box.append(line, yes, no);
    el.insertAdjacentElement('afterend', box);
    announce(`${text} Choose Save and stop, or Keep playing.`);
  }

  // ─── Saving ───────────────────────────────────────────────────────────────
  // commit saves one control. A second change while the first is on its way
  // waits its turn, so the last value always wins.
  const saving = new Set();
  const again = new Set();
  async function commit(el, confirmed) {
    if (saving.has(el)) { again.add(el); return; }
    const value = read(el);
    closeAsk(el);
    if (value === saved.get(el)) { clearFieldErrorOn(el); return; }
    if (!confirmed && stopsPlayback(el)) { ask(el); return; }
    saving.add(el);
    const [url, key] = endpoint(el);
    const form = new URLSearchParams();
    form.set(key, wireValue(el, value));
    let res = {};
    try {
      const r = await fetch(url, {
        method: 'POST',
        credentials: 'same-origin',
        headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
        body: form.toString(),
      });
      res = await r.json().catch(() => ({}));
    } catch (err) {
      res = { chip: 'NETWORK ERROR' };
    }
    saving.delete(el);
    if (res.ok) {
      markSaved(el, value);
      flashSaved(el);
    } else {
      showSaveFailure(el, res);
    }
    if (again.delete(el)) commit(el);
  }

  function markSaved(el, value) {
    if (el.getAttribute('type') === 'password') {
      // Never keep a password on screen; the placeholder says one is stored.
      el.value = '';
      value = '';
      el.setAttribute('placeholder', '••••••••');
    }
    saved.set(el, value);
    if (!isChoice(el)) el.classList.toggle('has-value', value !== '');
    clearFieldErrorOn(el);
    clearNotice();
    syncSourceStatus(el);
    renderPendingRestart();
    notifySettingsSaved();
  }

  function showSaveFailure(el, res) {
    // A switch or a choice shows what is in force, never a refused value. A
    // typed value stays, so it can be corrected.
    if (isChoice(el)) write(el, saved.get(el));
    const errors = res.errors || {};
    if (errors[keyOf(el)]) {
      paintFieldErrorOn(el, errors[keyOf(el)]);
      return;
    }
    // Refused over another field, e.g. enabling Jellyfin before its server
    // address is set: mark that field and say why, so a switch never snaps
    // back unexplained.
    const lines = Object.entries(errors).map(([key, msg]) => {
      const other = el.dataset.adapter
        ? drawer.querySelector(`[data-adapter="${CSS.escape(el.dataset.adapter)}"][name="${CSS.escape(key)}"]`)
        : drawer.querySelector(`[data-field="${CSS.escape(key)}"]`);
      if (other) paintFieldErrorOn(other, msg);
      return `${other ? labelFor(other) : key}: ${msg}`;
    });
    const why = lines.join(' · ') || noticeText(res.chip || res.error || 'WRITE FAILED');
    showNotice(why, 'err');
    if (!lines.length && !isSwitch(el)) paintFieldErrorOn(el, why);
  }

  function controlOf(ev) {
    const el = ev.target && ev.target.closest && ev.target.closest(CONTROL);
    return el && saved.has(el) ? el : null;
  }
  document.addEventListener('change', (ev) => {
    const el = controlOf(ev);
    if (el && isChoice(el)) commit(el);
  });
  document.addEventListener('blur', (ev) => {
    const el = controlOf(ev);
    if (el && !isChoice(el)) commit(el);
  }, true);
  document.addEventListener('keydown', (ev) => {
    const el = ev.key === 'Enter' ? controlOf(ev) : null;
    if (el && !isChoice(el)) commit(el);
  });
  document.addEventListener('click', (ev) => {
    const el = controlOf(ev);
    if (!el || !isSwitch(el) || el.disabled) return;
    ev.preventDefault();
    write(el, read(el) === 'true' ? 'false' : 'true');
    commit(el);
  });

  // A Sources card header shows the server-rendered status (e.g.
  // "CAST · LISTENING") beside its enable switch; keep the two in step
  // after a toggle instead of leaving the header stale until reload.
  function syncSourceStatus(el) {
    const head = isSwitch(el) && el.closest('.source-head');
    const status = head && head.querySelector('[data-source-status]');
    if (!status) return;
    status.textContent = status.textContent.replace(/LISTENING|DISABLED/, read(el) === 'true' ? 'LISTENING' : 'DISABLED');
  }

  // Probe action: single-flight, renders result into #probe-mister-result.
  const probeBtn = document.getElementById('probe-mister-btn');
  const probeOut = document.getElementById('probe-mister-result');

  function renderProbeResult(out, body) {
    if (!out) return;
    out.className = 'action-result shown';
    if (!body || typeof body !== 'object') {
      out.classList.add('err');
      out.textContent = '▸ ERROR · empty response';
      return;
    }
    if (body.ok) {
      out.classList.add('ok');
      out.textContent = `▸ ACK in ${body.latency_ms.toFixed(1)}ms · MiSTer ${body.host}:${body.port}`;
      return;
    }
    out.classList.add('err');
    if (body.error === 'timeout') {
      const elapsed = body.elapsed_ms ? `${body.elapsed_ms.toFixed(0)}ms` : '1000ms';
      out.textContent = `▸ NO ACK · ${elapsed} timeout · check host/port`;
      return;
    }
    if (body.chip) {
      out.textContent = `▸ ${body.chip}`;
      showNotice(body.chip, 'err');
      return;
    }
    out.textContent = `▸ ERROR · ${body.error || 'unknown'}`;
  }

  if (probeBtn) {
    probeBtn.addEventListener('click', async () => {
      if (probeBtn.disabled) return;
      probeBtn.disabled = true;
      if (probeOut) {
        probeOut.className = 'action-result';
        probeOut.textContent = '';
      }
      let res, body = {};
      try {
        res = await fetch('/ui/settings/action/probe-mister', {
          method: 'POST',
          credentials: 'same-origin',
        });
        body = await res.json();
      } catch (err) {
        renderProbeResult(probeOut, { ok: false, error: String(err) });
        probeBtn.disabled = false;
        return;
      }
      renderProbeResult(probeOut, body);
      probeBtn.disabled = false;
    });
  }

  // Launch-core action: single-flight, renders into #launch-core-result,
  // toasts chip responses into the drawer-local notice slot.
  const launchBtn = document.getElementById('launch-core-btn');
  const launchOut = document.getElementById('launch-core-result');

  function renderLaunchResult(out, body) {
    if (!out) return;
    out.className = 'action-result shown';
    if (!body || typeof body !== 'object') {
      out.classList.add('err');
      out.textContent = '▸ ERROR · empty response';
      return;
    }
    if (body.ok) {
      out.classList.add('ok');
      out.textContent = `▸ Core sent · ${body.host || ''}`.trim();
      return;
    }
    if (body.chip) {
      // Chip responses (NOT READY) toast into the drawer notice slot;
      // the action-result slot stays empty for chip cases per spec.
      out.className = 'action-result';
      out.textContent = '';
      showNotice(body.chip, 'err');
      return;
    }
    out.classList.add('err');
    out.textContent = `▸ ERROR · ${body.error || 'unknown'}`;
  }

  if (launchBtn) {
    launchBtn.addEventListener('click', async () => {
      if (launchBtn.disabled) return;
      launchBtn.disabled = true;
      if (launchOut) {
        launchOut.className = 'action-result';
        launchOut.textContent = '';
      }
      let body = {};
      try {
        const res = await fetch('/ui/settings/action/launch-core', {
          method: 'POST',
          credentials: 'same-origin',
        });
        body = await res.json();
      } catch (err) {
        renderLaunchResult(launchOut, { ok: false, error: 'network error' });
        launchBtn.disabled = false;
        return;
      }
      renderLaunchResult(launchOut, body);
      launchBtn.disabled = false;
    });
  }

  // 4C: restore-defaults inline two-step confirm. Click ⚠ Reset… → button
  // row morphs to "[This wipes config.toml.] [Cancel] [Confirm reset]";
  // confirm POSTs; cancel or 10s armed timeout returns to idle.
  // DOM construction uses createElement + textContent + replaceChildren
  // rather than innerHTML — even though the prompt content is fully
  // static, modeling safe patterns here prevents an implementer from
  // later interpolating dynamic content into the same code path and
  // reintroducing an XSS surface.
  (function initRestoreDefaults() {
    const row = document.getElementById('restore-defaults-row');
    if (!row) return;
    const idleBtn = document.getElementById('restore-defaults-btn');
    const result = document.getElementById('restore-defaults-result');
    if (!idleBtn || !result) return;

    let armTimer = null;

    function toIdle() {
      if (armTimer) { clearTimeout(armTimer); armTimer = null; }
      row.classList.remove('confirming');
      const rightCell = idleBtn.parentElement;
      rightCell.replaceChildren(idleBtn, result);
      idleBtn.disabled = false;
    }

    function toArmed() {
      row.classList.add('confirming');
      const rightCell = idleBtn.parentElement;
      const prompt = document.createElement('span');
      prompt.className = 'confirm-prompt';
      prompt.textContent = 'This wipes config.toml. ';
      const cancelBtn = document.createElement('button');
      cancelBtn.className = 'action-btn cancel';
      cancelBtn.type = 'button';
      cancelBtn.textContent = 'Cancel';
      cancelBtn.addEventListener('click', toIdle);
      const confirmBtn = document.createElement('button');
      confirmBtn.className = 'action-btn confirm';
      confirmBtn.type = 'button';
      confirmBtn.textContent = 'Confirm reset';
      confirmBtn.addEventListener('click', fire);
      rightCell.replaceChildren(prompt, cancelBtn, confirmBtn, result);
      armTimer = setTimeout(toIdle, 10_000);
    }

    async function fire() {
      if (armTimer) { clearTimeout(armTimer); armTimer = null; }
      row.querySelectorAll('button').forEach(b => { b.disabled = true; });
      result.className = 'action-result';
      result.textContent = '';
      let body = {};
      try {
        const res = await fetch('/ui/settings/action/restore-defaults', {
          method: 'POST', credentials: 'same-origin'
        });
        body = await res.json().catch(() => ({}));
        if (res.ok && body.ok && body.scope === 'reboot') {
          toIdle();
          result.className = 'action-result shown ok';
          result.textContent = '▸ Defaults restored · restart the bridge to apply';
          noteReset();
          return;
        }
      } catch (_) {
        body = { chip: 'NETWORK ERROR' };
      }
      toIdle();
      if (body.chip) {
        showNotice(body.chip, 'err');
      } else if (body.error) {
        result.className = 'action-result shown err';
        result.textContent = `▸ ERROR · ${body.error}`;
      } else {
        result.className = 'action-result shown err';
        result.textContent = '▸ ERROR · unknown';
      }
    }

    idleBtn.addEventListener('click', toArmed);
  })();

  // Streams-refresh action handler: single-flight, renders result into
  // #streams-refresh-result. Toasts chip errors into the drawer notice slot.
  document.addEventListener('click', async (ev) => {
    const btn = ev.target.closest('button[data-settings-action="streams-refresh"]');
    if (!btn) return;
    ev.preventDefault();
    if (btn.disabled) return;
    btn.disabled = true;
    const slot = document.getElementById('streams-refresh-result');
    if (slot) {
      slot.textContent = '…';
      slot.classList.remove('ok', 'err', 'shown');
      slot.classList.add('shown');
    }
    try {
      const res = await fetch('/ui/settings/action/streams-refresh', { method: 'POST' });
      const payload = await res.json();
      if (slot) {
        if (payload.ok) {
          slot.textContent = payload.summary || 'Refreshed';
          slot.classList.add('ok');
        } else if (payload.chip) {
          showNotice(payload.chip, 'err');
          slot.textContent = '';
          slot.classList.remove('shown');
        } else if (payload.error) {
          slot.textContent = payload.error;
          slot.classList.add('err');
        }
      }
    } catch (e) {
      if (slot) {
        slot.textContent = 'Network error';
        slot.classList.add('err');
      }
    } finally {
      btn.disabled = false;
    }
  });

  // ─── Task 16: Link sub-section renderer + handlers ───────────────────────
  //
  // renderLinkView rebuilds a .settings-link container's inner DOM from a
  // LinkView object. Untrusted strings (error, linkedAs, code) go through
  // textContent — never innerHTML — so remote/operator text can't inject markup.

  function el(tag, cls, text) {
    const n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text != null) n.textContent = text;
    return n;
  }

  function renderLinkView(container, view) {
    container.setAttribute('data-link-kind', view.kind || '');
    container.setAttribute('data-link-phase', view.phase || '');
    container.replaceChildren();
    container.appendChild(el('h5', 'settings-subhead', 'Account'));

    if (view.phase === 'linked') {
      const line = el('div', 'link-line ok');
      line.appendChild(el('span', 'link-status', view.linkedAs ? `✓ Linked as ${view.linkedAs}` : '✓ Linked'));
      const btn = el('button', 'action-btn ghost', 'Unlink');
      btn.type = 'button'; btn.setAttribute('data-link-action', 'unlink');
      line.appendChild(btn);
      container.appendChild(line);
      if (view.error) container.appendChild(el('div', 'link-warn', view.error));
      return;
    }
    if (view.phase === 'pending') {
      if (view.kind === 'pin') {
        const wrap = el('div', 'link-pin-wrap');
        wrap.appendChild(el('div', 'help', 'Enter this code at plex.tv/link:'));
        wrap.appendChild(el('div', 'link-pin', view.code || ''));
        const c = el('div', 'link-count');
        c.setAttribute('data-link-expires', String(view.expiresInSec || 0));
        c.appendChild(document.createTextNode('expires in '));
        c.appendChild(el('span', 'link-count-val', String(view.expiresInSec || 0)));
        c.appendChild(document.createTextNode('s'));
        wrap.appendChild(c);
        wrap.appendChild(el('div', 'link-waiting', '● waiting for plex.tv…'));
        container.appendChild(wrap);
      } else {
        container.appendChild(el('div', 'link-waiting', '↻ Linking…'));
      }
      return;
    }
    if (view.phase === 'unlinked' && view.kind === 'pin') {
      const line = el('div', 'link-line');
      const left = el('div');
      left.appendChild(el('span', 'badge off', 'OFF · not linked'));
      left.appendChild(el('div', 'help', 'Link this bridge to your Plex account to receive casts.'));
      line.appendChild(left);
      const btn = el('button', 'action-btn', 'Link Plex Account');
      btn.type = 'button'; btn.setAttribute('data-link-action', 'start');
      line.appendChild(btn);
      container.appendChild(line);
      return;
    }
    if (view.kind === 'credential' && view.phase === 'unlinked' && view.needsServerURL) {
      container.appendChild(el('div', 'help', 'Set a Server URL in the fields below — it saves automatically — then link.'));
      return;
    }
    // credential unlinked-with-url OR error → form
    const form = el('form', 'link-credform');
    form.setAttribute('data-link-action', 'start');
    (view.fields || []).forEach((f) => {
      const row = el('div', 'field-row');
      row.appendChild(el('label', null, f.label));
      const inp = el('input', 'field-input');
      inp.type = f.kind === 'secret' ? 'password' : 'text';
      inp.setAttribute('data-link-field', f.key);
      inp.setAttribute('name', f.key);
      inp.setAttribute('autocomplete', 'off');
      row.appendChild(inp);
      row.appendChild(el('span'));
      form.appendChild(row);
    });
    if (view.error) form.appendChild(el('div', 'link-warn', view.error));
    const actionRow = el('div', 'field-row action-row');
    actionRow.appendChild(el('label'));
    const submit = el('button', 'action-btn', 'Link ▸');
    submit.type = 'submit'; submit.setAttribute('data-link-submit', '');
    actionRow.appendChild(submit);
    actionRow.appendChild(el('span'));
    form.appendChild(actionRow);
    container.appendChild(form);
  }

  function adapterOfLink(node) {
    const sec = node.closest('[data-adapter-section]');
    return sec ? sec.getAttribute('data-adapter-section') : null;
  }

  async function postLink(adapter, action, body) {
    const res = await fetch(`/ui/settings/adapter/${encodeURIComponent(adapter)}/link/${action}`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: body ? body.toString() : '',
    });
    return res.json();
  }

  // Start (PIN button or credential form submit) + Unlink, delegated.
  document.addEventListener('click', async (ev) => {
    const startBtn = ev.target.closest('button[data-link-action="start"]');
    const unlinkBtn = ev.target.closest('button[data-link-action="unlink"]');
    if (!startBtn && !unlinkBtn) return;
    ev.preventDefault();
    const btn = startBtn || unlinkBtn;
    if (btn.disabled) return;
    const container = btn.closest('.settings-link');
    const adapter = adapterOfLink(btn);
    if (!adapter) return;
    btn.disabled = true;
    try {
      const payload = await postLink(adapter, unlinkBtn ? 'unlink' : 'start', null);
      if (payload.ok && payload.view) {
        renderLinkView(container, payload.view);
        if (unlinkBtn) {
          stopPoll(adapter); // cancel any active PIN poll on successful unlink
        } else if (payload.view.phase === 'pending' && payload.view.kind === 'pin') {
          startPoll(adapter, container);
        }
      } else if (payload.chip) {
        showNotice(payload.chip, 'err');
      }
    } catch (e) {
      showNotice('NETWORK ERROR', 'err');
    } finally {
      btn.disabled = false;
    }
  });

  document.addEventListener('submit', async (ev) => {
    const form = ev.target.closest('form.link-credform');
    if (!form) return;
    ev.preventDefault();
    const container = form.closest('.settings-link');
    const adapter = adapterOfLink(form);
    if (!adapter) return;
    // Capture the field definitions before the optimistic repaint destroys the
    // live form, so we can rebuild it (submit re-enabled, inputs cleared) if the
    // link fails — otherwise "Linking…" stays stuck with no way to retry.
    const fields = Array.from(form.querySelectorAll('[data-link-field]')).map((inp) => {
      const row = inp.closest('.field-row');
      const label = row && row.querySelector('label');
      return {
        key: inp.getAttribute('data-link-field'),
        label: label ? label.textContent : inp.getAttribute('data-link-field'),
        kind: inp.type === 'password' ? 'secret' : 'text',
      };
    });
    const body = new URLSearchParams();
    form.querySelectorAll('[data-link-field]').forEach((inp) => body.set(inp.getAttribute('data-link-field'), inp.value));
    // Optimistic "Linking…" — rebuilds form with empty inputs (passwords cleared).
    renderLinkView(container, { kind: 'credential', phase: 'pending' });
    try {
      const payload = await postLink(adapter, 'start', body);
      if (payload.ok && payload.view) {
        renderLinkView(container, payload.view); // linked, or error with the form
      } else {
        // chip (BUSY/NOT READY) or {ok:false,error}: restore the form so the
        // operator can retry instead of being stranded on "Linking…".
        if (payload.chip) showNotice(payload.chip, 'err');
        renderLinkView(container, { kind: 'credential', phase: 'error', error: payload.error || '', fields });
      }
    } catch (e) {
      showNotice('NETWORK ERROR', 'err');
      renderLinkView(container, { kind: 'credential', phase: 'error', error: 'Network error', fields });
    }
  });

  // ─── Task 17: PIN poll controller ────────────────────────────────────────
  //
  // One poller per adapter. Uses setTimeout (never setInterval) so a slow
  // network response cannot stack concurrent requests. Stops on terminal
  // phase (linked|error), on expiry (expiresInSec ≤ 0), on explicit
  // stopPoll/stopAllPolls, or when the drawer/Adapters pane is hidden.

  // pollers: adapter name → { container, stopped, timer }
  const pollers = {};

  async function pollOnce(adapter) {
    const p = pollers[adapter];
    if (!p || p.stopped) return;
    let payload;
    try {
      const res = await fetch(
        `/ui/settings/adapter/${encodeURIComponent(adapter)}/link/status`,
        { method: 'GET' }
      );
      payload = await res.json();
    } catch (e) {
      // Transient network error — keep polling until expiry.
      scheduleNextPoll(adapter);
      return;
    }
    // The drawer/pane may have closed (stopAllPolls) during the await — don't
    // repaint a now-hidden container with a late response.
    if (p.stopped) return;
    if (!payload.ok || !payload.view) { stopPoll(adapter); return; }
    renderLinkView(p.container, payload.view);
    const v = payload.view;
    // Stop priority: (1) terminal phase, (2) expiry; unlink + pane-close
    // are handled by stopPoll/stopAllPolls callers.
    if (v.phase === 'linked' || v.phase === 'error' || (v.expiresInSec || 0) <= 0) {
      stopPoll(adapter);
      return;
    }
    scheduleNextPoll(adapter);
  }

  function scheduleNextPoll(adapter) {
    const p = pollers[adapter];
    if (!p || p.stopped) return;
    p.timer = setTimeout(() => pollOnce(adapter), 2000);
  }

  function startPoll(adapter, container) {
    // Single-flight: no-op if already polling.
    if (pollers[adapter] && !pollers[adapter].stopped) return;
    pollers[adapter] = { container, stopped: false, timer: null };
    scheduleNextPoll(adapter);
  }

  function stopPoll(adapter) {
    const p = pollers[adapter];
    if (!p) return;
    p.stopped = true;
    if (p.timer) { clearTimeout(p.timer); p.timer = null; }
  }

  function stopAllPolls() {
    Object.keys(pollers).forEach(stopPoll);
  }

  // Expose internals for Tasks 25-27 and tests.
  window.Chassis.settings.markSaved = (el) => { if (el && saved.has(el)) markSaved(el, read(el)); };
  window.Chassis.settings.showNotice = showNotice;
  window.Chassis.settings.flashSaved = flashSaved;
  window.Chassis.settings.labelFor = labelFor;
  window.Chassis.settings.clearNotice = clearNotice;
  window.Chassis.settings.renderLinkView = renderLinkView;
  // Task 17 — poll controller (used by Task 16 handlers + tests).
  window.Chassis.settings.startPoll = startPoll;
  window.Chassis.settings.stopPoll = stopPoll;
  window.Chassis.settings.stopAllPolls = stopAllPolls;
  // Test hooks — deterministic control without real timers.
  window.Chassis.settings.__pollTick = (adapter) => pollOnce(adapter);
  window.Chassis.settings.__pollActive = (adapter) => !!(pollers[adapter] && !pollers[adapter].stopped);
})();

// 4F — URL host tag-list. Whole-list replace on every add/remove.
function urlHostEditor() {
  return document.querySelector('[data-host-editor="url"]');
}

function currentHostSet() {
  const ed = urlHostEditor();
  if (!ed) return [];
  return Array.from(ed.querySelectorAll('.tag[data-host]'))
    .map((t) => t.getAttribute('data-host'));
}

async function putHosts(hosts) {
  const ed = urlHostEditor();
  const errEl = ed ? ed.querySelector('[data-host-err]') : null;
  if (errEl) { errEl.hidden = true; errEl.textContent = ''; }
  try {
    const res = await fetch('/ui/settings/adapter/url/hosts', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ hosts }),
    });
    const payload = await res.json();
    if (!payload.ok) {
      if (payload.errors && payload.errors.hosts && errEl) {
        errEl.textContent = payload.errors.hosts;
        errEl.hidden = false;
      } else if (payload.chip) {
        window.Chassis.settings.showNotice(payload.chip, 'err');
      }
      return false;
    }
    renderHostTags(payload.hosts || []);
    if (ed) window.Chassis.settings.flashSaved?.(ed.querySelector('.tag-list') || ed);
    return true;
  } catch (e) {
    window.Chassis.settings.showNotice('NETWORK ERROR', 'err');
    return false;
  }
}

function renderHostTags(hosts) {
  const ed = urlHostEditor();
  if (!ed) return;
  const list = ed.querySelector('.tag-list');
  const addBtn = list.querySelector('.tag.add');
  list.querySelectorAll('.tag[data-host]').forEach((t) => t.remove());
  for (const h of hosts) {
    const span = document.createElement('span');
    span.className = 'tag';
    span.setAttribute('data-host', h);
    span.textContent = h;
    const x = document.createElement('button');
    x.type = 'button';
    x.className = 'x';
    x.setAttribute('data-remove-host', h);
    x.setAttribute('aria-label', `Remove ${h}`);
    x.textContent = '✕';
    span.appendChild(x);
    list.insertBefore(span, addBtn);
  }
}

document.addEventListener('click', (ev) => {
  const rm = ev.target.closest('[data-remove-host]');
  if (rm && urlHostEditor() && urlHostEditor().contains(rm)) {
    ev.preventDefault();
    const host = rm.getAttribute('data-remove-host');
    putHosts(currentHostSet().filter((h) => h !== host));
    return;
  }
  const add = ev.target.closest('[data-add-host]');
  if (add && urlHostEditor() && urlHostEditor().contains(add)) {
    ev.preventDefault();
    showHostAddForm(true);
    return;
  }
  const ok = ev.target.closest('[data-host-add-confirm]');
  if (ok && urlHostEditor() && urlHostEditor().contains(ok)) {
    ev.preventDefault();
    submitHostAddForm();
    return;
  }
  const cancel = ev.target.closest('[data-host-add-cancel]');
  if (cancel && urlHostEditor() && urlHostEditor().contains(cancel)) {
    ev.preventDefault();
    showHostAddForm(false);
  }
});

// Inline "add host" field — replaces the native prompt(), which broke the
// chassis visually and stranded keyboard users outside the drawer.
function showHostAddForm(open) {
  const ed = urlHostEditor();
  if (!ed) return;
  const form = ed.querySelector('[data-host-add-form]');
  const addBtn = ed.querySelector('[data-add-host]');
  const input = ed.querySelector('[data-host-add-input]');
  if (!form || !addBtn || !input) return;
  form.hidden = !open;
  addBtn.hidden = open;
  if (open) {
    input.value = '';
    input.focus();
  } else {
    addBtn.focus();
  }
}

async function submitHostAddForm() {
  const ed = urlHostEditor();
  const input = ed && ed.querySelector('[data-host-add-input]');
  if (!input) return;
  const host = input.value.trim();
  if (!host) { showHostAddForm(false); return; }
  const set = currentHostSet();
  if (set.includes(host)) { showHostAddForm(false); return; }
  if (await putHosts(set.concat([host]))) showHostAddForm(false);
}

document.addEventListener('keydown', (ev) => {
  const input = ev.target.closest && ev.target.closest('[data-host-add-input]');
  if (!input) return;
  if (ev.key === 'Enter') {
    ev.preventDefault();
    submitHostAddForm();
  } else if (ev.key === 'Escape') {
    // Cancel the field without also closing the whole drawer: capture
    // phase + preventDefault runs before the drawer's Escape handler,
    // which skips defaultPrevented events.
    ev.preventDefault();
    showHostAddForm(false);
  }
}, true);

// Local Files — library editor + browse drawer.
function localFilesSection() {
  return document.querySelector('[data-adapter-section="localfiles"]');
}

function localFilesLibraryRows() {
  const sec = localFilesSection();
  if (!sec) return [];
  return Array.from(sec.querySelectorAll('[data-localfiles-library-row]'));
}

function localFilesLibraries() {
  return localFilesLibraryRows().map((row) => ({
    name: (row.querySelector('[data-localfiles-library-name]')?.value || '').trim(),
    root: (row.querySelector('[data-localfiles-library-root]')?.value || '').trim(),
  })).filter((lib) => lib.name || lib.root);
}

function localFilesErr(kind) {
  const sec = localFilesSection();
  return sec ? sec.querySelector(`[data-localfiles-${kind}-err]`) : null;
}

function clearLocalFilesErr(kind) {
  const err = localFilesErr(kind);
  if (!err) return;
  err.hidden = true;
  err.textContent = '';
}

function paintLocalFilesErr(kind, msg) {
  const err = localFilesErr(kind);
  if (!err) return;
  err.textContent = msg;
  err.hidden = false;
}

function lfEl(tag, cls, text) {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  if (text != null) node.textContent = text;
  return node;
}

function renderLocalFilesLibraries(libs) {
  const sec = localFilesSection();
  const list = sec ? sec.querySelector('[data-localfiles-library-list]') : null;
  const add = list ? list.querySelector('[data-localfiles-add-library]') : null;
  if (!list || !add) return;
  list.querySelectorAll('[data-localfiles-library-row]').forEach((row) => row.remove());
  (libs || []).forEach((lib) => {
    const row = lfEl('div', 'localfiles-library-row');
    row.setAttribute('data-localfiles-library-row', '');
    const name = lfEl('input', 'field-input');
    name.setAttribute('data-localfiles-library-name', '');
    name.setAttribute('placeholder', 'Name');
    name.setAttribute('autocomplete', 'off');
    name.setAttribute('aria-label', 'Library name');
    name.value = lib.name || '';
    const root = lfEl('input', 'field-input path');
    root.setAttribute('data-localfiles-library-root', '');
    root.setAttribute('placeholder', '/media/movies');
    root.setAttribute('autocomplete', 'off');
    root.setAttribute('aria-label', 'Library folder');
    root.value = lib.root || '';
    const rm = lfEl('button', 'action-btn ghost', 'Remove');
    rm.type = 'button';
    rm.setAttribute('data-localfiles-remove-library', '');
    row.append(name, root, rm);
    list.insertBefore(row, add);
  });

  const select = sec.querySelector('[data-localfiles-browse-lib]');
  if (select) {
    const current = select.value || '';
    select.replaceChildren();
    (libs || []).forEach((lib) => {
      const opt = lfEl('option', null, lib.name || '');
      opt.value = lib.name || '';
      select.appendChild(opt);
    });
    if ((libs || []).some((lib) => (lib.name || '') === current)) {
      select.value = current;
    } else if ((libs || []).length > 0) {
      select.value = (libs[0].name || '');
    }
  }
}

let localFilesSavePromise = null;

async function saveLocalFilesLibraries() {
  if (localFilesSavePromise) return localFilesSavePromise;
  localFilesSavePromise = (async () => {
    clearLocalFilesErr('library');
    try {
      const res = await fetch('/ui/settings/adapter/localfiles/libraries', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ libraries: localFilesLibraries() }),
      });
      const payload = await res.json().catch(() => ({}));
      if (!payload.ok) {
        if (payload.errors) {
          paintLocalFilesErr('library', Object.values(payload.errors)[0] || 'invalid library');
        } else if (payload.chip) {
          window.Chassis.settings.showNotice(payload.chip, 'err');
        }
        return false;
      }
      const libraries = payload.libraries || [];
      renderLocalFilesLibraries(libraries);
      window.Chassis?.localFiles?.setLibraries?.(libraries);
      const libRow = document.querySelector('[data-localfiles-libraries]');
      if (libRow) window.Chassis.settings.flashSaved?.(libRow);
      return true;
    } catch (_) {
      window.Chassis.settings.showNotice('NETWORK ERROR', 'err');
      return false;
    }
  })();
  try {
    return await localFilesSavePromise;
  } finally {
    localFilesSavePromise = null;
  }
}

function localFilesModal() {
  const sec = localFilesSection();
  return sec ? sec.querySelector('[data-localfiles-browse-modal]') : null;
}

let localFilesPath = '';

async function browseLocalFiles(path) {
  const sec = localFilesSection();
  if (!sec) return;
  const lib = sec.querySelector('[data-localfiles-browse-lib]')?.value || '';
  if (!lib) {
    paintLocalFilesErr('browse', 'no library selected');
    return;
  }
  clearLocalFilesErr('browse');
  const body = new URLSearchParams();
  body.set('lib', lib);
  body.set('path', path || '');
  try {
    const res = await fetch('/ui/settings/adapter/localfiles/browse', {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: body.toString(),
    });
    const payload = await res.json().catch(() => ({}));
    if (!payload.ok) {
      paintLocalFilesErr('browse', payload.error || payload.chip || 'browse failed');
      return;
    }
    localFilesPath = path || '';
    renderLocalFilesEntries(payload.entries || []);
    const crumb = sec.querySelector('[data-localfiles-breadcrumb]');
    if (crumb) crumb.textContent = `/${localFilesPath}`;
    const modal = localFilesModal();
    if (modal) {
      modal.hidden = false;
      modal.classList.add('localfiles-open');
    }
  } catch (_) {
    window.Chassis.settings.showNotice('NETWORK ERROR', 'err');
  }
}

function renderLocalFilesEntries(entries) {
  const modal = localFilesModal();
  const grid = modal ? modal.querySelector('[data-localfiles-entries]') : null;
  if (!grid) return;
  grid.replaceChildren();
  if (localFilesPath) {
    const up = lfEl('button', 'ch-card', '..');
    up.type = 'button';
    up.setAttribute('data-localfiles-dir', localFilesPath.split('/').slice(0, -1).join('/'));
    grid.appendChild(up);
  }
  entries.forEach((entry) => {
    const btn = lfEl('button', 'ch-card', entry.name || entry.rel || '');
    btn.type = 'button';
    if (entry.is_dir) {
      btn.setAttribute('data-localfiles-dir', entry.rel || '');
    } else if (entry.playable) {
      btn.setAttribute('data-localfiles-file', entry.rel || '');
      if (entry.duration_s) btn.appendChild(lfEl('span', 'help', ` ${Math.round(entry.duration_s)}s`));
    } else {
      btn.disabled = true;
    }
    grid.appendChild(btn);
  });
}

async function castLocalFile(path) {
  if (window.Chassis?.setupBlocked?.()) return;
  const sec = localFilesSection();
  if (!sec) return;
  const lib = sec.querySelector('[data-localfiles-browse-lib]')?.value || '';
  const body = new URLSearchParams();
  body.set('lib', lib);
  body.set('path', path);
  try {
    const res = await fetch('/ui/settings/adapter/localfiles/cast', {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: body.toString(),
    });
    const payload = await res.json().catch(() => ({}));
    if (!payload.ok) {
      paintLocalFilesErr('browse', payload.error || payload.chip || 'cast failed');
      return;
    }
    window.Chassis.settings.showNotice('CAST STARTED', 'ok');
    const modal = localFilesModal();
    if (modal) {
      modal.classList.remove('localfiles-open');
      modal.hidden = true;
    }
  } catch (_) {
    window.Chassis.settings.showNotice('NETWORK ERROR', 'err');
  }
}

document.addEventListener('click', async (ev) => {
  const add = ev.target.closest('[data-localfiles-add-library]');
  if (add && localFilesSection()?.contains(add)) {
    ev.preventDefault();
    renderLocalFilesLibraries(localFilesLibraries().concat([{ name: '', root: '' }]));
    return;
  }
  const rm = ev.target.closest('[data-localfiles-remove-library]');
  if (rm && localFilesSection()?.contains(rm)) {
    ev.preventDefault();
    rm.closest('[data-localfiles-library-row]')?.remove();
    saveLocalFilesLibraries();
    return;
  }
  const open = ev.target.closest('[data-localfiles-open-browser]');
  if (open && localFilesSection()?.contains(open)) {
    ev.preventDefault();
    if (await saveLocalFilesLibraries()) browseLocalFiles('');
    return;
  }
  const close = ev.target.closest('[data-localfiles-close-browser]');
  if (close && localFilesSection()?.contains(close)) {
    ev.preventDefault();
    const modal = localFilesModal();
    if (modal) {
      modal.classList.remove('localfiles-open');
      modal.hidden = true;
    }
    return;
  }
  const dir = ev.target.closest('[data-localfiles-dir]');
  if (dir && localFilesSection()?.contains(dir)) {
    ev.preventDefault();
    browseLocalFiles(dir.getAttribute('data-localfiles-dir') || '');
    return;
  }
  const file = ev.target.closest('[data-localfiles-file]');
  if (file && localFilesSection()?.contains(file)) {
    ev.preventDefault();
    castLocalFile(file.getAttribute('data-localfiles-file') || '');
  }
});

document.addEventListener('blur', (ev) => {
  const inp = ev.target.closest && ev.target.closest('[data-localfiles-library-name], [data-localfiles-library-root]');
  if (!inp || !localFilesSection()?.contains(inp)) return;
  saveLocalFilesLibraries();
}, true);
// 4F — URL cookies widget. Explicit Save/Clear; repaint pill from response.
function urlCookies() {
  return document.querySelector('[data-cookies="url"]');
}

function paintCookiePill(cookie) {
  const w = urlCookies();
  if (!w) return;
  const pill = w.querySelector('[data-cookies-pill]');
  if (!pill) return;
  if (cookie && cookie.loaded) {
    pill.classList.remove('dim');
    pill.textContent = `${cookie.bytes} B · set ${cookie.set_at}`;
  } else {
    pill.classList.add('dim');
    pill.textContent = 'not loaded';
  }
}

async function postCookies(path, body, contentType) {
  const w = urlCookies();
  const errEl = w ? w.querySelector('[data-cookies-err]') : null;
  if (errEl) { errEl.hidden = true; errEl.textContent = ''; }
  try {
    const res = await fetch(path, {
      method: 'POST',
      headers: contentType ? { 'Content-Type': contentType } : {},
      body,
    });
    const payload = await res.json();
    if (!payload.ok) {
      if (payload.errors && payload.errors.cookies && errEl) {
        errEl.textContent = payload.errors.cookies;
        errEl.hidden = false;
      } else if (payload.chip) {
        window.Chassis.settings.showNotice(payload.chip, 'err');
      }
      return;
    }
    paintCookiePill(payload.cookie);
    if (w) window.Chassis.settings.flashSaved?.(w);
  } catch (e) {
    window.Chassis.settings.showNotice('NETWORK ERROR', 'err');
  }
}

document.addEventListener('click', (ev) => {
  const save = ev.target.closest('[data-cookies-save]');
  if (save && urlCookies() && urlCookies().contains(save)) {
    ev.preventDefault();
    const text = urlCookies().querySelector('[data-cookies-text]');
    const body = new URLSearchParams();
    body.set('cookies', text ? text.value : '');
    postCookies('/ui/settings/adapter/url/cookies', body.toString(),
      'application/x-www-form-urlencoded');
    return;
  }
  const clear = ev.target.closest('[data-cookies-clear]');
  if (clear && urlCookies() && urlCookies().contains(clear)) {
    ev.preventDefault();
    postCookies('/ui/settings/adapter/url/cookies/clear', null, null);
    const text = urlCookies().querySelector('[data-cookies-text]');
    if (text) text.value = '';
  }
});
