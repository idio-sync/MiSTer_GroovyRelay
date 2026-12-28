// Shared by the settings behavior tests.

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

module.exports = { El, h };
