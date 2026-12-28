// Saving settings: what is posted, when it asks first, and what the page
// says afterwards. Runner: node --test internal/chassis/testdata/*.test.js

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const { El, h } = require('./fake-dom.js');

function row(label, control) {
  return h('div', { class: 'field-row', 'data-key': control.dataset.field || control.getAttribute('name') },
    h('label', { class: 'field-label' }, label), h('div', { class: 'field-ctl' }, control, h('div', { class: 'field-msg' })));
}

function harness(rows, reply = () => ({ ok: true, scope: 'hot' })) {
  const restart = h('div', { id: 'settings-restart' });
  const list = h('span', { id: 'settings-restart-list' });
  const panel = h('div', { class: 'settings-panel', 'data-boot': '1' }, restart, list,
    h('div', { id: 'settings-notice' }), h('section', { 'data-page': 'mister' }, ...rows));
  const lamp = h('span', { 'data-setup-lamp': '' });
  lamp.hidden = true;
  restart.hidden = true;
  const body = h('body', {}, lamp, panel);
  const docListeners = [];
  const document = {
    body,
    activeElement: body,
    querySelector: (s) => body.querySelector(s),
    querySelectorAll: (s) => body.querySelectorAll(s),
    getElementById: (id) => body.querySelector(`[id="${id}"]`),
    addEventListener: (type, fn) => docListeners.push([type, fn]),
    dispatchEvent() {},
    createElement: (t) => new El(t),
    createTextNode: (t) => Object.assign(new El('#text'), { text: t }),
  };
  const subs = {};
  const posts = [];
  const store = {};
  const win = {
    Chassis: { events: { subscribe: (n, fn) => { (subs[n] ||= []).push(fn); } } },
    addEventListener() {},
    location: { hash: '' },
  };
  const context = vm.createContext({
    window: win, document, URLSearchParams, location: win.location, CSS: { escape: (s) => s },
    CustomEvent: class {}, console: { warn() {} }, setTimeout: () => 0, clearTimeout() {},
    localStorage: { getItem: (k) => store[k] ?? null, setItem: (k, v) => { store[k] = v; }, removeItem: (k) => { delete store[k]; } },
    fetch: async (url, opts) => {
      const form = Object.fromEntries(new URLSearchParams(opts.body));
      posts.push({ url, form });
      const answer = reply(url, form);
      if (answer instanceof Error) throw answer;
      return { ok: answer.ok, status: answer.ok ? 200 : 400, json: async () => answer };
    },
  });
  vm.runInContext(fs.readFileSync(path.join(__dirname, '..', 'static', 'settings-drawer.js'), 'utf8'), context);

  async function fire(type, target, key = '') {
    const ev = { type, target, key, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, stopImmediatePropagation() {} };
    for (let n = target; n; n = n.parentElement) for (const fn of n.listeners[type] || []) await fn(ev);
    for (const [t, fn] of docListeners) if (t === type) await fn(ev);
    for (let i = 0; i < 10; i += 1) await Promise.resolve();
    return ev;
  }
  return {
    settings: win.Chassis.settings, lamp, panel, restart, list, posts, fire,
    transport: (data) => (subs.transport || []).forEach((fn) => fn({ data: JSON.stringify(data) })),
    button: (text) => panel.querySelectorAll('button').find((b) => b.textContent === text),
  };
}

const host = (value, running) => h('input', {
  class: 'field-input', name: 'mister_host', 'data-field': 'mister_host', value, 'data-running': running,
});
const aspect = () => {
  const el = h('select', { class: 'field-input', name: 'video_aspect_mode', 'data-field': 'video_aspect_mode', 'data-stops': 'any' });
  el.value = 'auto';
  return el;
};

test('an adapter dropdown saves when a choice is made', async () => {
  const out = h('select', { class: 'field-input', name: 'audio_output', 'data-adapter': 'spotify' });
  out.value = 'monitor';
  const t = harness([row('Audio output', out)]);
  out.value = 'visual_only';
  await t.fire('change', out);
  assert.deepEqual(t.posts, [{ url: '/ui/settings/adapter/spotify', form: { audio_output: 'visual_only' } }]);
});

test('leaving a field without changing it saves nothing', async () => {
  const el = host('10.0.0.1', '10.0.0.1');
  const t = harness([row('Host', el)]);
  await t.fire('blur', el);
  assert.equal(t.posts.length, 0);
});

test('a setting that stops playback asks first while something is playing', async () => {
  const el = aspect();
  const t = harness([row('Aspect', el)]);
  t.transport({ state: 'playing', source: 'plex', adapterRef: 'x' });

  el.value = 'zoom';
  await t.fire('change', el);
  assert.equal(t.posts.length, 0, 'nothing is saved before the answer');
  await t.fire('click', t.button('Keep playing'));
  assert.equal(el.value, 'auto', 'keeping the cast puts the old value back');
  assert.equal(t.posts.length, 0);

  el.value = 'zoom';
  await t.fire('change', el);
  await t.fire('click', t.button('Save and stop'));
  assert.deepEqual(t.posts[0].form, { video_aspect_mode: 'zoom' });
  assert.equal(t.button('Save and stop'), undefined, 'the question goes away');
});

test('with nothing playing it just saves', async () => {
  const el = aspect();
  const t = harness([row('Aspect', el)]);
  t.transport({ state: 'stopped', source: '', adapterRef: '' });
  el.value = 'zoom';
  await t.fire('change', el);
  assert.equal(t.posts.length, 1);
});

test('a source that only stops its own cast does not ask while another plays', async () => {
  const name = h('input', { class: 'field-input', name: 'name', 'data-adapter': 'spotify', 'data-stops': 'own', value: 'A' });
  const t = harness([row('Speaker name', name)]);
  t.transport({ state: 'playing', source: 'plex', adapterRef: '' });
  name.value = 'B';
  await t.fire('blur', name);
  assert.equal(t.posts.length, 1);
  t.transport({ state: 'playing', source: 'spotify', adapterRef: '' });
  name.value = 'C';
  await t.fire('blur', name);
  assert.equal(t.posts.length, 1, 'its own cast is playing now, so it asks');
});

test('a torrent shares the INPUT source but still knows its own cast', async () => {
  const port = h('input', { class: 'field-input', name: 'listen_port', 'data-adapter': 'torrent', 'data-stops': 'own', value: '0' });
  const t = harness([row('Listen port', port)]);
  t.transport({ state: 'playing', source: 'input', adapterRef: 'torrent:abc' });
  port.value = '6881';
  await t.fire('blur', port);
  assert.equal(t.posts.length, 0);
});

test('the restart reminder clears when the running value is put back', async () => {
  const el = host('10.0.0.1', '10.0.0.1');
  const t = harness([row('Host', el)], () => ({ ok: true, scope: 'reboot' }));
  assert.equal(t.restart.hidden, true);
  el.value = '10.0.0.2';
  await t.fire('blur', el);
  assert.equal(t.restart.hidden, false);
  assert.match(t.list.textContent, /Host/);
  el.value = '10.0.0.1';
  await t.fire('blur', el);
  assert.equal(t.restart.hidden, true, 'nothing is waiting for a restart any more');
});

test('a change saved earlier still shows the reminder after a reload', () => {
  const t = harness([row('Host', host('10.0.0.2', '10.0.0.1'))]);
  assert.equal(t.restart.hidden, false);
});

test('a rejected value is not remembered as saved', async () => {
  const el = host('10.0.0.1', '10.0.0.1');
  const t = harness([row('Host', el)], () => ({ ok: false, errors: { mister_host: 'not a valid IPv4 or hostname' } }));
  el.value = '10.0.0.300';
  await t.fire('blur', el);
  assert.equal(el.closest('.field-row').classList.contains('has-err'), true);
  assert.equal(t.restart.hidden, true);
  el.value = '10.0.0.1';
  await t.fire('blur', el);
  assert.equal(el.closest('.field-row').classList.contains('has-err'), false, 'the saved value needs no error');
});

test('a refused value says how to fix it, what is still in use, and can be undone', async () => {
  const port = h('input', { class: 'field-input', type: 'number', name: 'mister_port', 'data-field': 'mister_port', min: '1', max: '65535', value: '32100' });
  const t = harness([row('Port', port)], () => ({ ok: false, errors: { mister_port: 'must be 1..65535' } }));
  port.value = '99999';
  await t.fire('blur', port);
  assert.match(t.panel.querySelector('.field-err').textContent, /Enter a number from 1 to 65535\. Still using 32100\./);
  assert.equal(t.settings.problems()[0], port);
  await t.fire('click', t.button('Undo'));
  assert.equal(port.value, '32100');
  assert.equal(t.settings.problems().length, 0);
  assert.equal(t.panel.querySelector('.field-err'), null);
});

test('Escape in a field puts the saved value back instead of closing setup', async () => {
  const el = host('10.0.0.1');
  const t = harness([row('Host', el)]);
  el.value = '10.0.0.9';
  const ev = await t.fire('keydown', el, 'Escape');
  assert.equal(el.value, '10.0.0.1');
  assert.equal(ev.defaultPrevented, true);
  assert.equal((await t.fire('keydown', el, 'Escape')).defaultPrevented, false, 'nothing to undo: let it close');
});

test('leaving the page answers an open question with Keep playing', async () => {
  const el = aspect();
  const t = harness([row('Aspect', el)]);
  t.transport({ state: 'playing', source: 'plex' });
  el.value = 'zoom';
  await t.fire('change', el);
  t.settings.leave();
  assert.equal(el.value, 'auto');
  assert.equal(t.button('Save and stop'), undefined);
});

test('a waiting restart is named on its field, in the bar and on the Setup key', async () => {
  const el = host('10.0.0.1', '10.0.0.1');
  const t = harness([row('Host', el)]);
  assert.equal(t.lamp.hidden, true);
  el.value = '10.0.0.2';
  await t.fire('blur', el);
  assert.match(el.closest('.field-row').textContent, /Waiting for a restart; still using 10\.0\.0\.1\./);
  assert.equal(t.list.querySelector('a').getAttribute('href'), '#setup/mister/mister_host');
  assert.equal(t.lamp.hidden, false);
});

test('a setting that only matters for another choice hides with it', async () => {
  const codec = h('select', { name: 'video_codec', 'data-field': 'video_codec' });
  codec.value = 'auto';
  const near = h('select', { name: 'video_nlc_near', 'data-field': 'video_nlc_near' });
  const nearRow = row('NLC quality', near);
  nearRow.setAttribute('data-when', 'video_codec=nlc');
  const t = harness([row('Compression', codec), nearRow]);
  assert.equal(nearRow.hidden, true);
  codec.value = 'nlc';
  await t.fire('change', codec);
  assert.equal(nearRow.hidden, false);
});

test('an empty password field never overwrites the stored password', async () => {
  const pw = h('input', { class: 'field-input', type: 'password', name: 'mister_ssh_password', 'data-field': 'mister_ssh_password', value: '' });
  const t = harness([row('SSH password', pw)]);
  await t.fire('blur', pw);
  assert.equal(t.posts.length, 0);
  pw.value = 'secret';
  await t.fire('blur', pw);
  assert.equal(t.posts.length, 1);
  assert.equal(pw.value, '', 'the password does not stay on screen');
  await t.fire('blur', pw);
  assert.equal(t.posts.length, 1);
});

test('browsing a folder says what is wrong in words', async () => {
  const power = h('button', { class: 'switch', name: 'enabled', 'data-adapter': 'localfiles' });
  const open = h('button', { 'data-localfiles-open-browser': '' }, 'Open');
  const err = h('div', { 'data-localfiles-browse-err': '' });
  const lib = h('select', { 'data-localfiles-browse-lib': '' });
  lib.value = 'Clips';
  const t = harness([h('div', { 'data-adapter-section': 'localfiles' }, power, open, lib, err)],
    (url) => (url.endsWith('/browse') ? { ok: false, error: 'not found' } : { ok: true, libraries: [] }));
  await t.fire('click', open);
  assert.equal(err.textContent, 'Turn on Local files first.');
  power.classList.add('on');
  await t.fire('click', open);
  assert.equal(err.textContent, 'The bridge can’t read that folder.');
});

test('a source that needs a missing address asks for it, with nothing to undo', async () => {
  const power = h('button', { class: 'switch', name: 'enabled', 'data-adapter': 'jellyfin' });
  const url = h('input', { class: 'field-input', name: 'server_url', 'data-adapter': 'jellyfin', value: '' });
  const t = harness([row('Jellyfin', power), row('Server address', url)],
    () => ({ ok: false, errors: { server_url: 'server_url is required' } }));
  await t.fire('click', power);
  const err = url.closest('.field-row').querySelector('.field-err');
  assert.equal(err.textContent, 'This can’t be empty.');
});
