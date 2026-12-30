// The errors. All records that differ only in numbers, names and times are one kind of error and one row here.
import { $, el, fill, num, tn, ago, shortTime, copy, toast } from './util.js';
import { t } from './lang.js';
import { api } from './api.js';
import { Chart } from './chart.js';
import { LEVELS } from './sheet.js';
import { f } from './filter.js';
import { can } from './settings.js';
import { ignoreBox, stopIgnoring } from './watching.js';
import { nearAddress } from './detail.js';
import { textOf } from './fields.js';
import { event } from './search.js';
import * as tree from './tree.js';

const HOUR = 3600000, DAY = 24 * HOUR;
const TIMES = [[HOUR, t('Last hour')], [4 * HOUR, t('Last 4 hours')], [DAY, t('Last 24 hours')], [7 * DAY, t('Last 7 days')], [30 * DAY, t('Last 30 days')], [0, t('Everything stored')]];
const FRESH = 30000; // how often the list is asked again

const v = { last: DAY, from: 0, to: 0, text: '', sort: '', fresh: false, quiet: false, e: '' }; // what is on the page
let d = null, no = 0, timer = 0, chart, onFilter = () => {};

export function initErrors(filterChanged) {
  onFilter = filterChanged;
  for (const [ms, name] of TIMES) $('e-time').append(el('option', { value: ms }, name));
  chart = new Chart($('e-hist'), (from, to) => go({ last: 0, from, to }));
  $('e-ask').addEventListener('submit', (e) => { e.preventDefault(); go({ text: $('e-text').value.trim() }); });
  let wait;
  $('e-text').addEventListener('input', () => { clearTimeout(wait); wait = setTimeout(() => go({ text: $('e-text').value.trim() }), 350); });
  $('e-time').addEventListener('change', (e) => { if (e.target.value !== 'dates') go({ last: +e.target.value, from: 0, to: 0 }); });
  $('e-sort').addEventListener('change', (e) => go({ sort: e.target.value }));
  $('e-new').addEventListener('change', (e) => go({ fresh: e.target.checked }));
  $('e-quiet').addEventListener('change', (e) => go({ quiet: e.target.checked }));
  document.addEventListener('keydown', (e) => {
    if ($('page-errors').hidden || $('dialog').open || e.ctrlKey || e.metaKey || e.altKey) return;
    if (e.key === 'Escape' && v.e) { go({ e: '' }); return; }
    if (/^(INPUT|SELECT|TEXTAREA|BUTTON)$/.test(e.target.tagName)) return;
    if (e.key === '/') { e.preventDefault(); $('e-text').focus(); $('e-text').select(); }
  });
}

/* ---------- address ---------- */

function timeParams(p) {
  if (v.from) { p.set('from', v.from); p.set('to', v.to); } else p.set('last', v.last || 'all');
  return p;
}
function params(change = {}) {
  const x = { ...v, ...change }, p = new URLSearchParams();
  for (const s of f.src) p.append('src', s);
  if (x.from) { p.set('from', x.from); p.set('to', x.to); } else p.set('last', x.last || 'all');
  if (x.text) p.set('t', x.text);
  if (x.sort) p.set('sort', x.sort);
  if (x.fresh) p.set('new', '1');
  if (x.quiet) p.set('quiet', '1');
  if (x.e) p.set('e', x.e);
  return p;
}
export function errorsAddress(change = { e: '' }) { return '#/errors?' + params(change); }
export function pickSources(list) { f.src = list; go({}); }
function go(change) { const to = errorsAddress(change); if (location.hash === to) openErrors(to.split('?')[1]); else location.hash = to; }

export function openErrors(query) {
  const p = new URLSearchParams(query);
  if (!d || p.has('src') || p.has('last') || p.has('from')) f.src = p.getAll('src').filter(Boolean);
  if (p.get('from') && p.get('to')) Object.assign(v, { last: 0, from: +p.get('from'), to: +p.get('to') });
  else if (p.has('last')) Object.assign(v, { last: p.get('last') === 'all' ? 0 : +p.get('last') || DAY, from: 0, to: 0 });
  Object.assign(v, { text: p.get('t') || '', sort: p.get('sort') || '', fresh: p.get('new') === '1', quiet: p.get('quiet') === '1', e: p.get('e') || '' });
  const time = $('e-time');
  time.querySelector('[value=dates]')?.remove();
  if (v.from) time.append(el('option', { value: 'dates' }, shortTime(v.from).slice(5, 16) + ' – ' + shortTime(v.to).slice(5, 16)));
  time.value = v.from ? 'dates' : TIMES.some(([ms]) => ms === v.last) ? v.last : DAY;
  if (document.activeElement !== $('e-text')) $('e-text').value = v.text;
  $('e-sort').value = v.sort; $('e-new').checked = v.fresh; $('e-quiet').checked = v.quiet;
  tree.setSelection(f.src);
  onFilter();
  if (d && d.asked === params({ e: '' }).toString() && Date.now() - d.at < FRESH) { draw(); if (v.e) open(); else close(); }
  else load();
  clearInterval(timer);
  timer = setInterval(() => { if (!v.from && !document.hidden && !getSelection().toString() && !$('dialog').open) load(true); }, FRESH);
}
export function leaveErrors(forget) { clearInterval(timer); no++; close(); tree.setCounts(null); if (forget) { d = null; $('e-list').replaceChildren(); } }

/* ---------- list ---------- */

async function load(again) {
  const mine = ++no;
  if (!again) { $('e-state').textContent = d ? t('Loading') : ''; if (v.e) open(); else close(); }
  try {
    const asked = params({ e: '' }).toString(), x = await api('GET', 'errors?' + asked);
    if (mine !== no) return;
    d = Object.assign(x, { asked, at: Date.now() });
    $('e-state').textContent = '';
    chart.reset(d.edges);
    for (const g of d.errors) chart.add(g.bars.map(([i, n]) => [i, 4, n]));
    chart.draw();
    draw();
  } catch (x) {
    if (mine !== no) return;
    if (again && d) { $('e-state').textContent = x.message; return; }
    d = null;
    $('e-list').replaceChildren(); $('e-count').textContent = ''; $('e-state').textContent = '';
    empty(t('The errors cannot be shown'), x.message);
  }
}

function draw() {
  const counts = new Map(), list = $('e-list'), top = list.scrollTop;
  for (const g of d.errors) for (const s of g.sources) { const k = tree.key(s.host, s.app); counts.set(k, (counts.get(k) || 0) + s.n); }
  tree.setCounts(counts, d.total);
  $('e-count').textContent = tn(d.kinds, '{0} kind of error', '{0} kinds of errors') + (d.kinds ? ', ' + tn(d.total, '{0} record', '{0} records') : '');
  if (d.kinds > d.errors.length) $('e-state').textContent = t('the first {0} are shown', num(d.errors.length));
  $('e-quiet-text').textContent = d.quiet ? t('Also ignored ({0})', num(d.quiet)) : t('Also ignored');
  list.replaceChildren(...d.errors.map(row));
  list.scrollTop = top;
  if (d.errors.length) { $('e-empty').hidden = true; return; }
  if (v.text || v.fresh || f.src.length) empty(t('No such errors'), t('Try a longer time or a shorter text.'));
  else if (d.since > d.from) empty(t('No errors yet'), t('Errors are collected since {0}. Those from before are only in the search.', shortTime(d.since).slice(0, 16)));
  else empty(t('No errors in this time'), d.quiet ? t('{0} are ignored.', num(d.quiet)) : '');
}
function empty(title, text) { $('e-empty').hidden = false; $('e-empty').replaceChildren(el('b', {}, title), el('span', {}, text || '')); }

// a text with its gaps: what stands there is different every time
export function gaps(text) { return text.split('…').flatMap((s, i) => (i ? [el('i', { class: 'gap' }, '…'), s] : [s])); }
const short = (name) => name.slice(name.lastIndexOf('.') + 1);
export const reason = (g) => (g.class ? short(g.class) + (g.cause ? ': ' + g.cause : '') : g.cause);
export const isNew = (g) => d && d.since < d.from && g.known >= d.from;

function row(g) {
  const why = reason(g), hosts = [...new Set(g.sources.map((s) => tree.hostName(s.host)))];
  return el('a', { class: 'kind' + (g.id === v.e ? ' on' : '') + (g.quiet ? ' off' : ''), href: errorsAddress({ e: g.id }) },
    el('b', { class: 'n' }, num(g.n)), spark(g.bars, d.edges.length - 1),
    el('span', { class: 'what' },
      el('span', { class: 'title' }, gaps(g.title || why), g.rest ? el('em', {}, t('texts that are too different')) : ''),
      g.title && why ? el('span', { class: 'why' }, gaps(why)) : '',
      el('span', { class: 'where' }, el('span', {}, [g.app || t('Unnamed'), g.logger && short(g.logger)].filter(Boolean).join(', ')), el('span', {}, hosts.slice(0, 3).join(', ') + (hosts.length > 3 ? ' +' + (hosts.length - 3) : '')))),
    el('span', { class: 'when' }, el('span', {}, t('{0} ago', ago(Date.now() - g.last))),
      g.quiet ? el('span', {}, t('ignored')) : isNew(g) ? el('b', { class: 'new' }, t('new')) : el('span', {}, t('since {0}', shortTime(g.known).slice(0, 10)))));
}

const NS = 'http://www.w3.org/2000/svg';
function spark(bars, n) {
  const w = 120, h = 26, max = Math.max(1, ...bars.map((b) => b[1])), step = w / Math.max(1, n);
  const s = document.createElementNS(NS, 'svg'), p = document.createElementNS(NS, 'path');
  let path = '';
  for (const [i, c] of bars) { const y = Math.max(2, Math.round(c / max * h)), x = i * step; path += `M${x.toFixed(1)} ${h}V${h - y}H${(x + Math.max(1.5, step - .6)).toFixed(1)}V${h}Z`; }
  p.setAttribute('d', path);
  for (const [k, x] of Object.entries({ viewBox: `0 0 ${w} ${h}`, width: w, height: h, class: 'spark', 'aria-hidden': 'true' })) s.setAttribute(k, x);
  s.append(p);
  return s;
}

/* ---------- one error ---------- */

let shown = '';
function close() { $('e-detail').hidden = true; shown = ''; for (const a of $('e-list').querySelectorAll('.on')) a.classList.remove('on'); }

async function open() {
  const id = v.e, box = $('e-detail'), mine = no, p = timeParams(new URLSearchParams({ id }));
  if (shown !== id) { box.replaceChildren(head(), el('p', { class: 'lead' }, t('Loading'))); box.hidden = false; box.scrollTop = 0; }
  shown = id;
  let x;
  try { x = await api('GET', 'error?' + p); } catch (e) { if (shown === id) box.replaceChildren(head(), el('p', { class: 'error' }, e.message)); return; }
  if (shown !== id || $('page-errors').hidden) return;
  if (x.error.id !== id && mine === no) { shown = v.e = x.error.id; history.replaceState(null, '', errorsAddress({})); if (d) draw(); } // it was taken over by another one
  detail(box, x);
}
const head = () => el('header', {}, el('h2', {}, t('Error')), el('button', { type: 'button', class: 'plain', onclick: () => go({ e: '' }) }, t('Close')));

function detail(box, x) {
  const g = x.error, why = reason(g), last = x.last.length ? event(x.last[x.last.length - 1]) : null;
  const plot = el('div', { class: 'hist' }), edit = can('editor');
  const records = (host, app) => { const p = new URLSearchParams(); if (host) p.append('src', tree.key(host, app)); p.set('g', g.id); return '#/search?' + timeParams(p); };
  const again = () => { d = null; load(); };
  fill(box, head(),
    el('p', { class: 'big-text' }, gaps(g.title || why || g.id)),
    g.title && why ? el('p', { class: 'why' }, gaps(why)) : '',
    x.exceptions.map((e) => el('div', { class: 'notice' }, el('span', {}, ignoredText(e)), e.note ? el('span', {}, '“' + e.note + '”') : '',
      edit ? el('div', { class: 'btns' }, el('button', { type: 'button', onclick: () => stopIgnoring(e.no, again) }, t('Stop ignoring'))) : '')),
    el('div', { class: 'btns' },
      el('a', { class: 'button primary', href: records() }, t('Show records')),
      last ? el('a', { class: 'button', href: nearAddress(last) }, t('Lines around it')) : '',
      edit && !g.sources.every((s) => s.quiet) ? el('button', { type: 'button', onclick: () => ignoreBox(g, again) }, t('Ignore')) : '',
      el('button', { type: 'button', onclick: () => copy(location.origin + location.pathname + errorsAddress({})) }, t('Copy link'))),
    el('dl', {}, [[t('Application'), g.app || t('Unnamed')], g.logger && [t('Logger'), g.logger], g.place && [t('Place in the code'), g.place], [t('Level'), LEVELS[g.level]],
      g.known && [t('First time'), shortTime(g.known).slice(0, 16)], g.n && [t('Last time'), shortTime(last ? last.ts : g.last)], [t('In this time'), tn(g.n, '{0} record', '{0} records')]]
      .filter(Boolean).map(([k, y]) => [el('dt', {}, k), el('dd', {}, y)])),
    plot,
    g.sources.length ? el('table', { class: 'small' }, el('thead', {}, el('tr', {}, el('th', {}, t('Server')), el('th', { class: 'n' }, t('Records')), el('th', {}, t('First')), el('th', {}, t('Last')))),
      el('tbody', {}, g.sources.map((s) => el('tr', { class: s.quiet ? 'off' : '' }, el('td', {}, el('a', { href: records(s.host, s.app) }, tree.hostName(s.host))), el('td', { class: 'n' }, num(s.n)), el('td', {}, shortTime(s.first).slice(5, 16)), el('td', {}, shortTime(s.last).slice(5, 16)))))) : '',
    last ? [el('h3', {}, t('The last record')), textOf(last.msg)] : '');
  const c = new Chart(plot, (from, to) => go({ last: 0, from, to }));
  c.reset(x.edges);
  c.add(g.bars.map(([i, n]) => [i, 4, n]));
  c.draw();
}

export function ignoredText(e) {
  const where = e.host ? t('on {0}', tree.hostName(e.host)) : t('on all servers');
  return e.until ? t('{0} ignores this error {1} until {2}.', e.by, where, shortTime(e.until).slice(0, 16)) : t('{0} ignores this error {1}.', e.by, where);
}
