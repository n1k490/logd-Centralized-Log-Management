// The filter is shared by all pages: what was chosen on the live page still counts in the search, and the other way round.
import { el } from './util.js';
import { t } from './lang.js';
import { api } from './api.js';
import { LEVELS } from './sheet.js';

export const FAC = 'kern user mail daemon auth syslog lpr news uucp cron authpriv ftp ntp audit alert clock local0 local1 local2 local3 local4 local5 local6 local7'.split(' ');
const ALL = [0, 1, 2, 3, 4, 5];
export const f = { src: [], lv: ALL, q: '', re: false, x: '', fac: '', g: '' }; // g: only this kind of error

// The filter lives in the address, so a view can be bookmarked or sent to a colleague. Only what differs from "everything" is written.
export function write(p = new URLSearchParams()) {
  for (const s of f.src) p.append('src', s);
  if (f.lv.length < LEVELS.length) p.set('lv', [...f.lv].sort().join(''));
  if (f.q) p.set('q', f.q);
  if (f.re) p.set('re', '1');
  if (f.x) p.set('x', f.x);
  if (f.fac !== '') p.set('fac', f.fac);
  if (f.g) p.set('g', f.g);
  return p;
}
export function read(p) {
  f.src = p.getAll('src').filter(Boolean);
  f.lv = p.has('lv') ? [...p.get('lv')].map(Number).filter((n) => n >= 0 && n < 6) : ALL;
  f.q = p.get('q') || ''; f.re = p.get('re') === '1'; f.x = p.get('x') || ''; f.fac = p.get('fac') || ''; f.g = p.get('g') || '';
}

// Bar connects the fields of one page with the filter. Every page has its own fields, marked with data-f.
export class Bar {
  constructor(root, onChange) {
    this.at = Object.fromEntries([...root.querySelectorAll('[data-f]')].map((e) => [e.dataset.f, e]));
    LEVELS.forEach((name, i) => this.at.lv.append(el('label', {}, el('input', { type: 'checkbox', value: i }), name)));
    FAC.forEach((n, i) => this.at.fac.append(el('option', { value: i }, n)));
    for (const k of ['lv', 're', 'fac']) this.at[k].addEventListener('change', onChange);
    this.onChange = onChange;
    this.g = '';
  }
  // the kind of error, with a button that takes it away
  kind() {
    const box = this.at.g, id = this.g = f.g;
    box.hidden = !id;
    if (!id) return;
    const name = el('span', {}, id.slice(0, 8));
    box.replaceChildren(el('b', {}, t('Error')), name, el('button', { type: 'button', class: 'plain', 'aria-label': t('All errors'), title: t('All errors'), onclick: () => { this.g = ''; box.hidden = true; this.onChange(); } }, '×'));
    title(id).then((s) => { if (this.g === id) { name.textContent = s; box.title = s; } });
  }
  show() {
    const a = this.at;
    a.q.value = f.q; a.re.checked = f.re; a.x.value = f.x; a.fac.value = f.fac;
    for (const c of a.lv.querySelectorAll('input')) c.checked = f.lv.includes(+c.value);
    this.kind();
    a.q.removeAttribute('aria-invalid');
  }
  // takes over what the person has set. false: nothing is different, or the regular expression is not finished
  take() {
    const a = this.at, lv = [...a.lv.querySelectorAll('input:checked')].map((c) => +c.value), q = a.q.value, re = a.re.checked, x = a.x.value, fac = a.fac.value;
    // forms that only the server knows, like (?i) or \Q, go there
    if (re && q && !valid(q) && !/\(\?[a-zA-Z-]+\)|\(\?P<|\\Q/.test(q)) { this.wrong(true); return false; }
    this.wrong(false);
    if (lv.join() === [...f.lv].sort().join() && q === f.q && re === f.re && x === f.x && fac === f.fac && this.g === f.g) return false;
    Object.assign(f, { lv, q, re, x, fac, g: this.g });
    return true;
  }
  wrong(on) { on ? this.at.q.setAttribute('aria-invalid', 'true') : this.at.q.removeAttribute('aria-invalid'); }
}
const titles = new Map();
async function title(id) {
  if (!titles.has(id)) {
    try { const e = await api('GET', 'error?brief=1&id=' + id); titles.set(id, e.title || e.class || id); } catch { return id; }
  }
  return titles.get(id);
}
function valid(q) { try { new RegExp(q); return true; } catch { return false; } }

// The texts of the filter as the server understands them: words, "exactly this" in quotes, and | between alternatives.
export function terms(s) {
  const out = [], gap = (c) => c === undefined || c === '|' || /\s/.test(c);
  for (let i = 0; i < s.length;) {
    if (gap(s[i])) { i++; continue; }
    let j = -1;
    if (s[i] === '"') for (j = i + 1; j < s.length; j++) if (s[j] === '"' && gap(s[j + 1]) && s.slice(i + 1, j).trim()) break;
    if (j > 0 && j < s.length) { out.push({ text: s.slice(i + 1, j).trim(), word: true }); i = j + 1; continue; }
    j = i;
    while (!gap(s[j])) j++;
    const w = s.slice(i, j), bare = w.replace(/^\*+|\*+$/g, '');
    out.push(bare && bare !== w ? { text: bare, any: true } : { text: w });
    i = j;
  }
  return out;
}

// What is highlighted in the lines. Numbers and ids count only as a whole, like in the search itself.
export function marks() {
  if (!f.q) return null;
  if (f.re) { try { return new RegExp(f.q, 'gi'); } catch { return null; } }
  const esc = (s) => s.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  const one = ({ text, word, any }) => {
    const edge = word ? '0-9a-z\\u0080-\\uffff' : any ? '' : /^(0x)?[0-9a-f]*\d[0-9a-f]*$/i.test(text) ? (/^\d{6,}$/.test(text) ? '0-9' : '0-9a-f') : /[^0-9a-z]/i.test(text) ? '0-9' : '';
    if (!edge) return esc(text);
    const side = (c) => new RegExp('[' + (edge === '0-9' ? edge : '0-9a-z\\u0080-\\uffff') + ']', 'i').test(c);
    return (side(text[0]) ? '(?<![' + edge + '])' : '') + esc(text) + (side(text.at(-1)) ? '(?![' + edge + '])' : '');
  };
  const list = terms(f.q).sort((a, b) => b.text.length - a.text.length).map(one);
  try { return list.length ? new RegExp(list.join('|'), 'gi') : null; } catch { return null; } // an old browser that does not know (?<!
}
