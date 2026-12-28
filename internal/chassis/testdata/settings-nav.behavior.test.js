// Moving around setup: addresses, the menu's status words and search.
// Runner: node --test internal/chassis/testdata/*.test.js

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const { El, h } = require('./fake-dom.js');

const lamp = () => h('i', { class: 'nav-lamp' });
const link = (id, name) => h('a', { 'data-nav': id, href: `#setup/${id}` }, lamp(), h('span', { class: 'nav-name' }, name), h('span', { class: 'nav-state' }));
const field = (key, label, help, attrs, control) => h('div', { class: 'field-row', 'data-key': key, ...attrs },
  h('label', { class: 'field-label' }, label), h('p', { class: 'help' }, help), control);
const page = (id, title, attrs, ...kids) => h('section', { class: 'settings-page', 'data-page': id, ...attrs },
  h('h2', { class: 'page-title' }, title), ...kids);

function harness({ hash = '', bodyClass = 'receiver' } = {}) {
  const host = h('input', { 'data-field': 'mister_host', value: '10.0.0.5' });
  const near = h('select', { 'data-field': 'video_nlc_near' }, h('option', { value: '0' }, 'Lossless'));
  const nearRow = field('video_nlc_near', 'NLC quality', '', {}, near);
  nearRow.hidden = true;
  const plexSwitch = h('button', { class: 'switch', 'data-adapter': 'plex' });
  const more = h('details', {}, field('profile_name', 'Client profile', 'Sent to the Plex server.', { 'data-words': 'capability' }, h('input', { 'data-adapter': 'plex' })));
  const plexLink = h('div', { class: 'settings-link', 'data-link-phase': 'unlinked' });
  const pages = [
    page('mister', 'MiSTer', {}, field('mister_host', 'MiSTer address', 'IP address or hostname.', {}, host), nearRow),
    page('plex', 'Plex', { 'data-source': '1' }, h('div', { class: 'field-row page-head', 'data-key': 'enabled' }, plexSwitch), plexLink, more),
    page('url', 'Web links', { 'data-source': '1' }, h('div', { class: 'field-row page-head' }, h('button', { class: 'switch', 'data-adapter': 'url' }))),
  ];
  const query = h('input', { id: 'settings-find' });
  const hits = h('div', { id: 'settings-hits' });
  const nav = h('div', { id: 'settings-nav' }, link('mister', 'MiSTer'), link('plex', 'Plex'), link('url', 'Web links'));
  const gear = h('button', { id: 'gear-btn', 'data-settings-toggle': '' });
  const done = h('button', { 'data-settings-done': '' });
  const now = h('span', { 'data-settings-now': '' });
  const panel = h('div', { class: 'settings-panel', id: 'settings-panel' }, done, now, query, hits, nav, ...pages);
  const body = h('body', { class: bodyClass }, gear, panel);
  const winListeners = {};
  const docListeners = {};
  const document = {
    body,
    title: 'GROOVY · RELAY',
    activeElement: body,
    querySelector: (s) => body.querySelector(s),
    querySelectorAll: (s) => body.querySelectorAll(s),
    getElementById: (id) => body.querySelector(`[id="${id}"]`),
    createElement: (t) => new El(t),
    addEventListener: (t, fn) => (docListeners[t] ||= []).push(fn),
  };
  let current = hash;
  const location = {
    pathname: '/ui/', search: '',
    get hash() { return current; },
    set hash(v) { current = v === '' ? '' : v.replace(/^#?/, '#'); (winListeners.hashchange || []).forEach((fn) => fn()); },
  };
  const history = {
    pushState: (_s, _t, url) => { current = url.includes('#') ? url.slice(url.indexOf('#')) : ''; },
    replaceState: (_s, _t, url) => { current = url.includes('#') ? url.slice(url.indexOf('#')) : ''; },
  };
  const subs = {};
  const model = { on: new Set(), errors: [], pending: [], airing: '', left: 0 };
  const win = {
    location, history, scrollY: 0,
    scrollTo() {}, dispatchEvent(ev) { model.lastEvent = ev.type; },
    addEventListener: (t, fn) => (winListeners[t] ||= []).push(fn),
    Chassis: {
      events: { subscribe: (n, fn) => (subs[n] ||= []).push(fn) },
      settings: {
        value: (el) => (el.classList.contains('switch') ? String(model.on.has(el.getAttribute('data-adapter'))) : el.value),
        problems: () => model.errors,
        pending: () => model.pending,
        airing: (id) => model.airing === id,
        leave() { model.left += 1; },
        enter() {},
      },
    },
  };
  const context = vm.createContext({
    window: win, document, location, history, CSS: { escape: (s) => s },
    Event: class { constructor(t) { this.type = t; } },
    setTimeout: (fn) => { fn(); return 0; }, clearTimeout() {}, requestAnimationFrame: (fn) => fn(),
  });
  vm.runInContext(fs.readFileSync(path.join(__dirname, '..', 'static', 'settings-nav.js'), 'utf8'), context);
  const fire = (target, type, extra = {}) => {
    const ev = { type, target, key: '', defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...extra };
    for (let n = target; n; n = n.parentElement) for (const fn of n.listeners[type] || []) fn(ev);
    for (const fn of docListeners[type] || []) fn(ev);
    return ev;
  };
  return {
    location, document, body, panel, pages, gear, done, now, query, hits, nav, nearRow, more, plexLink, host, model, fire,
    shown: () => pages.filter((p) => !p.hidden).map((p) => p.dataset.page),
    open: () => body.classList.contains('settings-open'),
    settings: win.Chassis.settings,
    state: (id) => nav.querySelector(`[data-nav="${id}"]`).querySelector('.nav-state').textContent,
    lampOf: (id) => nav.querySelector(`[data-nav="${id}"]`).querySelector('.nav-lamp').className,
    refresh: () => (docListeners['chassis:settings-state'] || []).forEach((fn) => fn()),
    emit: (n, d) => (subs[n] || []).forEach((fn) => fn({ data: JSON.stringify(d) })),
    search: (text) => { query.value = text; fire(query, 'input'); return hits.querySelectorAll('a'); },
  };
}

test('the front panel shows until setup is asked for', () => {
  const t = harness();
  assert.equal(t.open(), false);
  t.fire(t.gear, 'click');
  assert.equal(t.location.hash, '#setup');
  assert.equal(t.open(), true);
  assert.equal(t.gear.getAttribute('aria-expanded'), 'true');
  assert.equal(t.panel.classList.contains('at-menu'), true, 'on a phone the menu comes first');
});

test('an address opens its page and Back returns to the one before', () => {
  const t = harness({ hash: '#setup/plex' });
  assert.deepEqual(t.shown(), ['plex']);
  assert.equal(t.panel.classList.contains('at-menu'), false);
  assert.equal(t.nav.querySelector('[data-nav="plex"]').getAttribute('aria-current'), 'page');
  assert.match(t.document.title, /Plex/);
  t.location.hash = '#setup/mister';
  assert.deepEqual(t.shown(), ['mister']);
  assert.equal(t.nav.querySelector('[data-nav="plex"]').getAttribute('aria-current'), null);
  t.location.hash = '';
  assert.equal(t.open(), false);
  assert.equal(t.document.title, 'GROOVY · RELAY');
});

test('Done returns to the front panel and lets it measure itself again', () => {
  const t = harness({ hash: '#setup/plex' });
  t.fire(t.done, 'click');
  assert.equal(t.open(), false);
  assert.equal(t.location.hash, '');
  assert.equal(t.model.lastEvent, 'resize');
  assert.ok(t.model.left > 0, 'open questions and link polling stop');
});

test('an address with a field opens More, shows a hidden row and marks it', () => {
  const t = harness({ hash: '#setup/plex/profile_name' });
  assert.equal(t.more.open, true);
  assert.equal(t.more.querySelector('.field-row').classList.contains('hit'), true);
  t.location.hash = '#setup/mister/video_nlc_near';
  assert.equal(t.nearRow.hidden, false);
});

test('a page that does not exist falls back to the menu', () => {
  const t = harness({ hash: '#setup/nonsense' });
  assert.equal(t.open(), true);
  assert.deepEqual(t.shown(), ['mister']);
});

test('the INPUT lamp opens Web links', () => {
  const t = harness();
  t.settings.open('input');
  assert.equal(t.location.hash, '#setup/url');
});

test('first-run setup starts open', () => {
  const t = harness({ bodyClass: 'receiver setup settings-open' });
  assert.equal(t.open(), true);
  assert.equal(t.location.hash, '#setup');
});

test('the menu says what each page is set to', () => {
  const t = harness({ hash: '#setup' });
  assert.equal(t.state('mister'), '10.0.0.5');
  assert.equal(t.state('plex'), 'Off');
  t.model.on.add('plex');
  t.refresh();
  assert.equal(t.state('plex'), 'Not linked');
  assert.doesNotMatch(t.lampOf('plex'), /\bon\b/, 'no ready lamp until it can receive casts');
  t.plexLink.setAttribute('data-link-phase', 'linked');
  t.refresh();
  assert.equal(t.state('plex'), 'On');
  assert.match(t.lampOf('plex'), /\bon\b/);
  t.model.airing = 'plex';
  t.refresh();
  assert.match(t.lampOf('plex'), /\bcast\b/);
});

test('trouble outranks a waiting restart, which outranks the status', () => {
  const t = harness({ hash: '#setup' });
  t.model.pending = [t.host];
  t.refresh();
  assert.equal(t.state('mister'), 'Restart');
  t.model.errors = [t.host];
  t.refresh();
  assert.equal(t.state('mister'), '1 not saved');
});

test('search finds a setting by label, help, key and old name', () => {
  const t = harness({ hash: '#setup' });
  for (const q of ['client profile', 'sent to', 'profile_name', 'capability']) {
    const found = t.search(q);
    assert.equal(found.length, 1, q);
    assert.equal(found[0].getAttribute('href'), '#setup/plex/profile_name');
  }
  assert.equal(t.nav.hidden, true, 'results take the menu\'s place');
  assert.equal(t.search('zzz').length, 0);
  assert.match(t.hits.textContent, /No setting matches/);
  t.search('');
  assert.equal(t.nav.hidden, false);
});

test('Enter opens the first result; Escape clears the search, then closes setup', () => {
  const t = harness({ hash: '#setup' });
  t.search('profile');
  t.fire(t.query, 'keydown', { key: 'Enter' });
  assert.equal(t.location.hash, '#setup/plex/profile_name');
  t.search('profile');
  t.fire(t.query, 'keydown', { key: 'Escape' });
  assert.equal(t.query.value, '');
  assert.equal(t.open(), true);
  t.fire(t.query, 'keydown', { key: 'Escape' });
  assert.equal(t.open(), false);
});

test('the strip says what is playing', () => {
  const t = harness({ hash: '#setup' });
  assert.match(t.now.textContent, /nothing playing/i);
  t.emit('transport', { state: 'playing', source: 'plex' });
  t.emit('vfd', { primary: 'EAST', secondary: 'TOONAMI' });
  assert.match(t.now.textContent, /EAST/);
  t.emit('transport', { state: 'stopped' });
  assert.match(t.now.textContent, /nothing playing/i);
});
