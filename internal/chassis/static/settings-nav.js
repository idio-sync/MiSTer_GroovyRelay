// settings-nav.js: finding your way around the setup screen.
//   - addresses: #setup, #setup/plex, #setup/plex/device_name. The address is
//     the state, so Back, reload and links all work.
//   - the menu's lamps and status words
//   - search over every row on every page
// Saving lives in settings-drawer.js, reached through Chassis.settings.

(function () {
  'use strict';
  const panel = document.getElementById('settings-panel');
  const settings = window.Chassis && window.Chassis.settings;
  if (!panel || !settings) return;

  const body = document.body;
  const gear = document.querySelector('[data-settings-toggle]');
  const back = panel.querySelector('[data-settings-back]');
  const barTitle = panel.querySelector('[data-settings-title]');
  const nav = document.getElementById('settings-nav');
  const find = document.getElementById('settings-find');
  const hits = document.getElementById('settings-hits');
  const pages = Array.from(panel.querySelectorAll('[data-page]'));
  const pageOf = (id) => pages.find((p) => p.dataset.page === id);
  const titleOf = (page) => page.querySelector('.page-title').textContent.trim();
  const homeTitle = document.title;

  // ─── Moving between pages ─────────────────────────────────────────────────
  let isOpen = false;
  let atMenu = true;
  let last = 'mister'; // the page beside the menu when the address names none
  let panelScroll = 0; // where the front panel and the menu were scrolled to
  let menuScroll = 0;

  function parse() {
    const m = /^#setup(?:\/([\w-]+))?(?:\/(.+))?$/.exec(location.hash);
    if (!m) return null;
    const known = !!pageOf(m[1]);
    return { page: known ? m[1] : '', key: known && m[2] ? decodeURIComponent(m[2]) : '' };
  }

  function go(hash) {
    if (location.hash === hash) route();
    else location.hash = hash;
  }

  function close() {
    history.pushState(null, '', location.pathname + location.search);
    route();
  }

  function route() {
    const to = parse();
    if (!to) {
      if (isOpen) leaveSetup();
      return;
    }
    const wasOpen = isOpen;
    if (!wasOpen) panelScroll = window.scrollY;
    else if (atMenu && to.page) menuScroll = window.scrollY;
    settings.leave();
    isOpen = true;
    atMenu = !to.page;
    if (to.page) last = to.page;
    const page = pageOf(last);

    body.classList.add('settings-open');
    if (gear) gear.setAttribute('aria-expanded', 'true');
    panel.classList.toggle('at-menu', atMenu);
    pages.forEach((p) => { p.hidden = p !== page; });
    if (nav) {
      nav.querySelectorAll('[data-nav]').forEach((a) => {
        if (a.dataset.nav === last) a.setAttribute('aria-current', 'page');
        else a.removeAttribute('aria-current');
      });
    }
    if (back) back.hidden = atMenu;
    if (barTitle) barTitle.textContent = atMenu ? 'Setup' : titleOf(page);
    document.title = `${atMenu ? '' : `${titleOf(page)} · `}Setup · ${homeTitle}`;
    settings.enter(page);
    renderMenu();
    if (to.page && find && find.value) clearSearch();

    if (to.key && showField(page, to.key)) return;
    window.scrollTo(0, atMenu && wasOpen ? menuScroll : 0);
    const heading = atMenu && barTitle && barTitle.offsetParent ? barTitle : page.querySelector('.page-title');
    if (heading) heading.focus({ preventScroll: true });
  }

  function leaveSetup() {
    isOpen = false;
    settings.leave();
    body.classList.remove('settings-open');
    document.title = homeTitle;
    if (gear) {
      gear.setAttribute('aria-expanded', 'false');
      gear.focus({ preventScroll: true });
    }
    // The display could not measure itself while it was hidden.
    window.dispatchEvent(new Event('resize'));
    window.scrollTo(0, panelScroll);
  }

  // showField brings one row into view, wherever it is tucked away.
  function showField(page, key) {
    const row = page.querySelector(`.field-row[data-key="${CSS.escape(key)}"]`);
    if (!row) return false;
    const more = row.closest('details');
    if (more) more.open = true;
    row.hidden = false;
    row.classList.remove('hit');
    requestAnimationFrame(() => {
      row.classList.add('hit');
      if (row.scrollIntoView) row.scrollIntoView({ block: 'center' });
      const control = row.querySelector('input, select, textarea, button');
      if (control) control.focus({ preventScroll: true });
    });
    return true;
  }

  // The lamp shortcut on the front panel. INPUT is Web links.
  settings.open = (id) => go(`#setup/${id === 'input' ? 'url' : id}`);

  if (gear) gear.addEventListener('click', () => (isOpen ? close() : go('#setup')));
  panel.querySelectorAll('[data-settings-done]').forEach((b) => b.addEventListener('click', close));

  // ─── Menu ─────────────────────────────────────────────────────────────────
  const field = (key) => panel.querySelector(`[data-field="${key}"]`);
  function valueOf(key) {
    const el = field(key);
    return (el && settings.value(el)) || '';
  }
  function choiceOf(key) {
    const el = field(key);
    const value = valueOf(key);
    const opt = el && Array.from(el.querySelectorAll('option, input')).find((o) => o.value === value);
    const text = opt ? (opt.tagName === 'OPTION' ? opt : opt.parentElement).textContent.trim() : value;
    return text.split(' (')[0];
  }
  const STATUS = {
    mister: () => valueOf('mister_host') || 'Not set',
    picture: () => choiceOf('video_modeline'),
    sound: () => choiceOf('audio_channels'),
    buffer: () => (valueOf('hls_enabled') === 'true' ? 'On' : 'Off'),
    system: () => `Port ${valueOf('ui_http_port')}`,
  };
  function sourceStatus(page) {
    const sw = page.querySelector('.page-head')?.querySelector('.switch');
    if (!sw || settings.value(sw) !== 'true') return 'Off';
    const link = page.querySelector('.settings-link');
    if (link && link.dataset.linkPhase !== 'linked') return 'Not linked';
    return page.dataset.channels ? `${page.dataset.channels} channels` : 'On';
  }
  function renderMenu() {
    if (!nav) return;
    const count = (els) => {
      const n = {};
      els.forEach((el) => {
        const id = el.closest('[data-page]')?.dataset.page;
        n[id] = (n[id] || 0) + 1;
      });
      return n;
    };
    const bad = count(settings.problems());
    const waiting = count(settings.pending());
    nav.querySelectorAll('[data-nav]').forEach((a) => {
      const id = a.dataset.nav;
      const page = pageOf(id);
      if (!page) return;
      const isSource = page.hasAttribute('data-source');
      const status = isSource ? sourceStatus(page) : (STATUS[id] ? STATUS[id]() : '');
      const text = a.querySelector('.nav-state');
      text.textContent = bad[id] ? `${bad[id]} not saved` : waiting[id] ? 'Restart' : status;
      text.classList.toggle('bad', !!bad[id]);
      text.classList.toggle('wait', !bad[id] && !!waiting[id]);
      const lamp = a.querySelector('.nav-lamp');
      if (lamp && isSource) {
        const ready = status !== 'Off' && status !== 'Not linked';
        lamp.classList.toggle('on', ready && !settings.airing(id));
        lamp.classList.toggle('cast', settings.airing(id));
      }
    });
  }
  document.addEventListener('chassis:settings-state', renderMenu);

  // ─── Now playing, in the strip ────────────────────────────────────────────
  const now = panel.querySelector('[data-settings-now]');
  let playing = false;
  let title = '';
  function renderNow() {
    if (now) now.textContent = playing ? `On air: ${title || '...'}` : 'Nothing playing';
  }
  const events = window.Chassis.events;
  if (events && events.subscribe) {
    const on = (name, fn) => events.subscribe(name, (ev) => {
      let data;
      try { data = JSON.parse(ev.data); } catch (_) { return; }
      fn(data);
      renderNow();
    });
    on('transport', (d) => { playing = !!d.state && d.state !== 'stopped' && d.state !== 'idle'; });
    on('vfd', (d) => { title = d.primary || ''; });
  }
  renderNow();

  // ─── Search ───────────────────────────────────────────────────────────────
  // Built from the page itself, so a new row is findable without a list to
  // keep up to date. Old names and jargon ride along in data-words.
  let index = null;
  function buildIndex() {
    const out = [];
    pages.forEach((page) => {
      const pageName = titleOf(page);
      const words = page.dataset.words || '';
      const desc = page.querySelector('.page-desc')?.textContent || '';
      out.push({ href: `#setup/${page.dataset.page}`, label: pageName, where: 'Page', rest: `${desc} ${words}`.toLowerCase() });
      page.querySelectorAll('.field-row').forEach((row) => {
        const label = row.querySelector('.field-label')?.textContent.trim();
        const key = row.dataset.key;
        if (!label || !key) return;
        const section = row.closest('.settings-section')?.querySelector('h3')?.textContent.trim();
        const choices = Array.from(row.querySelectorAll('option')).map((o) => o.textContent).join(' ');
        out.push({
          href: `#setup/${page.dataset.page}/${encodeURIComponent(key)}`,
          label,
          where: section ? `${pageName}, ${section}` : pageName,
          rest: [row.querySelector('.help')?.textContent, key, key.replace(/[._]/g, ' '), row.dataset.words, pageName, section, choices, words]
            .filter(Boolean).join(' ').toLowerCase(),
        });
      });
    });
    return out;
  }
  function search(text) {
    const words = text.toLowerCase().split(/\s+/);
    index = index || buildIndex();
    // Best first: the label starts a word with it, then anywhere in the label.
    const rank = (it) => {
      const label = it.label.toLowerCase();
      if (` ${label}`.includes(` ${words[0]}`)) return 0;
      return label.includes(words[0]) ? 1 : 2;
    };
    return index
      .filter((it) => words.every((w) => `${it.label.toLowerCase()} ${it.rest}`.includes(w)))
      .map((it) => [rank(it), it]).sort((a, b) => a[0] - b[0]).map((x) => x[1])
      .slice(0, 12);
  }
  function renderHits() {
    const text = find.value.trim();
    nav.hidden = !!text;
    hits.hidden = !text;
    if (!text) { hits.replaceChildren(); return; }
    const found = search(text);
    const kids = found.map((it, i) => {
      const a = document.createElement('a');
      a.setAttribute('href', it.href);
      if (i === 0) a.className = 'sel';
      a.textContent = it.label;
      const where = document.createElement('small');
      where.textContent = it.where;
      a.append(where);
      return a;
    });
    const count = document.createElement('p');
    count.setAttribute('role', 'status');
    if (found.length) {
      count.className = 'sr-only';
      count.textContent = `${found.length} settings found`;
    } else {
      count.textContent = `No setting matches “${text}”. Volume, tone and presets are on the front panel.`;
    }
    hits.replaceChildren(...kids, count);
  }
  function clearSearch() {
    find.value = '';
    renderHits();
  }
  if (find && hits && nav) {
    find.addEventListener('input', renderHits);
    find.addEventListener('keydown', (ev) => {
      const found = Array.from(hits.querySelectorAll('a'));
      const at = found.findIndex((a) => a.classList.contains('sel'));
      if (ev.key === 'Enter' && found[at]) {
        ev.preventDefault();
        go(found[at].getAttribute('href'));
      } else if ((ev.key === 'ArrowDown' || ev.key === 'ArrowUp') && found.length) {
        ev.preventDefault();
        const next = found[(at + (ev.key === 'ArrowDown' ? 1 : found.length - 1)) % found.length];
        found[at].classList.remove('sel');
        next.classList.add('sel');
        if (next.scrollIntoView) next.scrollIntoView({ block: 'nearest' });
      } else if (ev.key === 'Escape' && find.value) {
        ev.preventDefault();
        clearSearch();
      }
    });
  }

  // "/" jumps to search. Escape goes back to the front panel, unless
  // something inside (a field, the file browser) used it first.
  document.addEventListener('keydown', (ev) => {
    if (!isOpen || ev.defaultPrevented) return;
    const t = ev.target;
    const typing = !!t && /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName || '');
    if (ev.key === '/' && !typing && find) {
      ev.preventDefault();
      find.focus();
    } else if (ev.key === 'Escape' && !panel.querySelector('[data-localfiles-browse-modal].localfiles-open')) {
      ev.preventDefault();
      close();
    }
  });

  window.addEventListener('hashchange', route);
  // First run starts here: the page has nothing to show until it is set up.
  if (body.classList.contains('setup') && !parse()) history.replaceState(null, '', '#setup');
  route();
})();
