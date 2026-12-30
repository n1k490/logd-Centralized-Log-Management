// The lines around one record, as they stand in the log.
import { $, el, toast, shortTime } from './util.js';
import { t } from './lang.js';
import { api } from './api.js';
import { Sheet } from './sheet.js';
import { event } from './search.js';
import { showDetail, nearAddress } from './detail.js';
import * as tree from './tree.js';

let sheet, at = null, busy = false, first = true, last = true; // first, last: there may be more on this side

export function initNear() {
  sheet = new Sheet($('n-paper'), $('n-sheet'), Infinity, (e) => showDetail($('n-detail'), e, hideDetail, [[t('Lines around it'), (x) => { location.hash = nearAddress(x, at.all); }]]));
  Object.assign(sheet, { still: true, dated: true, follow: false });
  sheet.onTop = () => load('before');
  sheet.onEnd = () => load('after');
  $('n-back').addEventListener('click', () => (at.came ? history.back() : (location.hash = '#/search')));
  for (const b of $('n-scope').querySelectorAll('input')) b.addEventListener('change', () => { location.replace(nearAddress(at, b.value === 'all')); });
  $('n-raw').addEventListener('change', (e) => sheet.setRaw(e.target.checked));
  $('n-fold').addEventListener('change', (e) => sheet.setFold(e.target.checked));
  document.addEventListener('keydown', (e) => { if (e.key === 'Escape' && !$('page-near').hidden && !$('dialog').open) { if (!$('n-detail').hidden) hideDetail(); else $('n-back').click(); } });
}

export async function openNear(query, came) {
  const p = new URLSearchParams(query);
  const now = at = { host: p.get('host') || '', app: p.get('app') || '', ts: +p.get('ts'), id: +p.get('id'), all: p.get('all') === '1', came: at?.came || came };
  sheet.clear(); hideDetail();
  first = last = true;
  $('n-title').textContent = t('Lines around {0}', shortTime(at.ts));
  $('n-paper').classList.toggle('nosrc', !at.all);
  for (const b of $('n-scope').querySelectorAll('input')) b.checked = (b.value === 'all') === at.all;
  $('n-app').textContent = at.app || t('Unnamed');
  $('n-host').textContent = t('Everything from {0}', tree.hostName(at.host));
  $('n-empty').hidden = true;
  busy = true; foot();
  try {
    let l;
    for (let i = 0; ; i++) { // a record from the live page may still be on its way to the database
      l = (await ask('both', at)).map(event);
      if (now !== at) return;
      if (l.some((x) => x.id === at.id) || i === 4 || Date.now() - recv(at.id) > 10000) break;
      await new Promise((r) => setTimeout(r, 700));
    }
    sheet.add(l);
    const e = l.find((x) => x.id === at.id);
    if (e) { sheet.picked = e; sheet.center(e); }
    $('n-empty').hidden = !!l.length;
    if (!l.length) $('n-empty').replaceChildren(el('b', {}, t('This record is not stored any more')), el('span', {}, t('Its time in the archive is over, or it is not in the database yet.')));
  } catch (x) { if (now === at) toast(x.message); }
  if (now === at) { busy = false; foot(); }
}

const recv = (id) => Math.floor(id / 4096) + 1735689600000; // the id tells when the record arrived

function ask(side, e) {
  const p = new URLSearchParams({ side, host: at.host, ts: e.ts, id: e.id });
  if (!at.all) p.set('app', at.app);
  return api('GET', 'near?' + p);
}

async function load(side) {
  const e = side === 'before' ? sheet.first() : sheet.last(), now = at;
  if (busy || !e || !(side === 'before' ? first : last)) return;
  busy = true; foot();
  try {
    const l = (await ask(side, e)).map(event);
    if (now !== at) return;
    if (side === 'before') { sheet.prepend(l); first = l.length > 0; } else { sheet.add(l); last = l.length > 0; }
  } catch (x) { toast(x.message); }
  busy = false; foot();
}

function foot() {
  $('n-foot').replaceChildren(el('span', {}, busy ? t('Loading more') : !first && !last ? t('This is everything') : !first ? t('Nothing older') : !last ? t('Nothing newer') : ''));
}
export function leaveNear() { sheet.clear(); hideDetail(); at = null; }
function hideDetail() { $('n-detail').hidden = true; if (sheet.picked && at && sheet.picked.id !== at.id) sheet.picked = null; sheet.paint(); }
