// The number of records over time, one bar for every piece of time and one colour for every kind of level.
// Dragging over the bars, or a click on one of them, picks a shorter time.
import { el, num, parts, stamp } from './util.js';
import { t } from './lang.js';

// from the bottom: what matters most stands on the line, so its height can be compared
export const KINDS = [
  { name: 'ERROR', levels: [4, 5], cls: 'k-err' },
  { name: 'WARN', levels: [3], cls: 'k-warn' },
  { name: 'INFO', levels: [2], cls: 'k-info' },
  { name: 'DEBUG', levels: [0, 1], cls: 'k-debug' },
];
const kindOf = [3, 3, 2, 1, 0, 0];
const NS = 'http://www.w3.org/2000/svg';
const TOP = 6, FOOT = 18; // px above the highest bar and for the times below
const svg = (tag, props) => { const e = document.createElementNS(NS, tag); for (const [k, v] of Object.entries(props)) e.setAttribute(k, v); return e; };

export class Chart {
  constructor(box, onPick) {
    this.box = box; this.onPick = onPick;
    this.key = el('div', { class: 'key' });
    this.tip = el('div', { class: 'tip', hidden: true });
    this.area = el('div', { class: 'plot' }, this.tip);
    box.replaceChildren(this.key, this.area);
    this.edges = []; this.sums = []; this.todo = null;
    new ResizeObserver(() => this.draw()).observe(this.area);
    const at = (e) => Math.max(0, Math.min(this.w - 1, e.clientX - this.area.getBoundingClientRect().left));
    this.area.addEventListener('pointermove', (e) => { const x = at(e); if (this.drag !== undefined) this.select(this.drag, x); this.hover(x); });
    this.area.addEventListener('pointerleave', () => { if (this.drag === undefined) this.hover(-1); });
    this.area.addEventListener('pointerdown', (e) => { if (e.button || this.edges.length < 2) return; this.drag = at(e); this.area.setPointerCapture(e.pointerId); });
    this.area.addEventListener('pointercancel', () => { this.drag = undefined; this.select(); this.hover(-1); });
    this.area.addEventListener('pointerup', (e) => {
      if (this.drag === undefined) return;
      const a = this.barAt(Math.min(this.drag, at(e))), b = this.barAt(Math.max(this.drag, at(e)));
      this.drag = undefined;
      this.select(); this.hover(-1);
      this.onPick(this.edges[a], this.edges[b + 1]);
    });
  }

  reset(edges) { this.edges = edges; this.sums = edges.slice(1).map(() => [0, 0, 0, 0]); this.todo = null; this.draw(); }
  add(list) { for (const [bar, level, n] of list) this.sums[bar][kindOf[level]] += n; }
  // the time that has not been searched yet
  rest(from, to) { this.todo = to > from ? [from, to] : null; this.draw(); }

  get bars() { return this.edges.length - 1; }
  barAt(x) { return Math.max(0, Math.min(this.bars - 1, Math.floor(x / this.w * this.bars))); }
  // where a time stands; the bars have the same width, also the day of a clock change
  x(ms) {
    let i = this.edges.findIndex((e) => e > ms) - 1;
    if (i < 0) i = ms < this.edges[0] ? 0 : this.bars - 1;
    const share = Math.max(0, Math.min(1, (ms - this.edges[i]) / (this.edges[i + 1] - this.edges[i])));
    return (i + share) / this.bars * this.w;
  }

  draw() {
    const wide = this.area.clientWidth, h = this.area.clientHeight;
    const max = Math.max(1, ...this.sums.map((b) => b.reduce((a, n) => a + n, 0))), tick = nice(max / 2);
    const w = this.w = wide - Math.max(wide > 600 ? 66 : 0, 10 + 6.5 * num(tick * Math.floor(max * 1.02 / tick)).length); // the numbers of the lines stand at the right side
    const s = svg('svg', { width: wide, height: h, 'aria-hidden': 'true' });
    this.plot?.remove();
    this.plot = s;
    this.area.prepend(s);
    const totals = KINDS.map((_, k) => this.sums.reduce((a, b) => a + b[k], 0));
    this.key.replaceChildren(...KINDS.map((k, i) => (totals[i] ? el('span', { class: k.cls }, k.name + ' ', el('b', {}, num(totals[i]))) : '')).filter(Boolean));
    if (this.bars < 1 || w < 40) return;
    const base = h - FOOT, high = base - TOP, step = w / this.bars;
    for (let v = tick; v <= max * 1.02 && v < tick * 4; v += tick) {
      const y = Math.round(base - v / max * high) + .5;
      s.append(svg('line', { x1: 0, x2: w, y1: y, y2: y, class: 'grid' }));
    }
    if (this.todo) {
      const a = this.x(this.todo[0]), b = this.x(this.todo[1]);
      s.append(svg('rect', { x: a, y: 0, width: Math.max(0, b - a), height: base, class: 'todo' }));
    }
    const gap = step >= 5 ? 2 : step >= 3 ? 1 : 0, cols = KINDS.map(() => '');
    this.sums.forEach((b, i) => {
      let y = base;
      const x0 = Math.round(i * step) + gap / 2, x1 = Math.round((i + 1) * step) - gap / 2;
      b.forEach((n, k) => {
        if (!n) return;
        const size = Math.max(k < 2 ? 2 : 1, n / max * high - (y < base && gap ? 1 : 0));
        cols[k] += `M${x0} ${y}V${y - size}H${x1}V${y}Z`;
        y -= size + (gap ? 1 : 0);
      });
    });
    cols.forEach((d, k) => { if (d) s.append(svg('path', { d, class: KINDS[k].cls })); });
    s.append(svg('line', { x1: 0, x2: w, y1: base + .5, y2: base + .5, class: 'axis' }));
    for (let v = tick; v <= max * 1.02 && v < tick * 4; v += tick) {
      const text = svg('text', { x: wide - 2, y: Math.round(base - v / max * high) + 4, class: 'value' });
      text.textContent = num(v);
      s.append(text);
    }
    for (const [ms, label] of this.labels(Math.max(3, Math.floor(w / 85)))) {
      const x = this.x(ms);
      if (x > wide - 44) continue;
      s.append(svg('line', { x1: Math.round(x) + .5, x2: Math.round(x) + .5, y1: base, y2: base + 4, class: 'axis' }));
      const text = svg('text', { x: x + 3, y: h - 4 });
      text.textContent = label;
      s.append(text);
    }
    this.mark = svg('rect', { y: 0, height: base, class: 'pick', visibility: 'hidden' });
    s.append(this.mark);
  }

  // round times below the bars: hours and minutes, and the date where a day begins
  labels(most) {
    const a = this.edges[0], b = this.edges[this.bars], sec = 1000, min = 60 * sec, hour = 60 * min, day = 24 * hour;
    const every = [100, 200, 500, sec, 2 * sec, 5 * sec, 10 * sec, 15 * sec, 30 * sec, min, 2 * min, 5 * min, 10 * min, 15 * min, 30 * min, hour, 2 * hour, 3 * hour, 6 * hour, 12 * hour, day, 2 * day, 7 * day, 14 * day, 30 * day, 90 * day, 365 * day]
      .find((s) => (b - a) / s <= most) || 365 * day;
    const out = [], p0 = parts(a), start = a - ((p0.h * 60 + p0.mi) * 60 + p0.s) * 1000 - p0.ms; // midnight before the first bar
    if (every < day) {
      for (let x = start + Math.ceil((a - start) / every) * every; x < b; x += every) {
        const p = parts(x);
        out.push([x, p.h || p.mi || p.s || p.ms ? p2(p.h) + ':' + p2(p.mi) + (every < min ? ':' + p2(p.s) + (every < sec ? '.' + p.ms / 100 : '') : '') : dayName(p)]);
      }
    } else {
      const days = Math.max(1, Math.round(every / day));
      for (let i = 0, x = start; x < b; i++, x = start + i * day + 2 * hour) { // two hours after midnight, so that a clock change does no harm
        const p = parts(x), at = x - p.h * hour - p.mi * min;
        if (i % days === 0 && at >= a) out.push([at, dayName(p)]);
      }
    }
    return out;
  }

  // what the tip says: about one bar, or about all that are being picked
  hover(x) {
    if (x < 0 || this.bars < 1) { this.tip.hidden = true; if (this.drag === undefined) this.mark?.setAttribute('visibility', 'hidden'); return; }
    let i = this.barAt(x), j = i;
    if (this.drag === undefined) this.select(i * this.w / this.bars, (i + .5) * this.w / this.bars);
    else { const k = this.barAt(this.drag); [i, j] = [Math.min(i, k), Math.max(j, k)]; }
    const from = this.edges[i], to = this.edges[j + 1], sum = KINDS.map((_, k) => this.sums.slice(i, j + 1).reduce((a, b) => a + b[k], 0));
    const same = stamp(from).slice(0, 10) === stamp(to).slice(0, 10), short = (s) => s.replace(/(:\d\d):00\.000$/, '$1').replace(/\.000$/, '');
    this.tip.replaceChildren(el('div', {}, short(stamp(from)) + ' – ' + short(same ? stamp(to).slice(11) : stamp(to))),
      ...KINDS.map((k, n) => (sum[n] ? el('div', { class: k.cls }, k.name + ' ', el('b', {}, num(sum[n]))) : '')).filter(Boolean),
      sum.some(Boolean) ? '' : el('div', {}, this.todo && from < this.todo[1] && to > this.todo[0] ? t('Not searched yet') : t('No records')));
    this.tip.hidden = false;
    const wide = this.tip.offsetWidth, mid = (i + j + 1) / 2 * this.w / this.bars;
    this.tip.style.left = Math.round(Math.max(0, Math.min(this.w - wide, mid - wide / 2))) + 'px';
  }

  select(a, b) {
    if (!this.mark) return;
    if (a === undefined) { this.mark.setAttribute('visibility', 'hidden'); return; }
    const i = this.barAt(Math.min(a, b)), j = this.barAt(Math.max(a, b)), step = this.w / this.bars;
    this.mark.setAttribute('x', Math.round(i * step)); this.mark.setAttribute('width', Math.max(1, Math.round((j + 1) * step) - Math.round(i * step)));
    this.mark.setAttribute('visibility', 'visible');
  }
}

const p2 = (n) => (n < 10 ? '0' : '') + n;
const dayName = (p) => p.d + '\u00a0' + t('Jan Feb Mar Apr May Jun Jul Aug Sep Oct Nov Dec').split(' ')[p.mo - 1];

// 1, 2 or 5 with zeros, not more than x
function nice(x) {
  if (x <= 1) return 1;
  const p = 10 ** Math.floor(Math.log10(x));
  return (x >= 5 * p ? 5 : x >= 2 * p ? 2 : 1) * p;
}
