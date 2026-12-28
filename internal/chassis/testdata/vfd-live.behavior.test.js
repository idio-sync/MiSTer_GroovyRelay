const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

// Behavior spec for static/vfd-live.js. The load-bearing case is the
// runtime idle->live transition: the page is opened while idle (server
// renders <div class="vfd-state vfd-state--idle">), then a cast starts
// and the SSE `state` event flips body to live. chassis.css hides the
// mismatched modifier:
//
//   body.receiver.idle       .vfd-state--live { display: none; }
//   body.receiver:not(.idle) .vfd-state--idle { display: none; }
//
// So vfd-live.js must keep the .vfd-state element's --idle/--live
// modifier in sync with the live state, or the whole VFD content block
// gets display:none'd the instant a cast starts (blank "top screen").

class FakeTarget {
  constructor() {
    this.listeners = new Map();
  }

  addEventListener(name, fn) {
    const list = this.listeners.get(name) || [];
    list.push(fn);
    this.listeners.set(name, list);
  }

  removeEventListener(name, fn) {
    const list = this.listeners.get(name) || [];
    this.listeners.set(name, list.filter((item) => item !== fn));
  }

  dispatch(name, event = {}) {
    for (const fn of [...(this.listeners.get(name) || [])]) {
      fn({ type: name, target: this, ...event });
    }
  }
}

class FakeElement {
  constructor() {
    this.textContent = '';
    this.classes = new Set();
    this.children = [];
    this.attributes = new Map();
    this.style = {
      _props: new Map(),
      setProperty(k, v) { this._props.set(k, v); },
      removeProperty(k) { this._props.delete(k); },
    };
    // jsdom returns 0 for layout measurements; scrollWidth === clientWidth
    // so the marquee branch does not fire in the test env — that's fine.
    this.scrollWidth = 0;
    this.parent = null;
    this.classList = {
      toggle: (name, on) => {
        const want = on === undefined ? !this.classes.has(name) : on;
        if (want) {
          this.classes.add(name);
        } else {
          this.classes.delete(name);
        }
        return want;
      },
      add: (...names) => names.forEach((n) => this.classes.add(n)),
      remove: (...names) => names.forEach((n) => this.classes.delete(n)),
      contains: (name) => this.classes.has(name),
    };
    this.closest = (selector) => {
      if (selector === '.vfd-row') return this.parent;
      return null;
    };
  }

  appendChild(child) {
    child.parent = this;
    this.children.push(child);
    return child;
  }

  replaceChildren(...children) {
    this.children = [];
    children.forEach((child) => this.appendChild(child));
  }

  setAttribute(name, value) {
    this.attributes.set(name, String(value));
  }

  getAttribute(name) {
    return this.attributes.get(name) || '';
  }

  removeAttribute(name) {
    this.attributes.delete(name);
  }
}

// FakeRow simulates the .vfd-row wrapper that vfd-live.js calls
// closest('.vfd-row') on each tier span to find.
class FakeRow {
  constructor() {
    this.classes = new Set(['vfd-row']);
    this.clientWidth = 0;
    this.style = {
      _props: new Map(),
      setProperty(k, v) { this._props.set(k, v); },
      removeProperty(k) { this._props.delete(k); },
    };
    this.classList = {
      toggle: (name, on) => {
        const want = on === undefined ? !this.classes.has(name) : on;
        if (want) {
          this.classes.add(name);
        } else {
          this.classes.delete(name);
        }
        return want;
      },
      add: (...names) => names.forEach((n) => this.classes.add(n)),
      remove: (...names) => names.forEach((n) => this.classes.delete(n)),
      contains: (name) => this.classes.has(name),
    };
  }
}

class FakeEventSource extends FakeTarget {
  constructor(url) {
    super();
    this.url = url;
    FakeEventSource.last = this;
  }

  close() {
    this.closed = true;
  }
}

function createHarness(initialState = 'idle', options = {}) {
  const vfdRoot = new FakeElement();
  vfdRoot.classes.add('vfd');
  vfdRoot.classes.add('vfd-density');
  vfdRoot.classes.add('vfd-density--sparse-one');

  const vfdState = new FakeElement();
  vfdState.classes.add(initialState === 'live' ? 'vfd-state--live' : 'vfd-state--idle');

  // Three tier spans, each wrapped in a FakeRow so closest('.vfd-row') works.
  const primaryRow = new FakeRow();
  const secondaryRow = new FakeRow();
  const tertiaryRow = new FakeRow();

  const primary = new FakeElement();
  const secondary = new FakeElement();
  const tertiary = new FakeElement();

  primary.parent = primaryRow;
  secondary.parent = secondaryRow;
  tertiary.parent = tertiaryRow;

  const queueSlots = new FakeElement();
  const queueTotalLabel = new FakeElement();
  const queueRail = new FakeElement();
  queueRail.setAttribute('data-vfd-queue-current', options.queueCurrent ?? 0);
  queueRail.setAttribute('data-vfd-queue-total', options.queueTotal ?? 0);
  const uptime = new FakeElement();

  const resizeListeners = [];
  const window = {
    addEventListener(name, fn) {
      if (name === 'resize') resizeListeners.push(fn);
    },
    Chassis: {
      State: {
        set(next) {
          stateCalls.push(next);
          bodyClasses.delete('idle');
          bodyClasses.delete('live');
          bodyClasses.add(next);
        },
        current() {
          return bodyClasses.has('live') ? 'live' : 'idle';
        },
      },
      lamps: {
        sync(selector, on) {
          lampCalls.push([selector, on]);
        },
      },
      events: {},
    },
  };

  const lampCalls = [];
  const announce = new FakeElement();
  const timers = [];

  const stateCalls = [];
  const bodyClasses = new Set(['receiver', initialState]);
  const document = new FakeTarget();
  document.createElement = () => new FakeElement();
  document.querySelector = (selector) => {
    switch (selector) {
      case '.vfd':
        return vfdRoot;
      case '.vfd-state':
        return vfdState;
      case '[data-vfd-primary]':
        return primary;
      case '[data-vfd-secondary]':
        return secondary;
      case '[data-vfd-tertiary]':
        return tertiary;
      case '[data-vfd-queue-slots]':
        return queueSlots;
      case '[data-vfd-queue-total-label]':
        return queueTotalLabel;
      case '[data-vfd-queue-current]':
        return queueRail;
      case '[data-vfd-uptime]':
        return uptime;
      case '[data-vfd-announce]':
        return announce;
      default:
        return null;
    }
  };
  const legends = ['title', 'artist', 'album', 'date', 'index', 'text'].map((name) => {
    const el = new FakeElement();
    el.setAttribute('data-vfd-legend', name);
    if ((options.legends || 'text').split(' ').includes(name)) el.classes.add('on');
    return el;
  });
  document.querySelectorAll = (selector) => (selector === '[data-vfd-legend]' ? legends : []);
  document.dispatchEvent = () => {};
  // document.fonts is absent in the vm context — the guard in handleVfdEvent
  // checks `document.fonts && document.fonts.ready` so this is safe.

  const context = {
    console: { warn() {}, info() {} },
    document,
    window,
    // The retune flicker schedules a class-clear timer; record-only stubs keep
    // the synchronous tier updates under test unaffected.
    setTimeout: (fn) => {
      const run = () => { if (!run.cancelled) fn(); };
      timers.push(run);
      return run;
    },
    clearTimeout(run) { if (run) run.cancelled = true; },
    EventSource: FakeEventSource,
    CustomEvent: class {
      constructor(name, init) {
        this.type = name;
        Object.assign(this, init);
      }
    },
  };
  vm.createContext(context);
  const code = fs.readFileSync(path.join(__dirname, '..', 'static', 'vfd-live.js'), 'utf8');
  vm.runInContext(code, context, { filename: 'vfd-live.js' });

  // Fire DOMContentLoaded so connect() builds the EventSource + listeners.
  document.dispatch('DOMContentLoaded');
  const source = FakeEventSource.last;
  return {
    source,
    vfdRoot,
    vfdState,
    primary,
    secondary,
    tertiary,
    primaryRow,
    secondaryRow,
    tertiaryRow,
    queueRail,
    queueSlots,
    queueTotalLabel,
    uptime,
    stateCalls,
    bodyClasses,
    resizeListeners,
    announce,
    lampCalls,
    timers,
    window,
    lit: () => legends.filter((el) => el.classes.has('on')).map((el) => el.getAttribute('data-vfd-legend')).join(' '),
  };
}

test('live state event syncs the .vfd-state modifier so the VFD is not hidden', () => {
  const h = createHarness('idle');

  h.source.dispatch('state', { data: JSON.stringify({ state: 'live' }) });

  assert.deepEqual(h.stateCalls, ['live'], 'body-class state still flips via Chassis.State.set');
  assert.equal(
    h.vfdState.classList.contains('vfd-state--live'),
    true,
    '.vfd-state must gain --live so it is not hidden once body is live',
  );
  assert.equal(
    h.vfdState.classList.contains('vfd-state--idle'),
    false,
    '.vfd-state must drop --idle so body:not(.idle) .vfd-state--idle does not display:none it',
  );
});

test('idle state event restores the .vfd-state idle modifier', () => {
  const h = createHarness('live');

  h.source.dispatch('state', { data: JSON.stringify({ state: 'idle' }) });

  assert.equal(h.vfdState.classList.contains('vfd-state--idle'), true);
  assert.equal(h.vfdState.classList.contains('vfd-state--live'), false);
});

test('vfd event updates primary, secondary, and tertiary tier spans', () => {
  const h = createHarness('idle');

  h.source.dispatch('vfd', {
    data: JSON.stringify({
      primary: 'Blade Runner',
      secondary: 'PLEX · 00:12 / 01:57',
      tertiary: '1982 · Ridley Scott',
      queueCurrent: 1,
      queueTotal: 3,
      uptime: '1H 2M',
    }),
  });

  assert.equal(h.primary.textContent, 'Blade Runner');
  assert.equal(h.secondary.textContent, 'PLEX · 00:12 / 01:57');
  assert.equal(h.tertiary.textContent, '1982 · Ridley Scott');
});

test('DOMContentLoaded renders the initial server queue memory state', () => {
  const h = createHarness('idle', { queueCurrent: 4, queueTotal: 8 });

  assert.deepEqual(h.queueSlots.children.map((child) => child.textContent), ['01', '02', '03', '04', '05', '06', '07', '08']);
  assert.equal(h.queueSlots.children[3].classList.contains('current'), true);
  assert.equal(h.queueTotalLabel.textContent, 'TOTAL 08');
});

test('vfd event updates queue memory rail and uptime span', () => {
  const h = createHarness('idle');

  h.source.dispatch('vfd', {
    data: JSON.stringify({
      primary: 'Test',
      secondary: '',
      tertiary: '',
      queueCurrent: 2,
      queueTotal: 5,
      uptime: '3H 15M',
    }),
  });

  assert.deepEqual(h.queueSlots.children.map((child) => child.textContent), ['01', '02', '03', '04', '05']);
  assert.equal(h.queueSlots.children[1].classList.contains('current'), true);
  assert.equal(h.queueTotalLabel.textContent, 'TOTAL 05');
  assert.equal(h.uptime.textContent, '3H 15M');
});

test('vfd event assigns density classes from populated tiers', () => {
  const cases = [
    { name: 'dense', primary: 'P', secondary: 'S', tertiary: 'T', want: 'vfd-density--dense' },
    { name: 'sparse two', primary: 'P', secondary: 'S', tertiary: '', want: 'vfd-density--sparse-two' },
    { name: 'sparse one', primary: 'P', secondary: '', tertiary: '', want: 'vfd-density--sparse-one' },
    { name: 'empty', primary: '', secondary: '', tertiary: '', want: 'vfd-density--empty' },
  ];

  cases.forEach((tc) => {
    const h = createHarness('idle');

    h.source.dispatch('vfd', {
      data: JSON.stringify({
        primary: tc.primary,
        secondary: tc.secondary,
        tertiary: tc.tertiary,
        queueCurrent: 0,
        queueTotal: 0,
        uptime: '',
      }),
    });

    assert.equal(h.vfdRoot.classList.contains(tc.want), true, `${tc.name} should set ${tc.want}`);
    ['vfd-density--dense', 'vfd-density--sparse-two', 'vfd-density--sparse-one', 'vfd-density--empty']
      .filter((name) => name !== tc.want)
      .forEach((name) => {
        assert.equal(h.vfdRoot.classList.contains(name), false, `${tc.name} should clear ${name}`);
      });
  });
});

test('vfd event renders dormant queue cells for empty queue totals', () => {
  const h = createHarness('idle');

  h.source.dispatch('vfd', {
    data: JSON.stringify({
      primary: 'Solo',
      secondary: '',
      tertiary: '',
      queueCurrent: 0,
      queueTotal: 0,
      uptime: '',
    }),
  });

  assert.equal(h.queueSlots.children.length, 8);
  h.queueSlots.children.forEach((child) => {
    assert.equal(child.classList.contains('dormant'), true);
    assert.equal(child.textContent, '');
  });
  assert.equal(h.queueTotalLabel.textContent, '');
});

test('vfd event renders long queue as a current-centered window plus total', () => {
  const h = createHarness('idle');

  h.source.dispatch('vfd', {
    data: JSON.stringify({
      primary: 'Movie',
      secondary: '1982',
      tertiary: '',
      queueCurrent: 9,
      queueTotal: 32,
      uptime: '',
    }),
  });

  assert.deepEqual(h.queueSlots.children.map((child) => child.textContent), ['07', '08', '09', '10', '11']);
  assert.equal(h.queueSlots.children[0].classList.contains('past'), true);
  assert.equal(h.queueSlots.children[1].classList.contains('past'), true);
  assert.equal(h.queueSlots.children[2].classList.contains('current'), true);
  assert.equal(h.queueSlots.children[3].classList.contains('future'), true);
  assert.equal(h.queueSlots.children[4].classList.contains('future'), true);
  assert.equal(h.queueTotalLabel.textContent, 'TOTAL 32');
});

test('vfd event marks rows with is-empty when tier text is empty', () => {
  const h = createHarness('idle');

  h.source.dispatch('vfd', {
    data: JSON.stringify({
      primary: 'Title',
      secondary: '',
      tertiary: '',
      queueCurrent: 0,
      queueTotal: 0,
      uptime: '',
    }),
  });

  assert.equal(h.primaryRow.classList.contains('is-empty'), false, 'primary row with text should not be empty');
  assert.equal(h.secondaryRow.classList.contains('is-empty'), true, 'secondary row without text should be empty');
  assert.equal(h.tertiaryRow.classList.contains('is-empty'), true, 'tertiary row without text should be empty');
});

test('vfd event clears is-empty when tier receives text', () => {
  const h = createHarness('idle');

  // First dispatch sets tertiary empty
  h.source.dispatch('vfd', {
    data: JSON.stringify({
      primary: 'First',
      secondary: '',
      tertiary: '',
      queueCurrent: 0,
      queueTotal: 0,
      uptime: '',
    }),
  });
  assert.equal(h.tertiaryRow.classList.contains('is-empty'), true);

  // Second dispatch fills tertiary
  h.source.dispatch('vfd', {
    data: JSON.stringify({
      primary: 'First',
      secondary: 'Sub',
      tertiary: 'Details',
      queueCurrent: 0,
      queueTotal: 0,
      uptime: '',
    }),
  });
  assert.equal(h.tertiaryRow.classList.contains('is-empty'), false, 'is-empty must be cleared when text is provided');
});

test('connect wires a resize listener for re-measuring tier overflow', () => {
  const h = createHarness('idle');
  assert.equal(h.resizeListeners.length, 1, 'resize listener must be registered exactly once at load, not per connect()/reconnect()');
});

// Screen-reader announcer: one polite live region speaks title changes
// while casting, and the stop, but never the uptime-only frames.
test('now-playing text is announced when it changes while live', () => {
  const h = createHarness('live');
  const frame = (primary, secondary, uptime) => h.source.dispatch('vfd', {
    data: JSON.stringify({ primary, secondary, tertiary: '', uptime }),
  });

  frame('Blade Runner', 'PLEX', '0H 1m');
  assert.equal(h.announce.textContent, 'Now playing: Blade Runner, PLEX');

  h.announce.textContent = '';
  frame('Blade Runner', 'PLEX', '0H 2m');
  assert.equal(h.announce.textContent, '', 'uptime-only frames must not re-announce');

  frame('Alien', 'PLEX', '0H 2m');
  assert.equal(h.announce.textContent, 'Now playing: Alien, PLEX');
});

test('live to idle transition announces standby', () => {
  const h = createHarness('live');
  h.source.dispatch('state', { data: JSON.stringify({ state: 'idle' }) });
  assert.equal(h.announce.textContent, 'Cast stopped. Standby.');
});

test('LINK lamp follows the SSE connection', () => {
  const h = createHarness('idle');
  h.source.dispatch('open');
  h.source.dispatch('error');
  assert.deepEqual(h.lampCalls, [['[data-link-led]', true], ['[data-link-led]', false]]);
});

// Marquee steps one character cell at a time: the scroll distance is a
// whole number of cells (overflow rounded up plus a two-cell gap) and the
// step count rides --vfd-scroll-steps for CSS steps().
test('overflowing tier marquees in whole character steps', () => {
  const h = createHarness('live');
  const title = 'ABCDEFGHIJKLMNOPQRSTUVWXY'; // 25 cells
  h.primary.scrollWidth = 500; // 20px per cell
  h.primaryRow.clientWidth = 200; // 300px overflow = 15 cells
  h.source.dispatch('vfd', { data: JSON.stringify({ primary: title, secondary: '', tertiary: '' }) });

  assert.equal(h.primaryRow.classes.has('is-scrolling'), true);
  assert.equal(h.primaryRow.style._props.get('--vfd-scroll-steps'), '17');
  assert.equal(h.primaryRow.style._props.get('--vfd-scroll-dist'), '340px');
});

// Input-key info flash: a lamp key press puts the input's name and status
// on the VFD for a few seconds, holds off live tier updates while it is
// up, then restores the latest live text.
test('flash shows input info, holds live updates, then restores the latest', () => {
  const h = createHarness('live');
  const frame = (primary, secondary) => h.source.dispatch('vfd', {
    data: JSON.stringify({ primary, secondary, tertiary: '' }),
  });
  frame('Blade Runner', 'PLEX');
  h.window.Chassis.vfd.flash('JELLYFIN', 'NOT CONFIGURED', 'PRESS AGAIN FOR SETUP');
  assert.equal(h.primary.textContent, 'JELLYFIN');
  assert.equal(h.secondary.textContent, 'NOT CONFIGURED');
  assert.equal(h.tertiary.textContent, 'PRESS AGAIN FOR SETUP');
  assert.equal(h.announce.textContent, 'JELLYFIN. NOT CONFIGURED. PRESS AGAIN FOR SETUP');

  frame('Alien', 'PLEX'); // arrives mid-flash
  assert.equal(h.primary.textContent, 'JELLYFIN', 'live update must not overwrite the flash');

  while (h.timers.length) h.timers.shift()();
  assert.equal(h.primary.textContent, 'Alien', 'restores the latest live text, not the pre-flash text');
  assert.equal(h.secondary.textContent, 'PLEX');
  assert.equal(h.tertiary.textContent, '');
});

// Cast in flight: between the key press and the first frame of the new
// session the display says CASTING, and a cast that dies says why.
function castHarness(state, primary) {
  const h = createHarness(state);
  h.frame = (p, s = '', t = '') => h.source.dispatch('vfd', {
    data: JSON.stringify({ primary: p, secondary: s, tertiary: t }),
  });
  h.frame(primary);
  return h;
}

test('pending shows CASTING until the display has something new to say', () => {
  const h = castHarness('idle', 'STANDBY');
  h.window.Chassis.vfd.pending('MTV 80s');
  assert.equal(h.primary.textContent, 'CASTING');
  assert.equal(h.secondary.textContent, 'MTV 80s');
  assert.equal(h.announce.textContent, 'Casting MTV 80s');

  h.frame('STANDBY', '3 PRESETS'); // uptime tick while the request runs
  assert.equal(h.primary.textContent, 'CASTING');

  h.frame('MTV 80s', 'STREAMS');
  assert.equal(h.primary.textContent, 'MTV 80s');
});

test('a refused cast shows CAST FAILED with the reason, then the live text', () => {
  const h = castHarness('idle', 'STANDBY');
  const settle = h.window.Chassis.vfd.pending();
  assert.equal(h.secondary.textContent, 'CONTACTING SOURCE');
  settle('UNSUPPORTED URL');
  assert.equal(h.primary.textContent, 'CAST FAILED');
  assert.equal(h.secondary.textContent, 'UNSUPPORTED URL');
  while (h.timers.length) h.timers.shift()();
  assert.equal(h.primary.textContent, 'STANDBY');
});

test('an accepted cast that changes nothing on screen gives the display back', () => {
  const h = castHarness('live', 'Alien');
  h.window.Chassis.vfd.pending('Alien')();
  assert.equal(h.primary.textContent, 'CASTING');
  while (h.timers.length) h.timers.shift()();
  assert.equal(h.primary.textContent, 'Alien');
});

test('an earlier cast settling does not end a later one', () => {
  const h = castHarness('idle', 'STANDBY');
  const first = h.window.Chassis.vfd.pending('One');
  h.window.Chassis.vfd.pending('Two');
  first('TIMED OUT');
  assert.equal(h.primary.textContent, 'CASTING');
  assert.equal(h.secondary.textContent, 'Two');
});

test('a session that dies announces the failure instead of a plain stop', () => {
  const h = castHarness('live', 'Alien');
  h.source.dispatch('state', { data: JSON.stringify({ state: 'idle' }) });
  h.frame('CAST FAILED', 'MISTER NOT RESPONDING', 'Alien');
  assert.equal(h.primary.textContent, 'CAST FAILED');
  assert.equal(h.announce.textContent, 'Cast failed. MISTER NOT RESPONDING');
});

test('a refusal with no detail does not repeat itself on both lines', () => {
  const h = castHarness('idle', 'STANDBY');
  h.window.Chassis.vfd.pending()('CAST FAILED');
  assert.equal(h.primary.textContent, 'CAST FAILED');
  assert.equal(h.secondary.textContent, 'COULD NOT START PLAYBACK');
});

test('the legends follow the display: title rows while playing, TEXT for messages', () => {
  const h = createHarness('live', { legends: 'title' });
  h.source.dispatch('vfd', {
    data: JSON.stringify({ primary: 'Blue Monday', secondary: 'New Order', tertiary: 'PC&L', legends: 'title artist album' }),
  });
  assert.equal(h.lit(), 'title artist album');

  h.window.Chassis.vfd.flash('PLEX', 'READY', '');
  assert.equal(h.lit(), 'text', 'a message is up');
  h.timers.splice(0).forEach((run) => run());
  assert.equal(h.lit(), 'title artist album', 'the live rows are back');

  h.window.Chassis.vfd.pending('LINK');
  assert.equal(h.lit(), 'text', 'CASTING is a message');
});

test('a message before the first event gives the server legends back', () => {
  const h = createHarness('live', { legends: 'title artist' });
  h.window.Chassis.vfd.flash('PLEX', 'READY', '');
  h.timers.splice(0).forEach((run) => run());
  assert.equal(h.lit(), 'title artist');
});
