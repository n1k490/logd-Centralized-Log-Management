// Everything about one record, on the right side of the lines.
import { el, fill, dateTime, copy } from './util.js';
import { t } from './lang.js';
import { LEVELS } from './sheet.js';
import { FAC } from './filter.js';
import { textOf, fieldsOf } from './fields.js';
import * as tree from './tree.js';

// the address of the lines around a record; it also serves as a link to the record itself
export function nearAddress(e, all) {
  const p = new URLSearchParams({ host: e.host, app: e.app, ts: e.ts, id: e.id });
  if (all) p.set('all', '1');
  return '#/near?' + p;
}

// extra: buttons of the page, [text, function]
export function showDetail(box, e, onClose, extra) {
  const rows = [[t('Time'), dateTime(e.ts)], [t('Server'), tree.hostName(e.host) + (tree.names.has(e.host) ? ' (' + e.host + ')' : '')], [t('Application'), e.app || t('Unnamed')], [t('Level'), LEVELS[e.lv]], [t('Facility'), FAC[e.fac] || '']];
  const th = /\(([^)]+)\) $|--- (?:\[[^\]]*\] )?\[([^\]]+)\]/.exec(e.msg.slice(0, e.body));
  const kind = fieldsOf(e.msg)?.kind;
  if (kind) rows.push(['MSGID', kind]);
  if (e.logger.startsWith('EventID ')) rows.push(['EventID', e.logger.slice(8)]);
  else if (e.logger && e.logger !== kind) rows.push([t('Logger'), e.logger]);
  if (th) rows.push([t('Thread'), (th[1] || th[2]).trim()]);
  if (Math.abs(e.recv - e.ts) >= 2000) rows.push([t('Received'), dateTime(e.recv)]);
  fill(box,
    el('header', {}, el('h2', {}, t('Record')), el('button', { type: 'button', class: 'plain', onclick: onClose }, t('Close'))),
    el('dl', {}, rows.map(([k, v]) => [el('dt', {}, k), el('dd', {}, v)])),
    textOf(e.msg),
    el('div', { class: 'btns' },
      e.fault ? el('button', { type: 'button', title: t('How often it came, since when and from which servers'), onclick: () => { location.hash = '#/errors?e=' + e.fault; } }, t('About this error')) : '',
      extra.map(([text, run]) => el('button', { type: 'button', onclick: () => run(e) }, text)),
      el('button', { type: 'button', onclick: () => copy(e.msg) }, t('Copy')),
      el('button', { type: 'button', title: t('A link that opens this record with the lines around it'), onclick: () => copy(location.origin + location.pathname + nearAddress(e)) }, t('Copy link'))));
  box.hidden = false;
  box.scrollTop = 0;
}
