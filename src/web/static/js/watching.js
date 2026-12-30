// Settings of the alerts: what is watched, where messages go, and which errors are ignored.
import { $, el, num, tn, ago, shortTime, toast, confirmBox } from './util.js';
import { t, tr } from './lang.js';
import { api } from './api.js';
import { can, formBox, openSettings, whole } from './settings.js';
import { terms } from './filter.js';
import * as tree from './tree.js';

export const CHANNELS = { mail: t('E-mail'), telegram: 'Telegram', zabbix: 'Zabbix', script: t('Own script') };

// what a script can get, see package notify
const PLACES = { subject: t('The alert in one line'), message: t('The whole text, several lines'), state: t('problem when it begins, ok when it is over'), level: t('high or warning'), number: t('Number of the alert, the same at its beginning and its end'),
  kind: 'errors, silent, disk, system, new, text', server: t('Name of the server'), ip: t('Address of the server'), app: t('Application'), error: t('The most frequent error, or the last record'), time: t('Date and time'), url: t('Link to the alert') };

/* ---------- exceptions ---------- */

const HOURS = [[0, t('For good')], [1, t('For one hour')], [24, t('For one day')], [168, t('For one week')], [720, t('For 30 days')]];
const hoursField = () => el('select', {}, HOURS.map(([h, name]) => el('option', { value: h }, name)));

// g: an error as in the list. done is called when it is ignored.
export function ignoreBox(g, done) {
  const hosts = [...new Set((g.sources || []).map((s) => s.host))];
  const where = el('select', {}, el('option', { value: '' }, t('On all servers')), hosts.map((h) => el('option', { value: h }, t('Only on {0}', tree.hostName(h)))));
  const hours = hoursField(), note = el('input', { type: 'text', maxLength: 300, autocomplete: 'off' });
  formBox(t('Ignore this error'), [el('p', { class: 'quote' }, g.title || g.class),
    el('p', {}, t('It causes no alerts any more and disappears from the list. Its logs are stored as before, and the search finds them.')),
    el('label', {}, t('Where'), where), el('label', {}, t('How long'), hours), el('label', {}, t('Why (not required)'), note)], t('Ignore'), async () => {
    await api('POST', 'exceptions', { kind: g.id, host: where.value, hours: +hours.value, note: note.value.trim() });
    toast(t('The error is ignored now'));
    done();
  });
}
export async function stopIgnoring(no, done) {
  try { await api('DELETE', 'exceptions', { no }); toast(t('The error counts again')); done(); } catch (e) { toast(e.message); }
}

export async function exceptions(body) {
  const list = await api('GET', 'exceptions'), edit = can('editor');
  const what = (x) => (x.kind ? [el('b', {}, t('One error')), el('span', { class: 'mono' }, x.title)] : x.text ? [el('b', {}, x.regex ? t('Errors that match') : t('Errors with the text')), el('span', { class: 'mono' }, x.text)] : [el('b', {}, t('All errors'))]);
  body.append(el('h1', {}, t('Exceptions')),
    el('p', { class: 'lead' }, t('These errors cause no alerts and are not in the list of errors. Their logs are stored as before. To ignore one error, open it on the page Errors.')),
    list.length ? el('table', { class: 'exceptions' }, el('thead', {}, el('tr', {}, el('th', {}, t('What')), el('th', {}, t('Where')), el('th', {}, t('Added')), el('th', {}, t('Until')), el('th', { class: 'n' }, t('Ignored')), el('th', {}))),
      el('tbody', {}, list.map((x) => el('tr', {},
        el('td', { class: 'who-cell' }, what(x), x.note ? el('span', {}, x.note) : ''),
        el('td', {}, [x.app, x.host ? tree.hostName(x.host) : t('all servers')].filter(Boolean).join(', ')),
        el('td', {}, x.by, el('br'), shortTime(x.at).slice(0, 10)),
        el('td', {}, x.until ? shortTime(x.until).slice(0, 16) : t('For good')),
        el('td', { class: 'n' }, x.hits.n ? tn(x.hits.n, '{0} record', '{0} records') : t('Nothing'), x.hits.last ? [el('br'), t('{0} ago', ago(Date.now() - x.hits.last))] : ''),
        el('td', { class: 'n' }, edit ? el('button', { type: 'button', class: 'plain', onclick: () => stopIgnoring(x.no, () => openSettings('exceptions')) }, t('Delete')) : ''))))) : el('p', {}, t('There are no exceptions.')),
    edit ? el('div', { class: 'after-table' }, el('button', { type: 'button', class: 'primary', onclick: () => exceptionBox() }, t('Add exception'))) : '');
}

function sourceFields() {
  const known = [...tree.sources.values()];
  const host = el('select', {}, el('option', { value: '' }, t('All servers')), [...new Set(known.map((s) => s.host))].sort().map((h) => el('option', { value: h }, tree.hostName(h) + (tree.names.has(h) ? ' (' + h + ')' : ''))));
  const app = el('input', { type: 'text', placeholder: t('All applications'), spellcheck: false, autocomplete: 'off', list: 'apps-list' });
  return [host, app, el('datalist', { id: 'apps-list' }, [...new Set(known.map((s) => s.app))].filter(Boolean).sort().map((a) => el('option', { value: a })))];
}

function exceptionBox() {
  const text = el('input', { type: 'text', spellcheck: false, autocomplete: 'off' }), regex = el('input', { type: 'checkbox' });
  const [host, app, list] = sourceFields(), hours = hoursField(), note = el('input', { type: 'text', maxLength: 300, autocomplete: 'off' });
  formBox(t('Add exception'), [el('p', {}, t('Errors that arrive from now on are ignored if everything here fits. Without a text it is every error of the server or application.')),
    el('label', {}, t('Text, written as in the search'), text), el('label', { class: 'check' }, regex, el('span', {}, t('Regex'))),
    el('label', {}, t('Server'), host), el('label', {}, t('Application'), app), list, el('label', {}, t('How long'), hours), el('label', {}, t('Why (not required)'), note)], t('Add'), async () => {
    await api('POST', 'exceptions', { text: text.value.trim(), regex: regex.checked, host: host.value, app: app.value.trim(), hours: +hours.value, note: note.value.trim() });
    openSettings('exceptions');
  });
}

/* ---------- what is watched ---------- */

// Without a channel the alerts are only on the page.
export const nowhere = () => el('div', { class: 'notice' }, el('span', {}, t('Nobody gets a message yet, alerts are only shown here in the browser.')),
  can('admin') ? el('a', { href: '#/settings/channels' }, t('Switch on e-mail, Telegram or Zabbix')) : t('An administrator can switch on e-mail, Telegram or Zabbix.'));

export async function alerts(body) {
  const { settings: s, sent } = await api('GET', 'watch'), edit = can('editor');
  const start = JSON.stringify(s), buttons = el('div', { class: 'after-table stay' });
  const changed = () => {
    const bad = body.querySelector('[aria-invalid=true]');
    buttons.replaceChildren(...(!edit || JSON.stringify(s) === start && !bad ? [] : [el('button', { type: 'button', onclick: () => openSettings('alerts') }, t('Discard changes')), el('button', { type: 'button', class: 'primary', disabled: !!bad, onclick: save }, t('Save'))]));
  };
  const save = async () => { try { await api('PUT', 'watch', s); toast(t('Saved')); openSettings('alerts'); } catch (e) { toast(e.message); } };
  const box = (o, k, label) => el('input', { type: 'checkbox', checked: o[k], disabled: !edit, 'aria-label': label, onchange: (e) => { o[k] = e.target.checked; changed(); } });
  const field = (o, k, max, min) => el('input', { type: 'number', min, max, value: o[k], disabled: !edit, oninput: (e) => { const x = whole(e.target, max, min); if (x !== null) o[k] = x; changed(); } });
  // a sentence with fields in the places {0}, {1}
  const sentence = (text, ...fields) => text.split(/(\{\d\})/).map((x, i, all) => {
    const m = /^\{(\d)\}$/.exec(x);
    if (m && /^\S/.test(all[i + 1])) fields[+m[1]].className = 'tight'; // a comma or an ending comes right after it
    return m ? fields[+m[1]] : x;
  });
  const line = (sw, title, ...more) => el('div', { class: 'watch' }, sw, el('div', {}, el('b', {}, title), more.map((m) => el('div', {}, m))));
  const texts = () => el('table', { class: 'own' }, el('tbody', {}, s.texts.map((r) => el('tr', { class: r.off ? 'off' : '' },
    el('td', {}, el('input', { type: 'checkbox', checked: !r.off, disabled: !edit, 'aria-label': r.name, onchange: (e) => { r.off = !e.target.checked; changed(); } })),
    el('td', { class: 'who-cell' }, el('b', {}, r.name), el('span', {}, el('a', { href: '#/search?' + r.query + '&last=86400000' }, filterText(r.query)))),
    el('td', {}, countText(r)),
    el('td', { class: 'n' }, edit ? [el('button', { type: 'button', class: 'plain', onclick: () => ruleBox(r) }, t('Change')), el('button', { type: 'button', class: 'plain', onclick: () => { s.texts = s.texts.filter((x) => x !== r); own.replaceChildren(texts()); changed(); } }, t('Delete'))] : '')))));
  const own = el('div', {}, texts());
  const skipped = el('div', { class: 'chips' });
  const skips = () => skipped.replaceChildren(...(s.silent.skip || []).map((k) => el('span', { class: 'chip' }, el('span', {}, k.App + ', ' + tree.hostName(k.Host)), edit ? el('button', { type: 'button', class: 'plain', 'aria-label': t('Watch it again'), title: t('Watch it again'), onclick: () => { s.silent.skip = s.silent.skip.filter((x) => x !== k); skips(); changed(); } }, '×') : '')));
  skips();
  body.append(el('h1', {}, t('Alerts')),
    el('p', { class: 'lead' }, t('logd learns from the last seven days what is usual for every server and application. It tells you when something is different.')),
    sent ? '' : nowhere(),
    line(box(s.errors, 'on', t('Errors increase sharply')), t('Errors increase sharply'), sentence(t('At least {0} in 5 minutes, and {1} times more than usual at this application'), field(s.errors, 'min', 1000000, 1), field(s.errors, 'times', 1000, 1))),
    line(box(s.silent, 'on', t('A server goes silent')), t('A server goes silent'), sentence(t('For at least {0} minutes, and three times longer than it usually is. A server that rarely sends logs is not watched.'), field(s.silent, 'minutes', 10080, 2)),
      el('label', { class: 'check' }, box(s.silent, 'apps'), el('span', {}, t('Also when only one application stops'))), (s.silent.skip || []).length ? [t('Not watched:'), skipped] : ''),
    line(box(s.disk, 'on', t('A disk is filling up')), t('A disk is filling up'), sentence(t('Less than {0}% of a disk with logs is free'), field(s.disk, 'free', 90, 1))),
    line(box(s.system, 'on', t('logd has a problem')), t('logd has a problem'), t('The database is off, the queue is filling up, or logs are lost')),
    line(box(s.new, 'on', t('An error comes for the first time')), t('An error comes for the first time'), t('Good after an update, but it can be many')),
    el('h2', {}, t('Own alerts')), s.texts.length ? own : '', el('p', { class: 'lead' }, t('To add one, search for the records on the page Search and press Alert there.')),
    buttons);
}

// what a filter looks for, in words
function filterText(query) {
  const p = new URLSearchParams(query), out = [];
  if (p.get('q')) out.push(p.get('q'));
  if (p.get('x')) out.push(t('not {0}', p.get('x')));
  if (p.get('lv')) out.push([...p.get('lv')].map((i) => ['TRACE', 'DEBUG', 'INFO', 'WARN', 'ERROR', 'FATAL'][i]).join(', '));
  if (p.get('g')) out.push(t('one kind of error'));
  const src = p.getAll('src');
  if (src.length) out.push(tree.describe(src));
  return out.join('; ') || t('Every record');
}
const countText = (r) => (r.minutes === 1 ? t('At least {0} in one minute', num(r.count)) : t('At least {0} in {1} minutes', num(r.count), r.minutes));

// adds an own alert or changes one
export function ruleBox(r) {
  const name = el('input', { type: 'text', required: true, maxLength: 80, value: r.name });
  const count = el('input', { type: 'number', min: 1, max: 1000000, value: r.count, required: true }), minutes = el('input', { type: 'number', min: 1, max: 60, value: r.minutes, required: true });
  formBox(r.no ? t('Change alert') : t('Alert when such records arrive'), [el('p', { class: 'quote' }, filterText(r.query)),
    el('label', {}, t('Name'), name), el('label', {}, t('Records, at least'), count), el('label', {}, t('In so many minutes'), minutes)], t('Save'), async () => {
    const s = (await api('GET', 'watch')).settings;
    const x = { no: r.no || 0, name: name.value.trim(), query: r.query, count: +count.value, minutes: +minutes.value, off: !!r.off };
    s.texts = r.no ? s.texts.map((y) => (y.no === r.no ? x : y)) : [...s.texts, x];
    await api('PUT', 'watch', s);
    toast(t('Saved'));
    if (!$('page-settings').hidden) openSettings('alerts');
  });
}

/* ---------- where messages go ---------- */

export async function channels(body) {
  const { settings: s, status, has_pass: pass, has_token: token, scripts, scripts_dir: dir } = await api('GET', 'notify');
  s.base ||= location.origin;
  let start = JSON.stringify(s);
  const buttons = el('div', { class: 'after-table stay' });
  const changed = () => buttons.replaceChildren(...(JSON.stringify(s) === start ? [] : [el('button', { type: 'button', onclick: () => openSettings('channels') }, t('Discard changes')), el('button', { type: 'button', class: 'primary', onclick: save }, t('Save'))]));
  const save = async () => { try { await api('PUT', 'notify', s); toast(t('Saved')); openSettings('channels'); } catch (e) { toast(e.message); } };
  const text = (o, k, more = {}) => el('input', { type: 'text', value: o[k] || '', spellcheck: false, autocomplete: 'off', autocapitalize: 'none', oninput: (e) => { o[k] = e.target.value.trim(); changed(); }, ...more });
  const list = (o, k, more = {}) => el('input', { type: 'text', value: (o[k] || []).join(', '), spellcheck: false, autocomplete: 'off', oninput: (e) => { o[k] = e.target.value.split(/[\s,;]+/).filter(Boolean); changed(); }, ...more });
  const secret = (o, k, has) => el('input', { type: 'password', autocomplete: 'new-password', placeholder: has ? t('Saved, not shown') : '', oninput: (e) => { o[k] = e.target.value; changed(); } });
  const choice = (o, k, options) => { const e = el('select', { onchange: () => { o[k] = e.value; changed(); } }, Object.entries(options).map(([v, n]) => el('option', { value: v }, n))); e.value = o[k]; return e; };
  const row = (label, field, hint) => el('label', {}, el('span', {}, label), field, hint ? el('small', {}, hint) : '');
  const channel = (name, note, ...fields) => {
    const c = status[name], since = shortTime(c.bad).slice(0, 16), why = c.error && tr(c.error);
    const state = el('p', { class: c.error ? 'error' : 'state' }, c.error ? (c.some ? t('Not everybody gets the messages since {0}: {1}', since, why) : t('Nothing could be sent since {0}: {1}', since, why)) + (c.waiting ? ' ' + tn(c.waiting, '{0} message waits.', '{0} messages wait.') : '') : c.ok ? t('The last message was sent {0} ago', ago(Date.now() - c.ok)) : '');
    const wrote = el('pre', { class: 'quote', hidden: true });
    const box = el('div', { class: 'fields', hidden: !s[name].on }, note ? el('p', {}, note) : '', fields, state, wrote, el('div', { class: 'btns' }, el('button', { type: 'button', onclick: async (e) => {
      const b = e.target;
      b.disabled = wrote.hidden = true; state.className = 'state'; state.textContent = name === 'script' ? t('Running') : t('Sending');
      try {
        const x = await api('POST', 'notify/test', { channel: name, settings: s });
        state.textContent = name === 'zabbix' ? t('Zabbix has taken the test value') : name === 'script' ? (x.output ? t('The script has run without an error. It wrote:') : t('The script has run without an error')) : t('The test message was sent');
        wrote.textContent = x.output; wrote.hidden = !x.output;
      } catch (x) { state.className = 'error'; state.textContent = x.message; }
      b.disabled = false;
    } }, name === 'script' ? t('Run a test') : t('Send a test'))));
    return el('section', { class: 'channel' }, el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: s[name].on, onchange: (e) => { s[name].on = e.target.checked; box.hidden = !s[name].on; changed(); } }), el('b', {}, CHANNELS[name])), box);
  };

  const m = s.mail, port = el('input', { type: 'number', min: 1, max: 65535, value: m.port, oninput: (e) => { m.port = +e.target.value; changed(); } });
  const security = el('select', { onchange: () => { m.security = security.value; if ([25, 465, 587].includes(m.port)) port.value = m.port = { tls: 465, starttls: 587, none: 25 }[m.security]; changed(); } }, Object.entries({ starttls: 'STARTTLS', tls: 'TLS', none: t('None') }).map(([v, n]) => el('option', { value: v }, n)));
  security.value = m.security;
  const chats = list(s.telegram, 'chats', { placeholder: '-1001234567890' }), found = el('div', { class: 'chips' });
  const find = el('button', { type: 'button', onclick: async () => {
    find.disabled = true; found.replaceChildren(t('Searching'));
    try {
      const l = await api('POST', 'notify/chats', s.telegram);
      found.replaceChildren(...(l.length ? l.map((c) => el('button', { type: 'button', onclick: () => { if (!s.telegram.chats.includes(c.id)) s.telegram.chats.push(c.id); chats.value = s.telegram.chats.join(', '); changed(); } }, c.name + ' (' + c.id + ')')) : [t('Nobody has written to the bot yet. Write it a message, or add it to a group and write there.')]));
    } catch (e) { found.replaceChildren(el('span', { class: 'error' }, e.message)); }
    find.disabled = false;
  } }, t('Find chats'));

  // the scripts that the administrator of the server has put into the directory
  const script = el('select', { onchange: () => { s.script.file = script.value; changed(); } }), broken = el('div', { class: 'under' });
  const files = (list) => {
    const good = list.filter((x) => !x.problem), bad = list.filter((x) => x.problem);
    script.replaceChildren(el('option', { value: '' }, good.length ? t('Choose') : t('There is no script yet')), ...good.map((x) => el('option', { value: x.name }, x.name)));
    if (s.script.file && !good.some((x) => x.name === s.script.file)) script.append(el('option', { value: s.script.file }, t('{0} (missing)', s.script.file)));
    script.value = s.script.file;
    broken.replaceChildren(...bad.map((x) => el('p', { class: 'error' }, x.name + ': ' + tr(x.problem))));
    broken.hidden = !bad.length;
  };
  files(scripts || []);
  const args = el('textarea', { rows: 4, value: (s.script.args || []).join('\n'), spellcheck: false, autocomplete: 'off', autocapitalize: 'none', oninput: () => { s.script.args = args.value ? args.value.split('\n').map((x) => x.replace(/\r$/, '')) : []; changed(); } });
  const put = (text) => { args.setRangeText(text, args.selectionStart, args.selectionEnd, 'end'); args.dispatchEvent(new Event('input')); args.focus(); };
  const places = el('div', { class: 'chips' }, Object.entries(PLACES).map(([k, what]) => el('button', { type: 'button', class: 'place', title: what, onclick: () => put('{' + k + '}') }, '{' + k + '}')));

  body.append(el('h1', {}, t('Notifications')),
    el('p', { class: 'lead' }, t('Alerts go to every place that is switched on. If one cannot be reached, the messages wait up to 24 hours.')),
    channel('mail', '', row(t('Mail server'), text(m, 'host', { placeholder: 'mail.example.ge' })), row(t('Encryption'), security), row(t('Port'), port),
      row(t('User name'), text(m, 'user'), t('Empty if the server needs none')), row(t('Password'), secret(m, 'pass', pass)), row(t('Sender'), text(m, 'from', { placeholder: 'logd@example.ge' })),
      row(t('Recipients'), list(m, 'to', { placeholder: 'admin@example.ge, noc@example.ge' })),
      el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: m.trust, onchange: (e) => { m.trust = e.target.checked; changed(); } }), el('span', {}, t('Accept any certificate, for a server with its own')))),
    channel('telegram', t('Create a bot with @BotFather and copy its token here. Then write the bot a message, or add it to a group, and press Find chats.'),
      row(t('Token of the bot'), secret(s.telegram, 'token', token)), row(t('Chats'), chats), el('div', { class: 'under' }, find, found),
      row(t('Proxy'), text(s.telegram, 'proxy', { placeholder: 'http://10.0.0.1:3128' }), t('Only if this server cannot reach the internet itself'))),
    channel('zabbix', t('Import the template zabbix/logd_template.yaml from the package, create a host with the name below and link the template to it.'),
      row(t('Zabbix server or proxy'), text(s.zabbix, 'server', { placeholder: '10.0.0.7:10051' })), row(t('Host in Zabbix'), text(s.zabbix, 'host'))),
    channel('script', t('logd runs your own program for every alert: once when it begins and once when it is over. Put it on this server into {0} and allow it to run.', dir),
      el('label', {}, el('span', {}, t('Script')), el('div', { class: 'with' }, script, el('button', { type: 'button', onclick: async () => { try { files((await api('GET', 'notify')).scripts || []); } catch (e) { toast(e.message); } } }, t('Look again')))), broken,
      row(t('Parameters'), args, t('One in every line. A click puts a value in:')), el('div', { class: 'under' }, places),
      el('p', { class: 'under' }, t('The program also gets all values as variables, like LOGD_MESSAGE, and as JSON on its standard input. If it does not end with the code 0, it runs again later.'))),
    el('section', { class: 'channel' }, el('b', {}, t('For all messages')), el('div', { class: 'fields' },
      row(t('Language'), choice(s, 'lang', { en: 'English', ka: 'Georgian' })), row(t('Address of this page'), text(s, 'base'), t('For the links in the messages')))),
    buttons);
}
