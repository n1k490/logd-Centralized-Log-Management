// Small helpers shared by all pages.
import { lang, t } from './lang.js';

export const $ = (id) => document.getElementById(id);

// el('div', {class: 'x', onclick: fn}, 'text', childNode, ...)
export function el(tag, props, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === null || v === undefined || v === false) continue;
    if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (k === 'class') e.className = v;
    else if (k in e && k !== 'list' && k !== 'form') e[k] = v;
    else e.setAttribute(k, v === true ? '' : v);
  }
  for (const kid of kids.flat(Infinity)) if (kid !== null && kid !== undefined && kid !== false) e.append(kid);
  return e;
}

// puts new content into an element, with lists like in el
export function fill(box, ...kids) { box.replaceChildren(...kids.flat(Infinity).filter((k) => k || k === 0)); }

// 7312 -> "7,312", in Georgian "7 312"
export function num(n) { return String(Math.round(n)).replace(/\B(?=(\d{3})+(?!\d))/g, lang === 'ka' ? '\u00a0' : ','); }

// tn(5, '{0} line', '{0} lines'): English has two forms, Georgian uses the second one for every number
export function tn(n, one, many) { return t(Math.round(n) === 1 && lang === 'en' ? one : many, num(n)); }

export function bytes(n) {
  if (!n) return '0 GB';
  const u = ['B', 'KB', 'MB', 'GB', 'TB'];
  let i = 0;
  while (n >= 1000 && i < u.length - 1) { n /= 1000; i++; }
  return (n >= 100 || i === 0 ? Math.round(n) : n.toFixed(1).replace(/\.0$/, '')) + '\u00a0' + u[i];
}

export function ago(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return t('{0} s', s);
  if (s < 3600) return t('{0} min', Math.floor(s / 60));
  if (s < 86400) return t('{0} h', Math.floor(s / 3600));
  return t('{0} d', Math.floor(s / 86400));
}

// Times are shown in the time zone of the log server, whatever the browser uses.
let zone = 'Asia/Tbilisi';
let offKey = -1, offVal = 0;
export function setZone(z) { zone = z || 'UTC'; offKey = -1; }
function offset(ms) {
  const key = Math.floor(ms / 900000);
  if (key !== offKey) {
    const p = {};
    for (const x of new Intl.DateTimeFormat('en-US', { timeZone: zone, hourCycle: 'h23', year: 'numeric', month: 'numeric', day: 'numeric', hour: 'numeric', minute: 'numeric', second: 'numeric' }).formatToParts(ms)) p[x.type] = +x.value;
    offVal = Date.UTC(p.year, p.month - 1, p.day, p.hour, p.minute, p.second) - Math.floor(ms / 1000) * 1000;
    offKey = key;
  }
  return offVal;
}
const p2 = (n) => (n < 10 ? '0' : '') + n;
const p3 = (n) => (n < 10 ? '00' : n < 100 ? '0' : '') + n;
export function parts(ms) {
  const d = new Date(ms + offset(ms));
  return { y: d.getUTCFullYear(), mo: d.getUTCMonth() + 1, d: d.getUTCDate(), h: d.getUTCHours(), mi: d.getUTCMinutes(), s: d.getUTCSeconds(), ms: d.getUTCMilliseconds() };
}
export function clock(ms) {
  const p = parts(ms);
  return p2(p.h) + ':' + p2(p.mi) + ':' + p2(p.s) + '.' + p3(p.ms);
}
export function dateTime(ms) {
  const p = parts(ms);
  return p.y + '-' + p2(p.mo) + '-' + p2(p.d) + ' ' + clock(ms);
}
export const stamp = dateTime;
// without what is zero: 2026-12-28 21:50
export function shortTime(ms) { return dateTime(ms).replace(/(:\d\d):00\.000$/, '$1').replace(/\.000$/, ''); }

// The other way round: "2026-12-28 21:50:12", "2026-12-28", "28.12.2026", "12-28 21:50" or "21:50" as unix ms, or NaN.
// end: "until 2026-12-28" means the whole day, so it is the next midnight. With all "until 21:50" also means the whole minute.
export function parseTime(text, end, all) {
  text = text.replace(/^\s*(\d{1,2})\.(\d{1,2})\.(\d{4})/, '$3-$2-$1');
  const m = /^\s*(?:(?:(\d{4})[-/.])?(\d{1,2})[-/.](\d{1,2}))?(?:(?:^|[\sT]+)(\d{1,2}):(\d\d)(?::(\d\d)(?:[.,](\d{1,3}))?)?)?\s*$/.exec(text);
  if (!m || (!m[2] && !m[4])) return NaN;
  const now = parts(Date.now()), y = +(m[1] || now.y), mo = +(m[2] || now.mo), d = +(m[3] || now.d);
  const utc = Date.UTC(y, mo - 1, d, +(m[4] || 0), +(m[5] || 0), +(m[6] || 0), +(m[7] || '0').padEnd(3, '0'));
  const c = new Date(utc);
  if (c.getUTCMonth() !== mo - 1 || c.getUTCDate() !== d || +(m[4] || 0) > 23 || +(m[5] || 0) > 59 || +(m[6] || 0) > 59) return NaN;
  const at = utc + (end && !m[4] ? 86400000 : 0);
  let ms = at - offset(at);
  ms = at - offset(ms); // the zone counts at that moment, not at the same clock time in UTC
  return all && m[4] ? ms + (!m[6] ? 60000 : !m[7] ? 1000 : 1) : ms;
}
// a day for a sentence with "before": "25 November 2026"
export function day(ms) {
  const p = parts(ms);
  const months = t('January February March April May June July August September October November December').split(' ');
  return t('{0} {1} {2}', p.d, months[p.mo - 1], p.y);
}

let toastTimer;
export function toast(text) {
  const box = $('toast');
  box.textContent = text;
  box.classList.add('show');
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => box.classList.remove('show'), 4000);
}

// Asks before something that cannot be undone. Resolves to true or false.
export function confirmBox(title, text, yes, danger) {
  return new Promise((done) => {
    const d = $('dialog');
    const close = (v) => { d.close(); done(v); };
    d.replaceChildren(
      el('h2', {}, title),
      el('p', {}, text),
      el('div', { class: 'btns' },
        el('button', { type: 'button', onclick: () => close(false) }, t('Cancel')),
        el('button', { type: 'button', class: danger ? 'danger' : 'primary', onclick: () => close(true) }, yes)));
    d.oncancel = (e) => { e.preventDefault(); close(false); };
    d.showModal();
  });
}

export async function copy(text) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    const box = el('textarea', { value: text });
    document.body.append(box);
    box.select();
    document.execCommand('copy');
    box.remove();
  }
  toast(t('Copied'));
}
