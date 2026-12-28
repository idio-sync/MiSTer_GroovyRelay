// Saving settings: what is posted, when it asks first, and what the page
// says afterwards. Runner: node --test internal/chassis/testdata/*.test.js

const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

// Just enough DOM for the save path: attributes, classes, a tree, and
// compound selectors such as `select.field-input[data-adapter="x"]`.
class El {
  constructor(tag, attrs = {}, children = []) {
    this.tag = tag;
    this.attrs = {};
    this.children = [];
    this.parentElement = null;
    this.listeners = {};
    this.value = '';
    this.hidden = false;
    this.disabled = false;
    this.text = '';
    const el = this;
    this.dataset = new Proxy({}, {
      get: (_, k) => el.attrs['data-' + String(k).replace(/[A-Z]/g, (c) => '-' + c.toLowerCase())],
      set: (_, k, v) => { el.attrs['data-' + String(k).replace(/[A-Z]/g, (c) => '-' + c.toLowerCase())] = String(v); return true; },
    });
    this.classList = {
      list: () => (el.attrs.class || '').split(' ').filter(Boolean),
      contains: (c) => this.classList.list().includes(c),
      toggle: (c, on = !this.classList.contains(c)) => {
        el.attrs.class = this.classList.list().filter((x) => x !== c).concat(on ? [c] : []).join(' ');
      },
      add: (c) => this.classList.toggle(c, true),
      remove: (c) => this.classList.toggle(c, false),
    };
    for (const [k, v] of Object.entries(attrs)) this.setAttribute(k, v);
    this.append(...children);
  }

  get tagName() { return this.tag.toUpperCase(); }
  get name() { return this.attrs.name || ''; }
  get className() { return this.attrs.class || ''; }
  set className(v) { this.attrs.class = v; }
  get textContent() { return this.text + this.children.map((c) => c.textContent).join(''); }
  set textContent(v) { this.children = []; this.text = v == null ? '' : String(v); }
  get childNodes() { return this.children; }
  get offsetWidth() { return 0; }
  setAttribute(k, v) { this.attrs[k] = String(v); if (k === 'value') this.value = String(v); }
  getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; }
  removeAttribute(k) { delete this.attrs[k]; }
  hasAttribute(k) { return k in this.attrs; }
  append(...kids) {
    for (const k of kids) {
      const n = typeof k === 'string' ? Object.assign(new El('#text'), { text: k }) : k;
      n.parentElement = this;
      this.children.push(n);
    }
  }
  appendChild(k) { this.append(k); return k; }
  replaceChildren(...kids) { this.children = []; this.text = ''; this.append(...kids); }
  insertAdjacentElement(where, k) {
    const sibs = this.parentElement.children;
    k.parentElement = this.parentElement;
    sibs.splice(sibs.indexOf(this) + (where === 'afterend' ? 1 : 0), 0, k);
  }
  remove() {
    if (!this.parentElement) return;
    this.parentElement.children = this.parentElement.children.filter((c) => c !== this);
    this.parentElement = null;
  }
  contains(n) { for (let c = n; c; c = c.parentElement) if (c === this) return true; return false; }
  matches(sel) {
    return sel.split(',').some((one) => {
      const s = one.trim().replace(/^:scope\s*>\s*/, '');
      const tag = (s.match(/^[a-z#]+/i) || [])[0];
      if (tag && tag !== this.tag) return false;
      if ((s.replace(/\[[^\]]*\]/g, '').match(/\.[\w-]+/g) || []).some((c) => !this.classList.contains(c.slice(1)))) return false;
      if ((s.match(/#[\w-]+/g) || []).some((c) => !tag && this.attrs.id !== c.slice(1))) return false;
      return (s.match(/\[[^\]]+\]/g) || []).every((a) => {
        const m = a.match(/^\[([\w-]+)(?:="([^"]*)")?\]$/);
        return m && this.hasAttribute(m[1]) && (m[2] === undefined || this.attrs[m[1]] === m[2]);
      });
    });
  }
  closest(sel) { for (let c = this; c; c = c.parentElement) if (c.matches(sel)) return c; return null; }
  querySelectorAll(sel) {
    const out = [];
    const walk = (n) => n.children.forEach((c) => { if (c.matches(sel)) out.push(c); walk(c); });
    walk(this);
    return out;
  }
  querySelector(sel) { return this.querySelectorAll(sel)[0] || null; }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  focus() { this.focused = true; }
}

const h = (tag, attrs, ...kids) => new El(tag, attrs, kids);

function row(label, control) {
  return h('div', { class: 'field-row' }, h('label', {}, h('span', {}, label)), control);
}

function harness(rows, reply = () => ({ ok: true, scope: 'hot' })) {
  const restart = h('div', { id: 'settings-restart' });
  const list = h('span', { id: 'settings-restart-list' });
  const panel = h('div', { class: 'settings-panel', 'data-boot': '1' }, restart, list,
    h('div', { id: 'settings-notice' }), ...rows);
  restart.hidden = true;
  const body = h('body', {}, panel);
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

  async function fire(type, target) {
    const ev = { type, target, key: '', preventDefault() {}, stopPropagation() {}, stopImmediatePropagation() {} };
    for (let n = target; n; n = n.parentElement) for (const fn of n.listeners[type] || []) await fn(ev);
    for (const [t, fn] of docListeners) if (t === type) await fn(ev);
    for (let i = 0; i < 10; i += 1) await Promise.resolve();
  }
  return {
    panel, restart, list, posts, fire,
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
