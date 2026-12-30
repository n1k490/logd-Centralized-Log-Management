// The search page: looks through everything that is stored, the newest logs first. The answer comes step by step,
// so the first lines are there at once, even if the whole search takes minutes.
import { $, el, num, tn, bytes, shortTime, parseTime, toast } from './util.js';
import { t, tr } from './lang.js';
import { api, needLogin } from './api.js';
import { Sheet } from './sheet.js';
import { Chart } from './chart.js';
import { Bar, f, write, read, marks } from './filter.js';
import { showDetail, nearAddress } from './detail.js';
import { ruleBox } from './watching.js';
import { can } from './settings.js';
import * as tree from './tree.js';

const MIN = 60000, HOUR = 60 * MIN, DAY = 24 * HOUR;
const TIMES = [[15 * MIN, t('Last 15 minutes')], [HOUR, t('Last hour')], [4 * HOUR, t('Last 4 hours')], [DAY, t('Last 24 hours')], [7 * DAY, t('Last 7 days')], [30 * DAY, t('Last 30 days')], [0, t('Everything stored')]];
const PAGE = 500;          // records of one page, as on the server
const MAX_ROWS = 100000;   // records kept in the browser

let sheet, chart, bar, onFilter = () => {};
const time = { last: DAY, from: 0, to: 0, old: false };
// everything about the search on the screen
let s = fresh();
function fresh() { return { query: null, plan: null, ctl: null, state: 'idle', total: 0, found: new Map(), at: 0, ms: 0, began: 0, error: '', more: false, asleep: false, part: 0, done: 0 }; }

export const event = (x) => ({ id: x[0], ts: x[1], host: x[2], app: x[3], lv: x[4], fac: x[5], logger: x[6], body: x[7], msg: x[8], recv: x[9], fault: x[10] });

export function initSearch(filterChanged) {
  onFilter = filterChanged;
  const page = $('page-search');
  sheet = new Sheet($('s-paper'), $('s-sheet'), Infinity, (e) => showDetail($('s-detail'), e, hideDetail, [[t('Lines around it'), (x) => { location.hash = nearAddress(x); }], [t('Only this application'), (x) => { f.src = [tree.key(x.host, x.app)]; go(); }]]));
  Object.assign(sheet, { still: true, dated: true, follow: false });
  sheet.onEnd = loadMore;
  chart = new Chart($('hist'), (from, to) => { Object.assign(time, { last: 0, from, to }); go(); });
  bar = new Bar(page, () => { bar.take(); go(); });
  $('ask').addEventListener('submit', (e) => { e.preventDefault(); submit(); });
  $('s-x').addEventListener('keydown', (e) => { if (e.key === 'Enter') submit(); });
  for (const [ms, name] of TIMES) $('s-time').append(el('option', { value: ms }, name));
  $('s-time').append(el('option', { value: 'dates' }, t('Choose dates…')));
  $('s-time').addEventListener('change', () => {
    if ($('s-time').value === 'dates') { openDates(); $('s-from').focus(); $('s-from').select(); return; }
    Object.assign(time, { last: +$('s-time').value, from: 0, to: 0 });
    bar.take(); go();
  });
  for (const id of ['s-from', 's-to']) $(id).addEventListener('keydown', (e) => { if (e.key === 'Enter') submit(); });
  $('s-old').addEventListener('change', (e) => { time.old = e.target.checked; go(); });
  $('s-raw').addEventListener('change', (e) => sheet.setRaw(e.target.checked));
  $('s-fold').addEventListener('change', (e) => sheet.setFold(e.target.checked));
  $('s-stop').addEventListener('click', () => { if (s.state === 'run' || s.state === 'wait') stop(); else run(true); });
  $('s-wider').addEventListener('click', wider);
  $('s-export').addEventListener('click', exportBox);
  $('s-save').addEventListener('click', saveBox);
  $('s-alert').addEventListener('click', () => ruleBox({ name: f.q, query: write().toString(), count: 1, minutes: 5 }));
  $('s-saved').addEventListener('change', (e) => { const x = saved[+e.target.value]; e.target.value = ''; if (x) location.hash = '#/search?' + x.query; });
  document.addEventListener('keydown', (e) => {
    if (page.hidden || $('dialog').open || e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === 'Escape' && !$('s-detail').hidden) { hideDetail(); return; }
    if (/^(INPUT|SELECT|TEXTAREA|BUTTON)$/.test(e.target.tagName)) return;
    if (e.key === '/') { e.preventDefault(); $('s-q').focus(); $('s-q').select(); }
  });
}

/* ---------- address ---------- */

function timeParams(p) {
  if (time.from) { p.set('from', time.from); p.set('to', time.to); } else if (time.last) p.set('last', time.last);
  else p.set('last', 'all');
  if (time.old) p.set('old', '1');
  return p;
}
export function searchAddress() { return '#/search?' + timeParams(write()); }

// opens the page. The same address again shows what is already there, unless time has gone on.
export function openSearch(query) {
  const p = new URLSearchParams(query);
  read(p);
  if (p.get('from') && p.get('to')) Object.assign(time, { last: 0, from: +p.get('from'), to: +p.get('to') });
  else Object.assign(time, { last: p.get('last') === 'all' ? 0 : +p.get('last') || DAY, from: 0, to: 0 });
  time.old = p.get('old') === '1';
  bar.show();
  $('s-old').checked = time.old;
  if (time.from) { openDates(); $('s-time').value = 'dates'; } else {
    $('s-dates').hidden = true;
    $('s-time').value = TIMES.some(([ms]) => ms === time.last) ? time.last : DAY;
  }
  tree.setSelection(f.src);
  onFilter();
  loadSaved();
  if (s.query === key() && s.state !== 'bad' && (time.from || Date.now() - s.done < 60000 || s.state === 'run' || s.asleep)) { s.asleep = false; tree.setCounts(s.found, s.total); sheet.paint(); return; }
  run();
}
const key = () => timeParams(write()).toString();
export function pickSources(list) { f.src = list; go(); }
// The search goes on when another page is opened, so that coming back from the lines around a record costs nothing.
export function leaveSearch(stay) { s.asleep = stay; if (!stay && (s.state === 'run' || s.state === 'wait')) stop(); tree.setCounts(null); hideDetail(); }

// After a logout nothing of it may be left for the next person.
export function forgetSearch() {
  s.ctl?.abort();
  clearTimeout(timer);
  s = fresh(); saved = [];
  sheet.clear(); chart.reset([]); hideDetail();
  tree.setCounts(null);
}

function go() {
  const to = searchAddress();
  if (location.hash === to) openSearchAgain(); else location.hash = to; // the address leads to openSearch
}
function openSearchAgain() { s.query = null; openSearch(location.hash.split('?')[1] || ''); }

function submit() {
  bar.take();
  if ($('s-q').getAttribute('aria-invalid')) return;
  if (!$('s-dates').hidden) {
    const from = parseTime($('s-from').value), until = $('s-to').value.trim();
    let to = until ? parseTime(until, true) : Date.now();
    if (to === from) to = parseTime(until, true, true); // the same moment twice: this minute or this second
    $('s-from').setAttribute('aria-invalid', String(!from)); $('s-to').setAttribute('aria-invalid', String(!to || to <= from));
    if (!from || !to || to <= from) { toast(!from || !to ? t('Write a time like {0}', '2026-12-28 21:50') : t('The end must be later than the start')); return; }
    Object.assign(time, { last: 0, from, to });
  }
  go();
}
function openDates() {
  const from = time.from || s.plan?.from || Date.now() - DAY, to = time.to || s.plan?.to || Date.now();
  $('s-dates').hidden = false;
  $('s-from').value = shortTime(from); $('s-to').value = shortTime(to);
  for (const id of ['s-from', 's-to']) $(id).removeAttribute('aria-invalid');
}
function wider() {
  const { from, to } = s.plan, more = to - from;
  Object.assign(time, { last: 0, from: from - more, to: Math.min(to + more, Math.max(to, Date.now())) });
  go();
}

/* ---------- running ---------- */

async function run(goOn) {
  s.ctl?.abort();
  const p = write();
  if (!goOn) {
    s = fresh();
    s.query = key();
    sheet.clear(); sheet.mark = marks();
    hideDetail();
    if (time.from) { p.set('from', time.from); p.set('to', time.to); } else if (time.last) p.set('last', time.last);
  } else { // the rest of a search that was stopped, or whose connection was lost
    p.set('from', s.plan.from); p.set('to', s.plan.to); p.set('at', s.at); p.set('have', sheet.events);
  }
  if (time.old) p.set('old', '1');
  p.set('bars', Math.round(Math.max(30, Math.min(160, $('hist').clientWidth / 9))));
  const mine = s, ctl = s.ctl = new AbortController();
  s.state = 'run'; s.began = Date.now(); s.error = '';
  if (!f.lv.length) { s.state = 'nolevel'; chart.reset([]); show(); return; }
  $('s-paper').classList.toggle('nosrc', tree.isOne(f.src));
  show();
  try {
    const r = await fetch('api/search?' + p, { signal: ctl.signal, credentials: 'same-origin' });
    if (r.status === 401) { needLogin(); return; }
    if (!r.ok) { const d = await r.json().catch(() => null); throw new Error((d && tr(d.say || d.error)) || t('Server error ({0})', r.status)); }
    const reader = r.body.getReader(), text = new TextDecoder();
    let rest = '';
    for (;;) {
      const { done, value } = await reader.read();
      if (mine !== s || ctl.signal.aborted) return;
      if (done) break;
      const l = (rest + text.decode(value, { stream: true })).split('\n');
      rest = l.pop();
      for (const x of l) take(JSON.parse(x), goOn);
      show();
    }
    if (s.state === 'run' || s.state === 'wait') { s.state = 'lost'; } // the end did not come
  } catch (e) {
    if (mine !== s || ctl.signal.aborted) return;
    if (s.plan) s.state = 'lost'; else { s.state = 'bad'; s.error = e instanceof TypeError ? t('Cannot reach the server') : e.message; }
  }
  s.done = Date.now();
  show();
}

function take(d, goOn) {
  if (d.k === 'plan') {
    if (goOn) { s.plan.indexed = d.indexed; return; }
    s.plan = d; s.at = time.old ? d.from : d.to;
    chart.reset(d.edges);
  } else if (d.k === 'wait') s.state = 'wait';
  else if (d.k === 'step') {
    s.state = 'run';
    s.at = time.old ? d.to : d.from; s.part = d.done;
    for (const [, , n] of d.bars) s.total += n;
    for (const [h, a, n] of d.src) { const k = tree.key(h, a); s.found.set(k, (s.found.get(k) || 0) + n); }
    chart.add(d.bars);
    if (d.rows.length) sheet.add(d.rows.map(event));
    if (s.more) { s.more = false; loadMore(); }
  } else if (d.k === 'end') { s.state = 'end'; s.ms = d.ms; s.at = time.old ? s.plan.to : s.plan.from; } else if (d.k === 'bad') { s.state = 'lost'; s.error = tr(d.say); }
}

function stop() { s.ctl?.abort(); s.state = 'stopped'; s.done = Date.now(); show(); }

/* ---------- more records ---------- */

// The next page starts after the last record that is there. The bars tell how far the server has to look for it.
let busy = false;
async function loadMore() {
  const e = sheet.last(), mine = s, old = time.old;
  if (busy || !e || !s.plan || sheet.events >= s.total || sheet.events >= MAX_ROWS) return;
  const { edges } = s.plan, n = edges.length - 1, sum = (i) => chart.sums[i].reduce((a, x) => a + x, 0);
  let i = old ? 0 : n - 1, seen = 0; // records up to the end of bar i
  for (;; i += old ? 1 : -1) {
    seen += sum(i);
    if (seen >= sheet.events + PAGE || i === (old ? n - 1 : 0)) break;
  }
  const edge = old ? Math.min(edges[i + 1], s.plan.to) : Math.max(edges[i], s.plan.from);
  if (s.state === 'run' && (old ? s.at < edge : s.at > edge)) { s.more = true; show(); return; } // not searched yet, comes back after the next step
  const p = write();
  for (const [k, v] of Object.entries({ from: s.plan.from, to: s.plan.to, ts: e.ts, id: e.id, edge })) p.set(k, v);
  if (old) p.set('old', '1');
  busy = true; show();
  try {
    const l = await api('GET', 'rows?' + p);
    if (mine === s) {
      sheet.add(l.map(event));
      if (!l.length) s.total = Math.min(s.total, sheet.events); // logs were deleted meanwhile
    }
  } catch (x) { if (mine === s) toast(x.message); }
  busy = false;
  if (mine === s) show();
}

/* ---------- what is written around the lines ---------- */

let timer = 0;
function show() {
  chart.rest(...(!s.plan || s.state === 'end' ? [0, 0] : time.old ? [s.at, s.plan.to] : [s.plan.from, s.at]));
  tree.setCounts(s.asleep ? null : s.found, s.total);
  const running = s.state === 'run' || s.state === 'wait', open = s.plan && (s.state === 'stopped' || s.state === 'lost');
  $('s-count').textContent = s.plan ? (s.state === 'end' ? tn(s.total, 'Found {0} record', 'Found {0} records') : tn(s.total, '{0} record so far', '{0} records so far')) : running ? t('Searching') : '';
  $('s-state').textContent = stateText();
  $('s-stop').hidden = !running && !open;
  $('s-stop').textContent = running ? t('Stop') : t('Continue');
  $('s-export').disabled = $('s-wider').disabled = !s.plan;
  $('s-export').disabled ||= !s.total;
  $('s-alert').hidden = !can('editor');
  const slow = s.plan && s.plan.indexed < 1;
  $('s-note').hidden = !slow;
  if (slow) $('s-note').textContent = t('Logs from before the update are being prepared for fast search: {0}% done. Until then a search in them takes longer.', Math.floor(s.plan.indexed * 100));
  empty();
  foot();
  clearTimeout(timer);
  if (running && !$('page-search').hidden) timer = setTimeout(show, 500);
}

function stateText() {
  const now = Date.now();
  if (s.state === 'wait') return t('Waiting until another search is finished');
  if (s.state === 'end') return s.ms < 10000 ? t('{0} s', (Math.max(s.ms, 10) / 1000).toFixed(2)) : t('{0} s', num(s.ms / 1000));
  if (s.state === 'stopped') return t('Stopped at {0}', shortTime(s.at));
  if (s.state === 'lost') return (s.error || t('Connection lost')) + '. ' + t('Searched as far as {0}', shortTime(s.at));
  if (s.state !== 'run' || !s.plan || now - s.began < 1000) return '';
  return Math.floor(s.part * 100) + '%, ' + (!time.old && s.plan.fast && s.at <= s.plan.fast ? t('in the archive now, at {0}', shortTime(s.at)) : t('now at {0}', shortTime(s.at)));
}

function empty() {
  const box = $('s-empty');
  let title = '', text = '';
  if (sheet.rows.length) { box.hidden = true; return; }
  if (s.state === 'bad') [title, text] = [t('The search did not work'), s.error];
  else if (s.state === 'nolevel') [title, text] = [t('No level is selected'), t('Turn on at least one above.')];
  else if (s.state === 'end') {
    const first = s.plan.first;
    [title, text] = [t('Nothing found'), !first ? t('No logs are stored yet.') : first >= s.plan.to ? t('The oldest stored log is from {0}.', shortTime(first)) : t('Try a longer time or a shorter text.')];
  } else if (s.plan && s.state === 'run' && Date.now() - s.began > 1500) title = t('Nothing found yet');
  box.hidden = !title;
  box.replaceChildren(el('b', {}, title), el('span', {}, text));
}

function foot() {
  const parts = [], n = sheet.events;
  if (n) {
    parts.push(el('span', {}, n >= s.total && s.state === 'end' ? t('All of them are shown') : t('{0} shown', num(n))));
    if (n >= MAX_ROWS) parts.push(el('span', {}, t('More do not fit here. Choose a shorter time or export them.')));
    else if (busy || s.more) parts.push(el('span', {}, t('Loading more')));
    else if (n < s.total) parts.push(el('span', {}, t('Scroll down for more')));
  }
  if (s.plan && s.plan.first > s.plan.from) parts.push(el('span', {}, t('The oldest stored log is from {0}.', shortTime(s.plan.first))));
  const sel = tree.selection();
  if (sel.size) parts.push(el('span', {}, tree.describe(sel)));
  $('s-foot').replaceChildren(...parts);
}

function hideDetail() { $('s-detail').hidden = true; sheet.picked = null; sheet.paint(); }

/* ---------- export ---------- */

function exportBox() {
  const d = $('dialog'), plan = s.plan;
  const kind = (value, title, text, checked) => el('label', { class: 'choice' }, el('input', { type: 'radio', name: 'format', value, checked }), el('span', {}, el('b', {}, title), el('span', {}, text)));
  const names = el('input', { type: 'checkbox', checked: s.found.size > 1 }), gz = el('input', { type: 'checkbox', checked: true });
  // an estimate from the records that are here
  const seen = sheet.rows.filter((r) => r.k === 0).slice(0, 2000), size = seen.length ? seen.reduce((a, r) => a + r.e.msg.length + 1, 0) / seen.length * s.total : 0;
  const start = (e) => {
    e.preventDefault();
    const p = write();
    p.set('from', plan.from); p.set('to', plan.to);
    p.set('format', d.querySelector('[name=format]:checked').value);
    if (gz.checked) p.set('gz', '1');
    if (names.checked) p.set('names', '1');
    d.close();
    const a = el('a', { href: 'api/export?' + p, download: '' });
    document.body.append(a); a.click(); a.remove();
    toast(t('The download has started'));
  };
  d.replaceChildren(el('form', { onsubmit: start },
    el('h2', {}, t('Export')),
    el('p', {}, s.state === 'end' ? tn(s.total, '{0} record, the oldest first.', '{0} records, the oldest first.') + (size > 1e6 ? ' ' + t('About {0} of text.', bytes(size)) : '') : t('Everything that matches the filter from {0} to {1}, also what this page has not searched yet.', shortTime(plan.from), shortTime(plan.to))),
    kind('log', t('Text'), t('The lines as they are in the log files'), true),
    el('label', { class: 'check under' }, names, el('span', {}, t('Server and application before every record'))),
    kind('csv', 'CSV', t('For Excel and other tables')),
    kind('json', 'JSON', t('One object per line, for programs')),
    el('label', { class: 'check' }, gz, el('span', {}, t('Compress (.gz)'))),
    el('div', { class: 'btns' }, el('button', { type: 'button', onclick: () => d.close() }, t('Cancel')), el('button', { type: 'submit', class: 'primary' }, t('Download')))));
  d.oncancel = null;
  d.showModal();
}

/* ---------- saved searches ---------- */

let saved = [];
async function loadSaved() {
  try { saved = await api('GET', 'saved'); } catch { return; }
  $('s-saved').hidden = !saved.length;
  $('s-saved').replaceChildren(el('option', { value: '' }, t('Saved searches')), ...saved.map((x, i) => el('option', { value: i }, x.name)));
  $('s-saved').value = '';
}

function saveBox() {
  const d = $('dialog'), name = el('input', { type: 'text', required: true, maxLength: 80, value: f.q });
  const list = el('ul', { class: 'saved' });
  const draw = () => list.replaceChildren(...saved.map((x) => el('li', {}, el('span', {}, x.name),
    el('button', { type: 'button', class: 'plain', onclick: async () => { try { await api('DELETE', 'saved', { name: x.name }); await loadSaved(); draw(); } catch (e) { toast(e.message); } } }, t('Delete')))));
  const save = async (e) => {
    e.preventDefault();
    try {
      await api('PUT', 'saved', { name: name.value.trim(), query: key() });
      d.close();
      toast(t('Saved'));
      loadSaved();
    } catch (x) { toast(x.message); }
  };
  draw();
  d.replaceChildren(el('form', { onsubmit: save },
    el('h2', {}, t('Save search')),
    el('p', {}, time.from ? t('The filter and the time from {0} to {1}.', shortTime(time.from), shortTime(time.to)) : t('The filter and the time: {0}.', $('s-time').selectedOptions[0].textContent)),
    el('label', {}, t('Name'), name),
    saved.length ? el('div', {}, el('h3', {}, t('Already saved')), list) : '',
    el('div', { class: 'btns' }, el('button', { type: 'button', onclick: () => d.close() }, t('Cancel')), el('button', { type: 'submit', class: 'primary' }, t('Save')))));
  d.oncancel = null;
  d.showModal();
  name.select();
}
