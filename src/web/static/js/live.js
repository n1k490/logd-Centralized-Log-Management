// Live page: filters, the stream and the details of one line.
import { $, el, num, tn, toast } from './util.js';
import { t, tr } from './lang.js';
import { api } from './api.js';
import { Sheet } from './sheet.js';
import { Bar, f, write, read, marks } from './filter.js';
import { showDetail, nearAddress } from './detail.js';
import { event } from './search.js';
import * as tree from './tree.js';

const MAX_ROWS = 50000;   // rows kept in the browser
const MAX_WAIT = 50000;   // events kept while paused

let sheet, es = null, paused = false, held = [], heldLost = 0, lost = 0, state = 'off', boot = '', openedAt = 0;
let older = 'yes'; // yes: scrolling up asks for more, busy: asking, no: there is nothing before
let onNewSource = () => {}, onFilter = () => {}, bar;

export function initLive(newSource, filterChanged) {
  onNewSource = newSource; onFilter = filterChanged;
  sheet = new Sheet($('paper'), $('sheet'), MAX_ROWS, (e) => showDetail($('detail'), e, hideDetail, [[t('Lines around it'), (x) => { location.hash = nearAddress(x); }], [t('Only this application'), (x) => pickSources([tree.key(x.host, x.app)])]]));
  sheet.onFollow = (end) => { if (!end && !paused && sheet.rows.length) setPaused(true); else if (end && paused && !$('pause').dataset.hand) setPaused(false); };
  sheet.onTop = loadOlder;
  bar = new Bar($('page-live'), changed);
  let timer;
  for (const id of ['f-q', 'f-x']) $(id).addEventListener('input', () => { clearTimeout(timer); timer = setTimeout(changed, 350); });
  $('f-raw').addEventListener('change', (e) => sheet.setRaw(e.target.checked));
  $('f-fold').addEventListener('change', (e) => sheet.setFold(e.target.checked));
  $('clear').addEventListener('click', () => { sheet.clear(); lost = 0; hideDetail(); foot(); });
  $('pause').addEventListener('click', () => { const on = !paused; $('pause').dataset.hand = on ? '1' : ''; setPaused(on); });
  $('resume').addEventListener('click', () => { $('pause').dataset.hand = ''; setPaused(false); });
  document.addEventListener('keydown', (e) => {
    if ($('page-live').hidden || $('dialog').open || e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === 'Escape' && !$('detail').hidden) { hideDetail(); return; }
    if (/^(INPUT|SELECT|TEXTAREA|BUTTON)$/.test(e.target.tagName)) return;
    if (e.key === '/') { e.preventDefault(); $('f-q').focus(); }
    if (e.key === ' ') { e.preventDefault(); $('pause').click(); }
  });
}

export function liveAddress() { const q = write().toString(); return '#/live' + (q ? '?' + q : ''); }
function save() { history.replaceState(null, '', liveAddress()); onFilter(); }
function changed() { if (bar.take()) { save(); restart(); } }
export function pickSources(list) { f.src = list; tree.setSelection(list); save(); restart(); }

export function startLive(query) {
  read(new URLSearchParams(query));
  bar.show();
  tree.setSelection(f.src);
  onFilter();
  restart();
}
export function stopLive() { if (es) es.close(); es = null; state = 'off'; }

// On the other pages only the source list needs the stream. A click on a source leads back to the live page.
export function startSources() {
  if (es) es.close();
  state = 'sources';
  es = new EventSource('api/live?sources=1');
  common();
}
function common() {
  es.addEventListener('src', (m) => tree.load(JSON.parse(m.data)));
  es.addEventListener('tick', (m) => {
    const d = JSON.parse(m.data), before = tree.sources.size;
    tree.tick(d.s, d.t);
    if (tree.sources.size !== before) onNewSource();
    document.dispatchEvent(new CustomEvent('logd-tick', { detail: d }));
  });
}

function restart() {
  if (es) es.close();
  sheet.clear();
  held = []; heldLost = 0; lost = 0; older = 'yes';
  $('pause').dataset.hand = '';
  setPaused(false);
  hideDetail();
  sheet.mark = marks();
  $('paper').classList.toggle('nosrc', tree.isOne(f.src));
  if (!f.lv.length) { state = 'nolevel'; empty(); return; }
  state = 'connecting';
  openedAt = Date.now();
  es = new EventSource('api/live?' + params());
  es.addEventListener('hello', (m) => {
    const d = JSON.parse(m.data);
    if (boot && boot !== d.boot && sheet.rows.length) sheet.gap(t('The server was restarted'));
    boot = d.boot;
    state = 'on';
    empty(); foot();
  });
  common();
  es.addEventListener('log', (m) => take(JSON.parse(m.data)));
  es.addEventListener('old', (m) => { sheet.prepend(JSON.parse(m.data).map(event)); empty(); foot(); });
  es.addEventListener('bad', (m) => { state = 'bad'; es.close(); $('f-q').setAttribute('aria-invalid', 'true'); empty(tr(JSON.parse(m.data))); });
  es.onerror = () => { if (state === 'on') { state = 'lost'; foot(); empty(); } if (es.readyState === 2) document.dispatchEvent(new CustomEvent('logd-check')); };
  empty(); foot();
}

function params() {
  const p = new URLSearchParams();
  for (const s of f.src) p.append('src', s);
  p.set('lv', f.lv.join(''));
  if (f.q) p.set('q', f.q);
  if (f.re) p.set('re', '1');
  if (f.x) p.set('x', f.x);
  if (f.fac !== '') p.set('fac', f.fac);
  return p;
}

async function loadOlder() {
  const e = sheet.first();
  if (older !== 'yes' || !e) return;
  older = 'busy';
  foot();
  const now = es, p = params();
  p.set('before', e.id); p.set('ts', e.ts);
  try {
    const list = await api('GET', 'older?' + p);
    if (now !== es) return; // the filter has changed meanwhile
    sheet.prepend(list.map(event));
    older = list.length ? 'yes' : 'no';
  } catch (x) { if (now === es) { older = 'yes'; toast(x.message); } }
  foot();
}

function take(d) {
  const list = d.b.map(event);
  if (!paused) sheet.scrolled();
  if (paused) {
    for (const e of list) held.push(e);
    heldLost += d.d || 0;
    if (held.length > MAX_WAIT) { heldLost += held.length - MAX_WAIT; held.splice(0, held.length - MAX_WAIT); }
    resumeText();
  } else {
    if (d.d) { lost += d.d; sheet.gap(tn(d.d, '{0} record skipped: the stream is too fast for a browser. The database keeps everything.', '{0} records skipped: the stream is too fast for a browser. The database keeps everything.')); }
    sheet.add(list);
  }
  empty(); foot();
}

function setPaused(on) {
  if (paused === on) { resumeText(); return; }
  paused = on;
  $('pause').textContent = on ? t('Resume') : t('Pause');
  if (!on) {
    if (heldLost) { lost += heldLost; sheet.gap(tn(heldLost, '{0} record skipped during the pause. The database keeps everything.', '{0} records skipped during the pause. The database keeps everything.')); }
    const list = held;
    held = []; heldLost = 0;
    sheet.follow = true;
    sheet.add(list);
    sheet.toEnd();
  }
  resumeText(); foot();
}
function resumeText() {
  const n = held.length + heldLost;
  $('resume').hidden = !paused;
  $('resume').textContent = n ? tn(n, '{0} new record, resume', '{0} new records, resume') : t('Resume');
}

function empty(message) {
  const box = $('empty');
  if (sheet.rows.length && state !== 'bad') { box.hidden = true; return; }
  let title, text;
  if (state === 'nolevel') [title, text] = [t('No level is selected'), t('Turn on at least one above.')];
  else if (state === 'bad') [title, text] = [t('The regular expression is wrong'), message || ''];
  else if (state === 'lost') [title, text] = [t('Connection lost'), t('It comes back by itself when the server can be reached.')];
  else if (state === 'connecting') { box.hidden = true; return; }
  else if (!tree.sources.size) [title, text] = [t('No logs yet'), t('Send syslog to this server and the lines appear here.')];
  else if (Date.now() - openedAt < 400) { box.hidden = true; setTimeout(empty, 450); return; }
  else [title, text] = [t('No lines match this filter'), t('They appear here as soon as they arrive.')];
  box.replaceChildren(el('b', {}, title), el('span', {}, text));
  box.hidden = false;
}

function foot() {
  const parts = [];
  if (state === 'lost') parts.push(el('span', { class: 'lost' }, t('Connection lost, trying again')));
  parts.push(el('span', {}, tn(sheet.events, '{0} record on screen', '{0} records on screen')));
  if (paused) parts.push(el('span', {}, t('Paused')));
  if (older === 'busy') parts.push(el('span', {}, t('Loading older records')));
  if (older === 'no') parts.push(el('span', {}, t('Nothing older')));
  if (lost) parts.push(el('span', { class: 'lost' }, t('{0} skipped', num(lost))));
  const sel = tree.selection();
  if (sel.size) parts.push(el('span', {}, tree.describe(sel)));
  $('foot').replaceChildren(...parts);
}

function hideDetail() { $('detail').hidden = true; sheet.picked = null; sheet.paint(); }
