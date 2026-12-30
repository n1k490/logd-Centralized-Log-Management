// What logd has found: the alerts that are going on, and those that are over.
import { $, el, fill, num, tn, dateTime, shortTime, toast } from './util.js';
import { t, tr } from './lang.js';
import { api } from './api.js';
import { can } from './settings.js';
import { ignoreBox, nowhere } from './watching.js';
import { gaps } from './errors.js';
import * as tree from './tree.js';

const FRESH = 10000;
let d = null, no = 0, timer = 0, picked = 0;
let src = []; // the servers that are picked on the left. This page has its own, so that nobody misses an alert because of a filter in the logs

export function initAlerts() {
  document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && !$('page-alerts').hidden && !$('dialog').open && !$('a-detail').hidden) pick(0); });
}

export function openAlerts(query) {
  const p = new URLSearchParams(query);
  picked = +p.get('no') || 0;
  src = p.getAll('src').filter(Boolean);
  tree.setSelection(src);
  load();
  clearInterval(timer);
  timer = setInterval(() => { if (!document.hidden && !getSelection().toString() && !$('dialog').open) load(); }, FRESH);
}
export function leaveAlerts() { clearInterval(timer); no++; $('a-detail').hidden = true; }

async function load() {
  const mine = ++no;
  try {
    const x = await api('GET', 'alerts');
    if (mine !== no) return;
    d = x;
    draw();
  } catch (e) { if (mine === no) $('a-list').replaceChildren(el('p', { class: 'error' }, e.message)); }
}

function show() {
  const p = new URLSearchParams();
  for (const s of src) p.append('src', s);
  if (picked) p.set('no', picked);
  history.replaceState(null, '', '#/alerts' + (p.size ? '?' + p : ''));
  if (d) draw();
}
function pick(n) { picked = n; show(); }
export function pickSources(list) { src = list; tree.setSelection(list); show(); }

// whether an alert is about something that is picked on the left
function wanted(a) {
  if (!src.length || (!a.host && !a.app && !a.hosts)) return true;
  const list = new Set(src), hosts = a.host ? [a.host] : a.hosts || [...tree.sources.values()].filter((s) => s.app === a.app).map((s) => s.host);
  return hosts.some((h) => (a.app ? tree.covers(list, h, a.app) : tree.touches(list, h)));
}

// how long something took or takes
export function long(ms) {
  const m = Math.max(1, Math.round(ms / 60000));
  return m < 120 ? tn(m, '{0} minute', '{0} minutes') : m < 2880 ? tn(Math.round(m / 60), '{0} hour', '{0} hours') : tn(Math.round(m / 1440), '{0} day', '{0} days');
}

const today = (ms) => shortTime(ms).slice(0, 10);
function draw() {
  const list = $('a-list'), top = list.scrollTop, open = d.open.filter(wanted), past = d.past.filter(wanted), out = [];
  out.push(el('h2', {}, open.length ? tn(open.length, '{0} alert now', '{0} alerts now') : src.length ? t('No alerts from these servers now') : t('Everything is as usual')));
  if (!open.length && !src.length) out.push(el('p', { class: 'lead' }, t('An alert appears here when errors increase sharply, a server goes silent, a disk fills up, or logd itself has a problem.')));
  if (!d.sent) out.push(nowhere());
  out.push(...open.map(row));
  let last = '';
  for (const a of past) {
    if (today(a.start) !== last) { last = today(a.start); out.push(el('h3', {}, last === today(Date.now()) ? t('Over, today') : t('Over, {0}', last))); }
    out.push(row(a));
  }
  list.replaceChildren(...out);
  list.scrollTop = top;
  const a = picked && [...d.open, ...d.past].find((x) => x.no === picked), box = $('a-detail');
  if (a) detail(box, a); else box.hidden = true;
}

const cls = (a) => (a.end ? 'over' : a.high ? 'high' : 'warn');
function row(a) {
  return el('a', { class: 'event ' + cls(a) + (a.no === picked ? ' on' : ''), href: '#/alerts?no=' + a.no, onclick: (e) => { if (!e.ctrlKey && !e.metaKey) { e.preventDefault(); pick(a.no === picked ? 0 : a.no); } } },
    el('span', { class: 'at' }, a.end ? shortTime(a.start).slice(11, 16) : dateTime(a.start).slice(today(a.start) === today(Date.now()) ? 11 : 5, 16)),
    el('span', { class: 'what' }, el('b', {}, tr(a.who)), el('span', {}, tr(a.text)), a.title ? el('span', { class: 'why' }, gaps(a.title)) : ''),
    el('span', { class: 'when' }, a.stays ? t('usual now') : long((a.end || Date.now()) - a.start)));
}

function detail(box, a) {
  const until = a.end || Date.now(), from = a.start - 10 * 60000, to = until + 5 * 60000, edit = can('editor');
  const where = (a.host ? [a.host] : a.hosts || []).map((h) => (a.app ? tree.key(h, a.app) : h));
  const link = (page, more = {}) => { const p = new URLSearchParams(more); for (const s of where) p.append('src', s); p.set('from', from); p.set('to', to); return '#/' + page + '?' + p; };
  const buttons = [];
  if (a.kind === 'errors' || a.kind === 'new') buttons.push(el('a', { class: 'button primary', href: link('errors', a.fault ? { e: a.fault } : {}) }, t('Show errors')));
  if (a.kind === 'text') { const p = new URLSearchParams(a.query); p.set('from', from); p.set('to', to); buttons.push(el('a', { class: 'button primary', href: '#/search?' + p }, t('Show records'))); }
  if (a.kind === 'silent' && a.host) buttons.push(el('a', { class: 'button primary', href: link('search') }, t('The last logs')));
  if (edit && a.fault && (a.kind === 'errors' || a.kind === 'new')) buttons.push(el('button', { type: 'button', onclick: async () => {
    try { const x = await api('GET', 'error?last=604800000&id=' + a.fault); ignoreBox(x.error, load); } catch (e) { toast(e.message); }
  } }, t('Ignore this error')));
  if (edit && a.kind === 'silent' && a.host) buttons.push(el('button', { type: 'button', onclick: async () => {
    try { await api('POST', 'watch/skip', { host: a.host, app: a.app || '', on: a.skip }); toast(a.skip ? t('It is watched again') : t('No more alerts when it is silent')); a.skip = !a.skip; draw(); setTimeout(load, 500); } catch (e) { toast(e.message); }
  } }, a.skip ? t('Watch it again') : t('Do not watch it')));
  if (a.kind === 'disk') buttons.push(el('a', { class: 'button', href: '#/settings/retention' }, t('Retention')));
  if (a.kind === 'system') buttons.push(el('a', { class: 'button', href: '#/settings/status' }, t('Status')));
  fill(box, el('header', {}, el('h2', {}, t('Alert')), el('button', { type: 'button', class: 'plain', onclick: () => pick(0) }, t('Close'))),
    el('p', { class: 'a-who' }, tr(a.who)), el('p', {}, tr(a.text)),
    a.stays ? el('div', { class: 'notice' }, t('It went on for 24 hours, so it counts as usual now.')) : '',
    buttons.length ? el('div', { class: 'btns' }, buttons) : '',
    el('dl', {}, [[t('Began'), shortTime(a.start).slice(0, 16)], [t('Ended'), a.end ? shortTime(a.end).slice(0, 16) : t('Not yet')], [t('Duration'), long(until - a.start)],
      a.kind === 'errors' && [t('Errors'), t('{0}, at most {1} in 5 minutes', num(a.n), num(a.peak))], a.hosts && [t('Servers'), a.hosts.map(tree.hostName).join(', ')],
      a.kind === 'text' && a.host && [t('From'), a.app + ', ' + tree.hostName(a.host)]].filter(Boolean).map(([k, y]) => [el('dt', {}, k), el('dd', {}, y)])),
    a.title ? [el('h3', {}, a.kind === 'text' ? t('The last record') : a.kind === 'new' ? t('The error') : t('The most frequent error')), el('pre', {}, gaps(a.title))] : '');
  box.hidden = false;
}
