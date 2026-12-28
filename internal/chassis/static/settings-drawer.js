// settings-drawer.js: everything the setup screen saves.
//   - one save path for every control (commit), with its message beside it
//   - what is waiting for a restart
//   - actions: test connection, load core, refresh, reset
//   - account linking, site list, cookies, library folders
// settings-nav.js moves between the pages and draws the menu.
//
// IMPORTANT: Sec-Fetch-Site is browser-controlled (forbidden request
// header). Client code must NOT attempt to set it.

(function () {
  'use strict';
  const drawer = document.querySelector('.settings-panel');
  if (!drawer) return;

  window.Chassis = window.Chassis || {};
  window.Chassis.settings = {}; // shared namespace for sub-modules

  // Notify setup.js that a setting was saved; setup.js uses this to refresh
  // the first-run checklist status after bridge/adapter field saves.
  function notifySettingsSaved() {
    document.dispatchEvent(new CustomEvent('chassis:settings-saved'));
  }
  // Tell the menu that a value, an error or a pending restart changed.
  function stateChanged() {
    document.dispatchEvent(new CustomEvent('chassis:settings-state'));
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

  function rowOf(el) { return el.closest('.field-row'); }

  function node(tag, cls, text) {
    const n = document.createElement(tag);
    if (cls) n.className = cls;
    if (text != null) n.textContent = text;
    return n;
  }
  function key(cls, text, onClick) {
    const b = node('button', cls, text);
    b.type = 'button';
    b.addEventListener('click', onClick);
    return b;
  }

  // ─── The message beside a control ─────────────────────────────────────────
  // One slot per row says the most important thing about it: a question, a
  // refused value, a waiting restart, a save, or else when a change applies.
  const errs = new Map(); // control -> what went wrong
  const asks = new Set(); // controls waiting for "Save and stop"
  const fresh = new Map(); // controls saved a moment ago -> timer
  function paint(el) {
    const row = rowOf(el);
    const slot = row && row.querySelector('.field-msg');
    if (!slot) return;
    row.classList.toggle('has-err', errs.has(el));
    if (errs.has(el)) el.setAttribute('aria-invalid', 'true');
    else el.removeAttribute('aria-invalid');
    let kids = [];
    if (asks.has(el)) {
      kids = [askBox(el)];
    } else if (errs.has(el)) {
      const line = node('div', 'field-err');
      line.append(node('i', 'msg-icon warn'), node('span', '', errs.get(el)));
      if (!isChoice(el) && read(el) !== saved.get(el)) line.append(key('setup-link', 'Undo', () => { undo(el); if (el.focus) el.focus(); }));
      kids = [line];
    } else if (isPending(el)) {
      const line = node('div', 'field-wait');
      line.append(node('i', 'msg-icon wait'),
        node('span', '', `Saved. Waiting for a restart; still using ${shown(el.dataset.running)}.`));
      kids = [line];
    } else if (fresh.has(el)) {
      kids = [savedLine()];
    } else if (noteFor(el)) {
      kids = [node('p', 'field-note', noteFor(el))];
    }
    slot.replaceChildren(...kids);
  }
  function savedLine() {
    const line = node('div', 'field-ok');
    line.append(node('i', 'msg-icon ok'), node('span', '', 'Saved'));
    return line;
  }
  function noteFor(el) {
    if (el.dataset.scope === 'reboot') return 'Takes effect after a restart.';
    if (el.dataset.scope === 'next') return 'Applies the next time you play.';
    return stopsPlayback(el) ? 'Changing this stops playback.' : '';
  }
  function shown(value) { return value === '' ? 'the default' : value; }

  function undo(el) {
    write(el, saved.get(el));
    errs.delete(el);
    asks.delete(el);
    paint(el);
    stateChanged();
  }

  // What to type instead. The bridge's own words are for its log.
  const FIXES = {
    mister_host: 'That isn’t a valid address. Use an IP like 192.168.1.50 or a name like mister.local.',
    host_ip: 'That isn’t a valid address. Use an IP like 192.168.1.20, or leave it empty.',
    listen_port: 'Use 0, or a number from 1024 to 65535.',
  };
  function explain(el, msg) {
    const lo = el.getAttribute('min');
    const hi = el.getAttribute('max');
    let text = FIXES[keyOf(el)];
    if (!text && /required|not be empty/i.test(msg)) text = 'This can’t be empty.';
    if (!text && lo !== null && hi !== null) text = `Enter a number from ${lo} to ${hi}.`;
    if (!text) {
      text = msg.charAt(0).toUpperCase() + msg.slice(1);
      if (!/[.!?]$/.test(text)) text += '.';
    }
    // Nothing was typed: another setting needs this one filled in.
    if (isChoice(el) || read(el) === saved.get(el)) return text;
    return `${text} Still using ${shown(saved.get(el))}.`;
  }

  // Notice slot (#settings-notice), for trouble that has no field.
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

  // Human label for a control, led by its source's name ("Plex: Player
  // name") because several sources have fields called the same.
  function labelFor(el) {
    const labelEl = rowOf(el)?.querySelector('.field-label');
    const text = labelEl?.textContent?.trim() || el.getAttribute('aria-label') || el.getAttribute('name') || 'Setting';
    const source = el.closest('[data-source]')?.querySelector('.page-title')?.textContent?.trim();
    return source && !text.includes(source) ? `${source}: ${text}` : text;
  }

  // "Saved" beside anything in a row, for the lists and boxes that are not a
  // single control.
  function flashSaved(el) {
    const slot = rowOf(el)?.querySelector('.field-msg');
    if (slot) {
      slot.replaceChildren(savedLine());
      clearTimeout(slot.savedTimer);
      slot.savedTimer = setTimeout(() => slot.replaceChildren(), 2500);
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
  function isPending(el) {
    return el.dataset.running !== undefined && saved.has(el) && saved.get(el) !== el.dataset.running;
  }
  function pendingRestart() {
    return Array.from(drawer.querySelectorAll('[data-running]')).filter(isPending);
  }
  function pendingLink(href, text) {
    const a = node('a', '', text);
    a.setAttribute('href', href);
    return a;
  }
  function renderPendingRestart() {
    const links = resetPending
      ? [pendingLink('#setup/system/reset', 'all settings (reset to defaults)')]
      : pendingRestart().map((el) => pendingLink(
        `#setup/${el.closest('[data-page]')?.dataset.page || ''}/${encodeURIComponent(keyOf(el))}`, labelFor(el)));
    if (restartBar) restartBar.hidden = links.length === 0;
    if (restartList) restartList.replaceChildren(...links.flatMap((a, i) => (i ? [', ', a] : [a])));
    document.querySelectorAll('[data-setup-lamp]').forEach((lamp) => { lamp.hidden = links.length === 0; });
  }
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
      const next = active ? { source: data.source || '', ref: data.adapterRef || '' } : null;
      if (JSON.stringify(next) === JSON.stringify(onAir)) return;
      onAir = next;
      saved.forEach((_, el) => { if (el.dataset.stops) paint(el); });
      stateChanged();
    });
  }
  function airing(source) {
    return !!onAir && (onAir.source === source || onAir.ref.startsWith(source + ':'));
  }
  function stopsPlayback(el) {
    if (!el.dataset.stops || !onAir) return false;
    return el.dataset.stops === 'any' || airing(el.dataset.adapter || 'streams');
  }

  function askBox(el) {
    const box = node('div', 'field-ask');
    box.setAttribute('role', 'group');
    box.setAttribute('aria-label', 'Confirm change');
    const line = node('div', 'field-line');
    line.append(
      key('setup-key small go', 'Save and stop', () => commit(el, true)),
      key('setup-key small', 'Keep playing', () => { undo(el); if (el.focus) el.focus(); }));
    box.append(node('p', '', 'Saving this stops what’s playing.'), line);
    return box;
  }
  function ask(el) {
    asks.add(el);
    paint(el);
    announce('Saving this stops what’s playing. Choose Save and stop, or Keep playing.');
  }

  // ─── Saving ───────────────────────────────────────────────────────────────
  // commit saves one control. A second change while the first is on its way
  // waits its turn, so the last value always wins.
  const saving = new Set();
  const again = new Set();
  async function commit(el, confirmed) {
    if (saving.has(el)) { again.add(el); return; }
    const value = read(el);
    asks.delete(el);
    if (value === saved.get(el)) {
      if (errs.delete(el)) stateChanged();
      paint(el);
      return;
    }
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
      clearTimeout(fresh.get(el));
      fresh.set(el, setTimeout(() => { fresh.delete(el); paint(el); }, 2500));
      paint(el);
      announce(`${labelFor(el)} saved${isPending(el) ? '. Restart needed.' : ''}`);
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
    errs.delete(el);
    // A switch refused over another field has nothing left to complain about.
    const page = el.closest('[data-page]');
    errs.forEach((_, other) => {
      if (isChoice(other) && other.closest('[data-page]') === page) { errs.delete(other); paint(other); }
    });
    paint(el);
    clearNotice();
    syncDependents();
    renderPendingRestart();
    stateChanged();
    notifySettingsSaved();
  }

  function showSaveFailure(el, res) {
    // A switch or a choice shows what is in force, never a refused value. A
    // typed value stays, so it can be corrected.
    if (isChoice(el)) write(el, saved.get(el));
    const errors = res.errors || {};
    if (errors[keyOf(el)]) {
      fail(el, explain(el, errors[keyOf(el)]));
      return;
    }
    // Refused over another field, e.g. enabling Jellyfin before its server
    // address is set: mark that field too and say why here, so a switch never
    // snaps back unexplained.
    const lines = Object.entries(errors).map(([name, msg]) => {
      const other = el.dataset.adapter
        ? drawer.querySelector(`[data-adapter="${CSS.escape(el.dataset.adapter)}"][name="${CSS.escape(name)}"]`)
        : drawer.querySelector(`[data-field="${CSS.escape(name)}"]`);
      if (!other) return `${name}: ${msg}`;
      const why = explain(other, msg);
      errs.set(other, why);
      paint(other);
      return `${rowOf(other)?.querySelector('.field-label')?.textContent?.trim() || name}: ${why}`;
    });
    fail(el, lines.length ? `Not saved. ${lines.join(' ')}` : noticeText(res.chip || res.error || 'WRITE FAILED'));
  }
  function fail(el, text) {
    errs.set(el, text);
    paint(el);
    announce(`${labelFor(el)} not saved. ${text}`);
    stateChanged();
  }

  // Rows that only matter for another setting's value (data-when="key=a,b").
  function syncDependents() {
    drawer.querySelectorAll('[data-when]').forEach((row) => {
      const [name, values] = row.dataset.when.split('=');
      const el = drawer.querySelector(`[data-field="${name}"]`);
      if (el) row.hidden = !values.split(',').includes(saved.get(el));
    });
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
    const el = controlOf(ev);
    if (!el || isChoice(el)) return;
    if (ev.key === 'Enter') commit(el);
    // First Escape puts the saved value back; the next one closes setup.
    if (ev.key === 'Escape' && (read(el) !== saved.get(el) || errs.has(el))) {
      ev.preventDefault();
      undo(el);
    }
  });
  document.addEventListener('click', (ev) => {
    const el = controlOf(ev);
    if (!el || !isSwitch(el) || el.disabled) return;
    ev.preventDefault();
    write(el, read(el) === 'true' ? 'false' : 'true');
    commit(el);
  });

  saved.forEach((_, el) => paint(el));
  syncDependents();
  renderPendingRestart();

  // ─── Actions ──────────────────────────────────────────────────────────────
  function showResult(out, ok, text) {
    if (!out) return;
    out.className = `action-result shown ${ok ? 'ok' : 'err'}`;
    out.textContent = text;
  }
  // runAction posts once at a time and says what came of it beside the button.
  function wireAction(btn, out, url, busy, describe) {
    if (!btn) return;
    btn.addEventListener('click', async () => {
      if (btn.disabled) return;
      btn.disabled = true;
      if (out) {
        out.className = 'action-result shown';
        out.textContent = busy;
      }
      let res;
      try {
        res = await (await fetch(url, { method: 'POST', credentials: 'same-origin' })).json();
      } catch (_) {
        res = { chip: 'NETWORK ERROR' };
      }
      if (res.ok) showResult(out, true, describe(res));
      else showResult(out, false, res.chip ? noticeText(res.chip) : describe(res));
      btn.disabled = false;
    });
  }
  wireAction(document.getElementById('probe-mister-btn'), document.getElementById('probe-mister-result'),
    '/ui/settings/action/probe-mister', 'Waiting for the MiSTer…', (res) => {
      if (res.ok) return `The MiSTer answered in ${res.latency_ms.toFixed(1)} ms (${res.host}:${res.port}).`;
      if (res.error === 'timeout') return 'No answer. Check the address and port, and that the Groovy core is running.';
      return `The test failed: ${res.error || 'unknown error'}.`;
    });
  wireAction(document.getElementById('launch-core-btn'), document.getElementById('launch-core-result'),
    '/ui/settings/action/launch-core', 'Loading…', (res) => (
      res.ok ? `Core loaded on ${res.host}.` : `The core didn’t load: ${res.error || 'unknown error'}.`));

  // Reset asks first, in place.
  (function initRestoreDefaults() {
    const btn = document.getElementById('restore-defaults-btn');
    const out = document.getElementById('restore-defaults-result');
    if (!btn || !out) return;
    const box = node('div', 'field-ask');
    const line = node('div', 'field-line');
    const close = () => { box.remove(); btn.hidden = false; btn.focus(); };
    line.append(key('setup-key small danger', 'Reset settings', fire), key('setup-key small', 'Cancel', close));
    box.append(node('p', '', 'Reset every setting to its default?'), line);
    btn.addEventListener('click', () => {
      btn.hidden = true;
      out.className = 'action-result';
      btn.insertAdjacentElement('afterend', box);
      line.querySelector('button').focus();
    });
    async function fire() {
      let res = {};
      try {
        const r = await fetch('/ui/settings/action/restore-defaults', { method: 'POST', credentials: 'same-origin' });
        res = await r.json().catch(() => ({}));
      } catch (_) {
        res = { chip: 'NETWORK ERROR' };
      }
      close();
      if (res.ok) {
        showResult(out, true, 'Defaults restored. Restart the bridge to load them.');
        noteReset();
        stateChanged();
      } else {
        showResult(out, false, noticeText(res.chip || res.error || 'WRITE FAILED'));
      }
    }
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
      slot.textContent = 'Refreshing…';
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
          slot.textContent = noticeText(payload.chip);
          slot.classList.add('err');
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

  function renderLinkView(container, view) {
    container.setAttribute('data-link-kind', view.kind || '');
    container.setAttribute('data-link-phase', view.phase || '');
    container.replaceChildren();
    const linkKey = (cls, text, action) => {
      const btn = node('button', cls, text);
      btn.type = 'button';
      btn.setAttribute('data-link-action', action);
      return btn;
    };
    if (view.phase === 'linked') {
      const line = node('div', 'link-line ok');
      line.appendChild(node('span', 'link-status', view.linkedAs ? `Linked as ${view.linkedAs}` : 'Linked'));
      line.appendChild(linkKey('setup-key small', 'Unlink', 'unlink'));
      container.appendChild(line);
      if (view.error) container.appendChild(node('div', 'link-warn', view.error));
    } else if (view.phase === 'pending' && view.kind === 'pin') {
      const wrap = node('div', 'link-pin-wrap');
      const where = node('p', null, 'Enter this code at ');
      where.appendChild(node('b', null, 'plex.tv/link'));
      wrap.appendChild(where);
      wrap.appendChild(node('div', 'link-pin', view.code || ''));
      const left = node('div', 'link-count', 'Waiting for Plex. The code lasts ');
      left.setAttribute('data-link-expires', String(view.expiresInSec || 0));
      left.appendChild(node('span', 'link-count-val', String(view.expiresInSec || 0)));
      left.appendChild(document.createTextNode(' more seconds.'));
      wrap.appendChild(left);
      container.appendChild(wrap);
    } else if (view.phase === 'pending') {
      container.appendChild(node('div', 'link-count', 'Linking…'));
    } else if (view.phase === 'error' && view.kind === 'pin') {
      const line = node('div', 'link-line err');
      line.appendChild(node('span', 'link-status', `Not linked. ${view.error || ''}`.trim()));
      line.appendChild(linkKey('setup-key small', 'Try again', 'start'));
      container.appendChild(line);
    } else if (view.kind === 'pin') {
      container.appendChild(linkKey('setup-key go', 'Link Plex account', 'start'));
      container.appendChild(node('p', 'link-count', 'Not linked. Link it to receive casts.'));
    } else if (view.phase === 'unlinked' && view.needsServerURL) {
      container.appendChild(node('p', 'link-count', 'Add the server address first, then sign in here.'));
    } else {
      container.appendChild(credentialForm(view));
    }
    stateChanged();
  }

  function credentialForm(view) {
    const form = node('form', 'link-credform');
    form.setAttribute('data-link-action', 'start');
    (view.fields || []).forEach((f) => {
      const label = node('label', 'link-field');
      label.appendChild(node('span', null, f.label));
      const inp = node('input', 'field-input');
      inp.type = f.kind === 'secret' ? 'password' : 'text';
      inp.setAttribute('data-link-field', f.key);
      inp.setAttribute('name', f.key);
      inp.setAttribute('autocomplete', 'off');
      label.appendChild(inp);
      form.appendChild(label);
    });
    if (view.error) form.appendChild(node('div', 'link-warn', view.error));
    const submit = node('button', 'setup-key go', 'Link account');
    submit.type = 'submit';
    submit.setAttribute('data-link-submit', '');
    form.appendChild(submit);
    return form;
  }

  function adapterOfLink(n) {
    const sec = n.closest('[data-adapter-section]');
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
      const label = inp.closest('.link-field');
      return {
        key: inp.getAttribute('data-link-field'),
        label: label ? label.textContent.trim() : inp.getAttribute('data-link-field'),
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
  // stopPoll/stopAllPolls, or when the setup screen is closed.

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

  // For settings-nav.js: what to show in the menu, and coming and going.
  Object.assign(window.Chassis.settings, {
    value: (el) => saved.get(el),
    problems: () => Array.from(errs.keys()).filter((el) => !isChoice(el)),
    pending: pendingRestart,
    airing,
    // Leaving a page answers its open questions with "Keep playing".
    leave() {
      Array.from(asks).forEach(undo);
      stopAllPolls();
    },
    enter(page) {
      page.querySelectorAll('.settings-link[data-link-phase="pending"][data-link-kind="pin"]')
        .forEach((link) => startPoll(adapterOfLink(link), link));
    },
    markSaved: (el) => { if (el && saved.has(el)) markSaved(el, read(el)); },
  });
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
  const addBtn = list.querySelector('[data-add-host]');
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
    const cross = document.createElement('i');
    cross.className = 'msg-icon close';
    x.appendChild(cross);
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
    const root = lfEl('input', 'field-input');
    root.setAttribute('data-localfiles-library-root', '');
    root.setAttribute('placeholder', '/media/movies');
    root.setAttribute('autocomplete', 'off');
    root.setAttribute('aria-label', 'Library folder');
    root.value = lib.root || '';
    const rm = lfEl('button', 'setup-key small', 'Remove');
    rm.type = 'button';
    rm.setAttribute('data-localfiles-remove-library', '');
    row.append(name, root, rm);
    list.insertBefore(row, add);
  });

  // Nothing to browse until a folder is saved.
  const browser = sec.querySelector('[data-localfiles-browser]');
  if (browser) browser.hidden = !(libs || []).some((lib) => lib.name && lib.root);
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
let localFilesSaved = JSON.stringify(localFilesLibraries());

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
      localFilesSaved = JSON.stringify(localFilesLibraries());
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
    paintLocalFilesErr('browse', 'Choose a folder first.');
    return;
  }
  clearLocalFilesErr('browse');
  const power = sec.querySelector('[name="enabled"]');
  if (power && !power.classList.contains('on')) {
    paintLocalFilesErr('browse', 'Turn on Local files first.');
    return;
  }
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
      // The server gives no reason, only that it could not be read.
      paintLocalFilesErr('browse', 'The bridge can’t read that folder.');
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
      paintLocalFilesErr('browse', 'The bridge can’t play that file.');
      return;
    }
    window.Chassis.settings.showNotice('Playing on the CRT.', 'ok');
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
  // A folder needs both its name and its path, so wait for the second one.
  const libs = localFilesLibraries();
  if (JSON.stringify(libs) === localFilesSaved || libs.some((lib) => !lib.name || !lib.root)) return;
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
    pill.textContent = `${cookie.bytes} bytes saved ${cookie.set_at}`;
  } else {
    pill.textContent = 'None saved';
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
