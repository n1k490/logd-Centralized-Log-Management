// The paper: a list of log lines that keeps up with thousands of lines per second.
// Only the rows that are visible exist in the page. All rows have the same height.
import { el, clock, dateTime, tn } from './util.js';
import { color, hostName, appName } from './tree.js';

export const ROW = 20;
const OVER = 8;
const MAX_TEXT = 4000;
export const LEVELS = ['TRACE', 'DEBUG', 'INFO', 'WARN', 'ERROR', 'FATAL'];
const isWindows = (e) => e.logger.startsWith('EventID ');
// writes tabs as spaces up to the next column that n divides
const untab = (s, n) => s.split('\t').reduce((a, x) => a + ' '.repeat(n - a.length % n) + x);
const CLS = ['dim', 'dim', '', 'warn', 'err', 'err fatal'];

export class Sheet {
  // rows: {e: event, k: line number inside the event}; an event with a stack trace takes several rows
  // still: a list that does not run along with new lines; dated: every line shows its date too
  constructor(scroller, sheet, max, onPick) {
    Object.assign(this, { scroller, sheet, max, onPick, rows: [], base: 0, events: 0, longest: 0, fold: false, raw: false, follow: true, still: false, dated: false, mark: null, picked: null, pool: [], dirty: false });
    this.cw = 0;
    this.lastTop = 0;
    scroller.addEventListener('scroll', () => this.scrolled(), { passive: true });
    // new lines come so often that the first small step upwards must count at once
    scroller.addEventListener('wheel', (e) => { if (e.deltaY < 0 && !e.shiftKey) this.leaveEnd(); }, { passive: true });
    scroller.addEventListener('keydown', (e) => { if (['ArrowUp', 'PageUp', 'Home'].includes(e.key)) this.leaveEnd(); });
    new ResizeObserver(() => { if (this.follow) this.toEnd(); this.paint(); }).observe(scroller);
    sheet.addEventListener('click', (ev) => {
      const r = ev.target.closest('.row');
      if (!r || r.at === undefined || getSelection().toString()) return;
      const row = this.rows[r.at - this.base];
      if (!row || !row.e) return;
      if (ev.target.closest('.more')) this.toggle(row.e);
      else { this.picked = row.e; this.onPick(row.e); this.paint(); }
    });
  }

  atEnd() { return this.scroller.scrollTop + this.scroller.clientHeight >= this.scroller.scrollHeight - 2; }

  leaveEnd() {
    if (!this.follow || this.scroller.scrollHeight <= this.scroller.clientHeight) return;
    this.follow = false;
    this.onFollow?.(false);
  }

  // looks where the person is now, also before the browser reports it as an event
  scrolled() {
    const top = this.scroller.scrollTop, up = top < this.lastTop - 1, down = top > this.lastTop + 1;
    this.lastTop = top;
    if (this.still) {
      if (top < ROW * 20 && this.rows.length) this.onTop?.();
      if (top + this.scroller.clientHeight > (this.rows.length - 40) * ROW && this.rows.length) this.onEnd?.();
      this.paint();
      return;
    }
    if (up && !this.atEnd()) this.leaveEnd();
    else if (down && !this.follow && this.atEnd()) { this.follow = true; this.onFollow?.(true); }
    if (top < ROW * 10 && !this.follow) this.onTop?.();
    this.paint();
  }

  clear() {
    this.rows = []; this.base = 0; this.events = 0; this.longest = 0; this.picked = null; this.follow = !this.still;
    this.size(); this.scroller.scrollTop = this.lastTop = 0; this.paint();
  }

  lines(e) { return e.lines || (e.lines = e.msg.split('\n')); }

  // a record of Windows explains itself in up to 60 lines, so only the first one is shown until somebody wants more
  isOpen(e) { return e.open ?? !(this.fold || isWindows(e)); }

  rowsOf(e, out) {
    const l = this.lines(e);
    const open = this.isOpen(e);
    const n = open ? l.length : 1;
    for (let k = 0; k < n; k++) {
      out.push({ e, k });
      const w = Math.min(MAX_TEXT, l[k].length);
      if (w > this.longest) this.longest = w;
    }
  }

  // adds events at the end and drops the oldest rows when there are too many
  add(list) {
    for (const e of list) this.rowsOf(e, this.rows);
    this.events += list.length;
    this.trim();
    this.size();
    if (this.follow) this.toEnd();
    this.paint();
  }

  // older events in front of everything, without moving what the person looks at
  prepend(list) {
    const front = [];
    for (const e of list) this.rowsOf(e, front);
    if (!front.length) return;
    this.rows = front.concat(this.rows);
    this.base -= front.length;
    this.events += list.length;
    this.size();
    if (this.follow) this.toEnd(); else this.moveBy(front.length * ROW);
    this.paint();
  }

  first() { return this.rows.find((r) => r.e)?.e; }
  last() { return this.rows.findLast((r) => r.e)?.e; }
  center(e) { const at = this.rows.findIndex((r) => r.e === e); if (at >= 0) { this.scroller.scrollTop = Math.max(0, at * ROW - this.scroller.clientHeight / 3); this.lastTop = this.scroller.scrollTop; this.paint(); } }

  moveBy(px) { this.scroller.scrollTop += px; this.lastTop = this.scroller.scrollTop; }

  gap(text) { this.rows.push({ e: null, text }); this.size(); }

  trim() {
    if (this.still || this.rows.length < this.max * 1.1) return;
    let cut = this.rows.length - this.max;
    while (cut < this.rows.length && this.rows[cut].k) cut++; // never start in the middle of an event
    for (let i = 0; i < cut; i++) if (this.rows[i].e && !this.rows[i].k) this.events--;
    this.rows.splice(0, cut);
    this.base += cut;
    if (!this.follow) this.moveBy(-cut * ROW);
  }

  // changes how stack traces are shown and keeps the first visible event in place
  setFold(v) { this.fold = v; for (const r of this.rows) if (r.e) r.e.open = undefined; this.rebuild(); }
  setRaw(v) { this.raw = v; this.paint(); }
  toggle(e) { e.open = !this.isOpen(e); this.rebuild(); }
  rebuild() {
    const top = Math.floor(this.scroller.scrollTop / ROW), first = this.rows[top], shift = this.scroller.scrollTop - top * ROW;
    const out = [];
    this.longest = 0;
    for (const r of this.rows) { if (!r.e) out.push(r); else if (r.k === 0) this.rowsOf(r.e, out); }
    this.rows = out;
    this.size();
    if (this.follow) this.toEnd();
    else if (first) { this.scroller.scrollTop = Math.max(0, out.findIndex((r) => (first.e ? r.e === first.e : r === first))) * ROW + shift; this.lastTop = this.scroller.scrollTop; }
    this.paint();
  }

  size() {
    if (!this.cw) { const p = el('span', {}, '0'.repeat(100)); p.style.cssText = 'position:absolute;visibility:hidden'; this.sheet.append(p); this.cw = p.getBoundingClientRect().width / 100; p.remove(); }
    this.sheet.style.height = this.rows.length * ROW + 'px';
    this.sheet.style.width = Math.ceil((this.longest + 60) * this.cw) + 'px';
  }

  toEnd() { this.follow = true; this.scroller.scrollTop = this.scroller.scrollHeight; this.lastTop = this.scroller.scrollTop; }

  paint() {
    if (this.dirty) return;
    this.dirty = true;
    requestAnimationFrame(() => { this.dirty = false; this.draw(); });
  }

  draw() {
    const top = this.scroller.scrollTop, h = this.scroller.clientHeight;
    const a = Math.max(0, Math.floor(top / ROW) - OVER), b = Math.min(this.rows.length, Math.ceil((top + h) / ROW) + OVER);
    let i = 0;
    for (let at = a; at < b; at++, i++) {
      let r = this.pool[i];
      if (!r) { r = this.make(); this.pool.push(r); this.sheet.append(r); }
      this.fill(r, this.rows[at], at);
    }
    for (; i < this.pool.length; i++) if (!this.pool[i].hidden) { this.pool[i].hidden = true; this.pool[i].row = null; }
  }

  make() {
    const r = el('div', { class: 'row' });
    r.t = el('span', { class: 't' }); r.s = el('span', { class: 's' }); r.l = el('span', { class: 'l' }); r.m = el('span', { class: 'm' });
    r.append(r.t, r.s, r.l, r.m);
    return r;
  }

  fill(r, row, at) {
    const abs = at + this.base;
    r.hidden = false;
    r.at = abs;
    r.style.transform = 'translateY(' + at * ROW + 'px)';
    const band = Math.floor(abs / 3) % 2 ? ' bar' : '';
    const pick = row.e && row.e === this.picked ? ' picked' : '';
    const open = row.e ? this.isOpen(row.e) : false;
    const cls = 'row' + band + pick + (row.e ? ' ' + CLS[row.e.lv] : ' gap');
    if (r.className !== cls) r.className = cls;
    if (r.row === row && r.open === open && r.mk === this.mark && r.raw === this.raw) return;
    r.row = row; r.open = open; r.mk = this.mark; r.raw = this.raw;
    if (!row.e) { r.t.textContent = r.s.textContent = r.l.textContent = ''; r.m.textContent = row.text; r.style.removeProperty('--c'); return; }
    const e = row.e, l = this.lines(e);
    r.style.setProperty('--c', color(e.app));
    if (row.k === 0) {
      r.t.textContent = this.dated ? dateTime(e.ts).slice(5) : clock(e.ts);
      r.s.textContent = hostName(e.host) + ' ' + appName(e.app);
      r.l.textContent = LEVELS[e.lv];
      const body = this.raw ? 0 : Math.min(e.body, l[0].length);
      r.m.replaceChildren();
      if (body && e.logger) this.text(r.m, e.logger.slice(e.logger.lastIndexOf('.') + 1) + '  ', 'p');
      this.text(r.m, l[0].slice(body, body + MAX_TEXT) + (l[0].length > body + MAX_TEXT ? '…' : ''));
      if (l.length > 1 && !open) r.m.append(el('button', { type: 'button', class: 'more' }, tn(l.length - 1, '{0} more line', '{0} more lines')));
    } else {
      r.t.textContent = r.s.textContent = r.l.textContent = '';
      r.m.replaceChildren();
      this.text(r.m, untab(l[row.k].slice(0, MAX_TEXT), isWindows(e) ? 8 : 4), 'p');
    }
  }

  // writes text and highlights what the filter looked for
  text(into, s, cls) {
    const box = cls ? el('span', { class: cls }) : into;
    if (cls) into.append(box);
    if (!this.mark) { box.append(s); return; }
    let at = 0, m;
    this.mark.lastIndex = 0;
    while ((m = this.mark.exec(s)) && m[0]) {
      if (m.index > at) box.append(s.slice(at, m.index));
      box.append(el('mark', {}, m[0]));
      at = m.index + m[0].length;
    }
    box.append(s.slice(at));
  }
}
