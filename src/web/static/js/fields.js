// Records that a device or an agent wrote as fields, with or without a text after them:
//   RT_FLOW_SESSION_DENY [junos@2636.1.1.1.2.39 source-address="10.0.0.1" policy-name="deny-all"]     Juniper
//   [action:"Drop"; src:"10.0.0.1"; dst:"8.8.8.8"]                                                    Check Point
//   [NXLOG@14506 EventID="4625" Channel="Security"] An account failed to log on.                      Windows
import { el } from './util.js';
import { t } from './lang.js';

const KIND = /(?:[^\s[]{1,64} )?(?=\[)/y;
const OPEN = /\[(?:[^\s"=:;\]]+(?=\]| [^\s"=:;\]]+="))?/y;
const PAIR = /[ ;]*([^"=:;[\]]+)[=:]"([^"\\]*(?:\\[^][^"\\]*)*)"/y;
const CLOSE = /[ ;]*\]/y;

// returns {kind, list: [[name, value]], text}, or null for every other record and if a part of it would not be shown
export function fieldsOf(msg) {
  let at = 0;
  const next = (re) => { re.lastIndex = at; const m = re.exec(msg); if (m) at = re.lastIndex; return m; };
  const kind = next(KIND), list = [];
  if (!kind) return null;
  while (next(OPEN)) {
    for (let m; (m = next(PAIR));) list.push([m[1], m[2].replace(/\\(["\\\]])/g, '$1')]);
    if (!next(CLOSE)) return null;
  }
  if (!list.length || at < msg.length && msg[at] !== ' ') return null;
  return { kind: kind[0].trim(), list, text: msg.slice(at + 1) };
}

// the text of a record as people read it, for the panel on the right side
export function textOf(msg) {
  const x = fieldsOf(msg);
  if (!x) return el('pre', {}, msg);
  return [x.text ? el('pre', { class: 'eight' }, x.text) : '', el('h3', {}, t('Fields')),
    el('dl', { class: 'parts' }, x.list.map(([k, v]) => [el('dt', {}, k), el('dd', {}, v)]))];
}
