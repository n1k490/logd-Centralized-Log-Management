// The list on the left side: groups of servers, in them the servers, and in them the applications. Everything can be folded.
// What is chosen is a list of "@2" (a group, @0 has the servers without one), "10.0.0.5" (a server) and "10.0.0.5|nginx" (an application).
import { $, el, num, ago } from './util.js';
import { t } from './lang.js';

const SEC = 60;
export const sources = new Map(); // "host|app" -> {host, app, n: counts, e: errors, last, rate}
export const names = new Map();   // host -> shown name
export let groups = [];           // [{no, name}] in the order of the settings, without Other
let look = null;                  // changes on the server with every name and group
let member = new Map();           // host -> its group, "@2"
let mayGroup = () => false;       // whether this person can put servers into groups
let picked = new Set();           // empty: everything
let onPick = () => {};
let find = '';
let dirty = true;                 // the rows have to be made again
let counts = null, sum = 0;       // on the search page: "host|app" -> records found, instead of the lines per second
const colorOf = new Map();        // app -> 0..4, only for the applications that are ticked

export const key = (h, a) => h + '|' + a;
export const hostName = (h) => names.get(h) || h;
// Half of the applications on Windows begin with the same words, and where there is little room nothing else would be seen
export const appName = (a) => a.replace(/^Microsoft-Windows-(?=.)/, '');
export const groupKey = (h) => member.get(h) || '@0';
export const selection = () => picked;
const hostOf = (k) => { const i = k.indexOf('|'); return i < 0 ? k : k.slice(0, i); };
const isApp = (k) => k.includes('|');
const isGroup = (k) => k[0] === '@';

export function groupName(k) { return k === '@0' ? t('Other') : groups.find((g) => '@' + g.no === k)?.name || t('Deleted group'); }
export function label(k) {
  if (isGroup(k)) return groupName(k);
  return isApp(k) ? hostName(hostOf(k)) + ', ' + (k.slice(k.indexOf('|') + 1) || t('Unnamed')) : hostName(k);
}
export const isOne = (list) => list.length === 1 && isApp(list[0]); // only one application, so it need not be written in every line
// a choice in a few words
export function describe(list) {
  const l = [...list];
  return l.length > 3 ? l.slice(0, 2).map(label).join('; ') + ' +' + num(l.length - 2) : l.map(label).join('; ');
}
// whether a choice has this application in it, and whether it has anything of this server in it
export const covers = (list, h, a) => list.has(key(h, a)) || list.has(h) || list.has(groupKey(h));
export const touches = (list, h) => list.has(h) || list.has(groupKey(h)) || [...list].some((k) => isApp(k) && hostOf(k) === h);
export function color(app, set = 'a') { return 'var(--' + set + (colorOf.get(app) ?? '-none') + ')'; }

// An application keeps its colour as long as it is ticked. Five can be told apart, the rest stays grey.
function giveColors() {
  const on = new Set();
  if (picked.size) for (const s of sources.values()) if (covers(picked, s.host, s.app)) on.add(s.app);
  for (const a of [...colorOf.keys()]) if (!on.has(a)) colorOf.delete(a);
  for (const a of [...on].sort()) {
    if (colorOf.has(a)) continue;
    const used = new Set(colorOf.values());
    const free = [0, 1, 2, 3, 4].find((i) => !used.has(i));
    if (free === undefined) break;
    colorOf.set(a, free);
  }
}

export function initTree(cb, may) {
  onPick = cb; mayGroup = may;
  $('tree-find').addEventListener('input', (e) => { find = e.target.value.trim().toLowerCase(); hits.clear(); redraw(); });
}
function redraw() { dirty = true; draw(); }

/* ---------- what is open ---------- */

const store = { get() { try { return JSON.parse(localStorage.getItem('logd-tree')) || {}; } catch { return {}; } }, set(v) { try { localStorage.setItem('logd-tree', JSON.stringify(v)); } catch { /* private window */ } } };
const folds = store.get();  // group or server -> 1: open, 0: closed, as the person has left it
const hits = new Map();     // the same while something is looked for
let shown = new Set();      // open because something in it was chosen from another place

// auto: how it is as long as nobody has touched it
const isOpen = (id, auto) => (find ? hits.get(id) ?? auto : shown.has(id) || !!(folds[id] ?? auto));
function fold(id, open) {
  if (find) hits.set(id, open);
  else { shown.delete(id); folds[id] = open ? 1 : 0; store.set(folds); }
  redraw();
}

/* ---------- what is there ---------- */

export function setSelection(list) {
  const next = new Set(list), same = next.size === picked.size && [...next].every((k) => picked.has(k));
  picked = next;
  if (same) return;
  shown = new Set(); // whoever comes with a link sees where it leads
  for (const k of picked) if (!isGroup(k)) { shown.add(groupKey(hostOf(k))); if (isApp(k)) shown.add(hostOf(k)); }
  redraw();
  rows.get([...picked][0])?.num.parentElement.scrollIntoView({ block: 'nearest' });
}

// The archive may have logs of applications that are silent for a long time. They are in the list only while they are found.
export function setCounts(map, total) {
  const before = !!counts;
  counts = map; sum = total || 0;
  for (const [k, x] of sources) if (x.gone && !(map && map.has(k))) { sources.delete(k); dirty = true; }
  if (map) for (const k of map.keys()) if (!sources.has(k)) { const i = k.indexOf('|'); add(k, { host: k.slice(0, i), app: k.slice(i + 1), last: 0, gone: true }); }
  if (before !== !!map) { dirty = true; $('tree').classList.toggle('counts', !!map); }
  draw();
}
function add(k, s) { sources.set(k, { n: new Array(SEC).fill(0), e: new Array(SEC).fill(0), ...s }); dirty = true; }

// takes over the answer of api/hosts
export function setNames(d) {
  names.clear();
  for (const h of d.hosts) if (h.name || h.hostname) names.set(h.ip, h.name || h.hostname);
  groups = d.groups;
  member = new Map(d.hosts.filter((h) => groups.some((g) => g.no === h.group)).map((h) => [h.ip, '@' + h.group]));
  look = d.look;
  redraw();
}
export const isOld = (x) => look !== null && x !== undefined && x !== look; // the names and groups have changed since then

// full: [[host, app, last, [60 counts], [60 errors]], ...], without the counts if there was nothing
export function load(full) {
  for (const [k, x] of sources) if (!x.gone) sources.delete(k);
  for (const [host, app, last, n, e] of full) add(key(host, app), n ? { host, app, last, n: n.slice(-SEC), e: e.slice(-SEC) } : { host, app, last });
  redraw();
}

// tick: [[host, app, count, errors], ...] for the second that has just ended
export function tick(list, now) {
  const got = new Map(list.map((x) => [key(x[0], x[1]), x]));
  for (const [k, x] of got) if (!sources.has(k)) add(k, { host: x[0], app: x[1], last: now });
  for (const [k, s] of sources) {
    const x = got.get(k);
    s.n.push(x ? x[2] : 0); s.n.shift();
    s.e.push(x ? x[3] : 0); s.e.shift();
    if (x && x[2]) s.last = now;
  }
  draw(now);
}

const perSec = (r) => (r > 0 && r < 1 ? '<1' : num(r));
const rate = (s) => { let sum = 0; for (let i = SEC - 5; i < SEC; i++) sum += s.n[i]; return sum / 5; };

/* ---------- choosing ---------- */

const appsOf = (h) => [...sources.values()].filter((s) => s.host === h).map((s) => key(h, s.app));
const hostsOf = (g) => [...new Set([...sources.values()].map((s) => s.host))].filter((h) => groupKey(h) === g);
const inside = (id, k) => k !== id && (isGroup(id) ? !isGroup(k) && groupKey(hostOf(k)) === id : !isApp(id) && isApp(k) && hostOf(k) === id);

// 2: all of it is chosen, 1: a part, 0: nothing
function state(id) {
  if (picked.has(id) || !isGroup(id) && picked.has(groupKey(hostOf(id))) || isApp(id) && picked.has(hostOf(id))) return 2;
  if (isApp(id) || ![...picked].some((k) => inside(id, k))) return 0;
  return (isGroup(id) ? hostsOf(id) : appsOf(id)).every((k) => state(k) === 2) ? 2 : 1;
}

// adds a group, a server or an application to the others, or takes it out again
function toggle(id) {
  const next = new Set(picked), whole = state(id) === 2, g = isGroup(id) ? id : groupKey(hostOf(id));
  if (whole && !isGroup(id)) { // what it stands in falls into its parts
    if (next.delete(g)) for (const h of hostsOf(g)) next.add(h);
    if (isApp(id) && next.delete(hostOf(id))) for (const k of appsOf(hostOf(id))) next.add(k);
  }
  next.delete(id);
  for (const k of picked) if (inside(id, k)) next.delete(k);
  if (!whole) {
    next.add(id);
    const join = (all, up) => { if (all.length > 1 && all.every((k) => next.has(k))) { for (const k of all) next.delete(k); next.add(up); } };
    if (isApp(id)) join(appsOf(hostOf(id)), hostOf(id)); // all of its parts are the whole thing
    if (!isGroup(id)) join(hostsOf(g), g);
  }
  return next;
}

function pick(next) {
  picked = next;
  redraw();
  onPick(picked);
}
// a click on a name shows only that, and what is in it
function only(id, e, open) {
  if (e.ctrlKey || e.metaKey) { pick(toggle(id)); return; }
  if (picked.size === 1 && picked.has(id)) { if (open !== undefined) fold(id, !open); return; }
  if (open === false) fold(id, true);
  pick(new Set([id]));
}

/* ---------- the rows ---------- */

const order = new Intl.Collator(undefined, { numeric: true }).compare;
const rows = new Map(); // id -> {num, canvas, s, parts}: only what is on the screen
let allNum = null;

function draw(now = Date.now()) {
  if (dirty) { dirty = false; giveColors(); build(); }
  const n = new Map(), last = new Map();
  let total = 0;
  for (const s of sources.values()) {
    const v = counts ? counts.get(key(s.host, s.app)) || 0 : rate(s), g = groupKey(s.host), r = rows.get(key(s.host, s.app));
    total += v;
    for (const k of [g, s.host]) n.set(k, (n.get(k) || 0) + v);
    last.set(s.host, Math.max(last.get(s.host) || 0, s.last));
    if (!r) continue;
    write(r.num, v, now - s.last);
    if (!counts) ribbon(r.canvas, s);
  }
  for (const [id, r] of rows) if (!isApp(id)) write(r.num, n.get(id) || 0, isGroup(id) ? 0 : now - last.get(id));
  if (allNum) allNum.textContent = num(counts ? sum : total);
}
function write(box, v, idle) {
  const quiet = !counts && idle > 60000;
  box.textContent = quiet ? ago(idle) : counts || box.dataset.sum ? (v ? (counts ? num(v) : perSec(v)) : '') : perSec(v);
  box.classList.toggle('quiet', quiet);
  box.title = counts ? t('Records found') : quiet ? t('No logs for this long') : t('Lines per second');
}

function build() {
  const tree = $('tree'), at = tree.scrollTop, out = [], focus = document.activeElement?.dataset?.id && [document.activeElement.dataset.id, document.activeElement.dataset.part];
  rows.clear();
  // a row: what opens it, the box, the name, and the number on the right
  const row = (cls, id, name, more, open, extra) => {
    const st = state(id), numEl = el('span', { class: 'num' }), mine = (part, e) => { e.dataset.id = id; e.dataset.part = part; return e; };
    if (!isApp(id)) numEl.dataset.sum = '1';
    const box = mine('box', el('input', { type: 'checkbox', checked: st === 2, indeterminate: st === 1, 'aria-label': label(id), onchange: () => pick(toggle(id)) }));
    if (isApp(id)) box.style.setProperty('--c', color(id.slice(id.indexOf('|') + 1), 'b'));
    out.push(el('div', { class: cls + (st ? ' on' : '') },
      open === undefined ? '' : mine('fold', el('button', { type: 'button', class: 'fold', 'aria-expanded': String(open), 'aria-label': label(id), onclick: () => fold(id, !open) })),
      box, mine('name', el('button', { type: 'button', title: more || t('Only this one. Ctrl-click adds it to the others'), onclick: (e) => only(id, e, open) }, name)), extra || '', numEl));
    rows.set(id, { num: numEl, canvas: extra });
  };

  out.push(el('div', { class: 'all' + (picked.size ? '' : ' on') }, el('button', { type: 'button', onclick: () => pick(new Set()) }, t('All servers')),
    (allNum = el('span', { class: 'num', title: counts ? t('Records found') : t('Lines per second') }))));
  const hosts = new Map();
  for (const s of sources.values()) hosts.has(s.host) ? hosts.get(s.host).push(s.app) : hosts.set(s.host, [s.app]);
  const sorted = [...hosts.keys()].sort((a, b) => order(hostName(a), hostName(b)) || order(a, b));
  const all = [...groups.map((g) => '@' + g.no), '@0'].map((id) => ({ id, hosts: sorted.filter((h) => groupKey(h) === id) })).filter((g) => g.hosts.length);
  let some = false;
  for (const g of all) {
    const has = (s) => s.toLowerCase().includes(find), hit = has(groupName(g.id));
    // what is looked for may be the group, a server or an application
    const list = g.hosts.map((h) => ({ h, own: hit || has(hostName(h) + ' ' + h), apps: hosts.get(h).sort(order) })).map((x) => ({ ...x, found: x.apps.filter(has) })).filter((x) => x.own || x.found.length);
    if (!list.length) continue;
    some = true;
    const open = isOpen(g.id, find ? !hit : all.length === 1);
    row('grp', g.id, [groupName(g.id), el('span', { class: 'ip' }, num(g.hosts.length))], '', open);
    if (!open) continue;
    for (const x of list) {
      const wide = isOpen(x.h, !!find && !x.own);
      row('srv', x.h, [hostName(x.h), names.has(x.h) ? el('span', { class: 'ip' }, x.h) : ''], x.h, wide);
      if (wide) for (const a of x.own ? x.apps : x.found) row('leaf', key(x.h, a), appName(a) || t('Unnamed'), appName(a) === a ? '' : a, undefined, el('canvas', { width: 124, height: 36, 'aria-hidden': 'true' }));
    }
  }
  if (!sources.size) out.push(el('p', { class: 'none' }, t('No server has sent logs yet.')));
  else if (!some) out.push(el('p', { class: 'none' }, t('No such server or application.')));
  else if (hosts.size > 1 && !member.size && !find && mayGroup()) out.push(el('p', { class: 'none' }, el('a', { href: '#/settings/hosts' }, t('Put the servers into groups'))));
  let w = 10;
  for (const s of sources.values()) w = Math.max(w, hostName(s.host).length + appName(s.app).length + 2);
  document.documentElement.style.setProperty('--sw', Math.min(32, w) + 'ch');
  tree.replaceChildren(...out);
  tree.scrollTop = at;
  if (focus) tree.querySelector(`[data-id="${CSS.escape(focus[0])}"][data-part="${focus[1]}"]`)?.focus({ preventScroll: true });
}

// one bar for every second; the share of error lines is red
function ribbon(c, s) {
  const g = c.getContext('2d');
  const css = getComputedStyle(document.documentElement);
  const base = css.getPropertyValue('--cab-dim'), red = css.getPropertyValue('--cab-red'), line = css.getPropertyValue('--cab-line');
  g.clearRect(0, 0, 124, 36);
  const max = Math.max(4, ...s.n);
  for (let i = 0; i < SEC; i++) {
    const v = s.n[i], x = i * 2 + 2;
    if (!v) { g.fillStyle = line; g.fillRect(x, 34, 2, 2); continue; }
    const h = Math.max(3, Math.round(Math.sqrt(v / max) * 34)), r = s.e[i] ? Math.max(3, Math.round(h * Math.min(1, s.e[i] / v))) : 0;
    g.fillStyle = base; g.fillRect(x, 36 - h, 2, h - r);
    if (r) { g.fillStyle = red; g.fillRect(x, 36 - r, 2, r); }
  }
}
