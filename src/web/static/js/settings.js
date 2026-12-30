// Settings: how long logs are kept, servers and their groups, users, state of the system.
import { $, el, num, tn, bytes, ago, day, toast, confirmBox } from './util.js';
import { t, tr } from './lang.js';
import { api } from './api.js';
import { alerts, channels, exceptions, CHANNELS } from './watching.js';
import { domain } from './domain.js';
import * as tree from './tree.js';

export const ROLES = { admin: t('Administrator'), editor: t('Editor'), viewer: t('Viewer') };
let me = null, timer = 0;
export function setMe(m) { me = m; }
export const can = (role) => me && (me.role === 'admin' || me.role === role);

export function openSettings(name) {
  clearInterval(timer);
  const pages = { retention, hosts, alerts, channels, exceptions, users, domain, status };
  if (!pages[name]) name = 'retention';
  for (const a of $('sub').querySelectorAll('a')) {
    if (['users', 'domain', 'channels'].includes(a.dataset.sub)) a.hidden = !can('admin');
    a.dataset.sub === name ? a.setAttribute('aria-current', 'page') : a.removeAttribute('aria-current');
  }
  $('sub').querySelector('[aria-current]')?.scrollIntoView({ block: 'nearest', inline: 'nearest' });
  const body = $('settings-body');
  body.replaceChildren();
  pages[name](body).catch((e) => body.replaceChildren(el('p', { class: 'error' }, e.message)));
}
export function closeSettings() { clearInterval(timer); }

/* ---------- how long logs are kept ---------- */

const hours = (p) => (p.unit === 'h' ? p.hot : p.hot * 24);
const total = (p) => hours(p) + (p.archive || 0) * 24;
const days = (n) => tn(n, '{0} day', '{0} days');
const span = (h) => (h % 24 || h < 48 ? tn(h, '{0} hour', '{0} hours') : days(h / 24));

async function retention(body) {
  const d = await api('GET', 'retention');
  const start = () => d.rules.map((r) => ({ ...r }));
  let rules = start();
  let asked = 0;
  const edit = can('editor');
  const table = el('table', { class: 'rules' }), note = el('div'), buttons = el('div', { class: 'after-table' });
  body.append(el('h1', {}, t('Retention')),
    el('p', { class: 'lead' }, t('Logs are kept in fast search first, then in the archive, and then they are deleted for good. An exception replaces the default for the server and application you choose.')),
    table, note, buttons);
  if (d.db) body.append(...disks(d.disks));
  else body.append(el('div', { class: 'notice red' }, t('The database is off, so the space on disk is not shown and retention cannot be changed now.')));

  const same = () => JSON.stringify(rules.map(plain)) === JSON.stringify(d.rules.map(plain));

  // after every change: bars, buttons and what the change would delete
  const changed = async () => {
    for (const r of rules) r.paint();
    const old = same();
    buttons.replaceChildren(...(!edit ? [] : [el('button', { type: 'button', onclick: addRule }, t('Add exception')),
      ...(old ? [] : [el('button', { type: 'button', onclick: () => { rules = start(); rows(); } }, t('Discard changes')), el('button', { type: 'button', class: 'primary', onclick: save }, t('Save'))])]));
    const no = ++asked;
    if (old) { note.replaceChildren(); return; }
    try {
      const p = await api('POST', 'retention/preview', { rules: rules.map(plain) });
      if (no !== asked) return;
      note.replaceChildren(
        p.delete_rows ? el('div', { class: 'notice red' }, el('b', {}, t('Saving will delete {0} for good', bytes(p.delete_bytes))), el('span', {}, t('{0} received before {1}.', records(p.delete_rows), day(p.delete_to)))) : '',
        p.archive_bytes ? el('div', { class: 'notice ok' }, t('{0} will move to the archive right away.', bytes(p.archive_bytes))) : '');
    } catch (e) { if (no === asked) note.replaceChildren(el('div', { class: 'notice red' }, e.message)); }
  };

  const rows = () => {
    table.replaceChildren(
      el('thead', {}, el('tr', {}, el('th', {}, t('Logs')), el('th', {}, t('Fast search')), el('th', {}, t('Archive')), el('th', {}, t('Lifetime')), el('th', { class: 'n' }, t('On disk now')), el('th', {}))),
      el('tbody', {}, rules.map(row)));
    changed();
  };

  const row = (r) => {
    const limit = r.unit === 'h' ? 87600 : 3650;
    const unit = el('select', { disabled: !edit, 'aria-label': t('Unit'), onchange: (e) => { r.unit = e.target.value; rows(); } }, el('option', { value: 'h' }, t('hours')), el('option', { value: 'd' }, t('days')));
    unit.value = r.unit;
    const bar = el('div', { class: 'life-bar', 'aria-hidden': 'true' }), text = el('div', { class: 'life-text' });
    r.paint = () => {
      const max = Math.max(...rules.map(total), 24);
      const hot = el('i', { class: 'hot' }), arc = el('i', { class: 'arc' });
      hot.style.width = (100 * hours(r)) / max + '%';
      arc.style.width = (2400 * r.archive) / max + '%';
      bar.replaceChildren(hot, r.archive ? arc : '');
      text.textContent = lifeText(r);
    };
    return el('tr', {},
      el('td', { class: 'who-cell' }, el('b', {}, r.id === 1 ? t('All logs') : r.app || t('All applications')), el('span', {}, r.id === 1 ? t('Default') : r.host ? tree.hostName(r.host) : t('All servers'))),
      el('td', {}, el('div', { class: 'span' }, el('input', { type: 'number', min: 1, max: limit, value: r.hot, disabled: !edit, 'aria-label': t('Time in fast search'), oninput: (e) => { const v = whole(e.target, limit); if (v) { r.hot = v; changed(); } } }), unit)),
      el('td', {}, el('div', { class: 'span' },
        el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: !!r.archive, disabled: !edit, 'aria-label': t('Archive'), onchange: (e) => { if (e.target.checked) r.archive = r.was || 90; else { r.was = r.archive; r.archive = 0; } rows(); } }), el('span', {}, r.archive ? '' : t('Not kept'))),
        r.archive ? [el('input', { type: 'number', min: 1, max: 3650, value: r.archive, disabled: !edit, 'aria-label': t('Days in the archive'), oninput: (e) => { const v = whole(e.target, 3650); if (v) { r.archive = v; changed(); } } }), t('days')] : null)),
      el('td', { class: 'life' }, bar, text),
      el('td', { class: 'n' }, d.db ? bytes((r.hot_bytes || 0) + (r.archive_bytes || 0)) : ''),
      el('td', { class: 'n' }, edit && r.id !== 1 ? el('button', { type: 'button', class: 'plain', onclick: () => { rules = rules.filter((x) => x !== r); rows(); } }, t('Delete')) : ''));
  };

  const save = async () => {
    if (table.querySelector('[aria-invalid=true]')) { toast(t('A time must be a whole number, 1 or more')); return; }
    try {
      const p = await api('POST', 'retention/preview', { rules: rules.map(plain) });
      if (p.delete_rows && !(await confirmBox(t('Delete logs for good?'), t('This deletes {0}: {1} received before {2}. It cannot be undone.', bytes(p.delete_bytes), records(p.delete_rows), day(p.delete_to)), t('Delete and save'), true))) return;
      await api('PUT', 'retention', { rules: rules.map(plain) });
      toast(t('Retention is saved'));
      openSettings('retention');
    } catch (e) { toast(e.message); }
  };

  const addRule = () => {
    const known = [...tree.sources.values()];
    const host = el('select', {}, el('option', { value: '' }, t('All servers')), [...new Set(known.map((s) => s.host))].sort().map((h) => el('option', { value: h }, tree.hostName(h) + (tree.names.has(h) ? ' (' + h + ')' : ''))));
    const app = el('input', { type: 'text', placeholder: t('All applications'), spellcheck: false, autocomplete: 'off', list: 'apps-list' });
    formBox(t('Add exception'), [el('label', {}, t('Server'), host), el('label', {}, t('Application'), app),
      el('datalist', { id: 'apps-list' }, [...new Set(known.map((s) => s.app))].filter(Boolean).sort().map((a) => el('option', { value: a }))),
      el('p', {}, t('The new times count for logs that arrive from now on. Logs that are already stored keep their old times.'))], t('Add'), async () => {
      const h = host.value, a = app.value.trim();
      if (!h && !a) throw new Error(t('Choose a server or an application. The default already covers everything.'));
      if (rules.some((r) => r.id !== 1 && r.host === h && r.app === a)) throw new Error(t('This exception already exists.'));
      rules.push({ id: 0, host: h, app: a, hot: 24, unit: 'h', archive: 0 });
      rows();
    });
  };
  rows();
}
const plain = (r) => ({ id: r.id, host: r.host || '', app: r.app || '', hot: r.hot, unit: r.unit, archive: r.archive || 0 });
const lifeText = (r) => (r.archive ? t('{0}, archive {1}, then deleted', span(hours(r)), days(r.archive)) : t('{0}, then deleted', span(hours(r))));
export const records = (n) => tn(n, '{0} record', '{0} records');
// a whole number from 1 to max, or null
export function whole(input, max, min = 1) {
  const v = Number(input.value), ok = input.value !== '' && Number.isInteger(v) && v >= min && v <= max;
  input.setAttribute('aria-invalid', String(!ok));
  return ok ? v : null;
}

function disks(list) {
  const part = (cls, n, d) => { const i = el('i', { class: cls }); i.style.width = (100 * n) / d.total + '%'; return n > 0 ? i : ''; };
  return (list || []).flatMap((d) => {
    const other = Math.max(0, d.total - d.free - d.hot - d.archive);
    return [el('h2', {}, list.length === 1 ? t('Disk') : d.name === 'default' ? t('Fast disk') : t('Archive disk')),
      el('div', { class: 'disk' }, el('div', { class: 'disk-bar' }, part('hot', d.hot, d), part('arc', d.archive, d), part('oth', other, d)),
        el('div', { class: 'disk-key' }, d.hot ? el('span', { class: 'k-hot' }, t('Fast {0}', bytes(d.hot))) : '', d.archive ? el('span', { class: 'k-arc' }, t('Archive {0}', bytes(d.archive))) : '', el('span', { class: 'k-oth' }, t('Other {0}', bytes(other))), el('b', {}, t('{0} free of {1}', bytes(d.free), bytes(d.total)))))];
  });
}

/* ---------- servers: names and groups ---------- */

const WAITS = [5, 15, 30, 60, 180, 720, 1440]; // minutes
const span60 = (n) => (n < 120 && n !== 60 ? tn(n, '{0} minute', '{0} minutes') : n % 1440 || n < 2880 ? tn(Math.round(n / 60), '{0} hour', '{0} hours') : days(n / 1440));

async function hosts(body) {
  const d = await api('GET', 'hosts'), edit = can('editor'), rows = [];
  const every = () => [...d.groups, { no: 0, name: t('Other') }], size = (no) => d.hosts.filter((h) => h.group === no).length;
  const choose = (list) => list.map((g) => el('option', { value: g.no }, g.name));
  const find = el('input', { type: 'search', placeholder: t('Server or application'), 'aria-label': t('Find a server or application'), spellcheck: false, autocomplete: 'off', oninput: () => filter() });
  const only = el('select', { 'aria-label': t('Group'), onchange: () => filter() });
  const to = el('select', { 'aria-label': t('Move to group'), onchange: async () => {
    const list = rows.filter((r) => r.box.checked), no = +to.value;
    if (await move(list.map((r) => r.h), no)) { for (const r of list) r.box.checked = false; paint(); }
    to.value = '';
  } });
  const all = el('input', { type: 'checkbox', 'aria-label': t('Select all'), onchange: () => { for (const r of rows) r.box.checked = all.checked && !r.tr.hidden; ticked(); } });
  const change = el('button', { type: 'button', onclick: () => groupsBox(d, size, () => { tree.setNames(d); paint(); }) }, t('Edit groups'));
  const picked = el('b'), moving = el('div', { class: 'moving' }, picked, to), nothing = el('p', { hidden: true }, t('No such server or application.'));

  const move = async (list, no) => {
    const g = every().find((x) => x.no === no);
    try {
      await api('POST', 'groups/move', { ips: list.map((h) => h.ip), group: no });
      for (const h of list) h.group = no;
      tree.setNames(d);
      toast(list.length === 1 ? t('{0} is in the group {1} now', tree.hostName(list[0].ip), g.name) : t('{0} servers are in the group {1} now', num(list.length), g.name));
      return true;
    } catch (e) { toast(e.message); return false; }
  };
  const ticked = () => {
    const n = rows.filter((r) => r.box.checked).length, seen = rows.filter((r) => !r.tr.hidden).length;
    moving.hidden = !n; change.hidden = !!n;
    picked.textContent = tn(n, '{0} server selected', '{0} servers selected');
    all.checked = n > 0 && n >= seen; all.indeterminate = n > 0 && n < seen;
  };
  const filter = () => {
    const text = find.value.trim().toLowerCase();
    for (const r of rows) {
      r.tr.hidden = !((only.value === '' || r.h.group === +only.value) && [r.h.ip, r.h.name, r.h.hostname, ...r.h.apps].some((s) => s.toLowerCase().includes(text)));
      if (r.tr.hidden) r.box.checked = false; // nobody should move what is not on the screen
    }
    nothing.hidden = rows.some((r) => !r.tr.hidden);
    ticked();
  };
  // after a change of the groups or of who is in them
  const paint = () => {
    const was = only.value;
    only.replaceChildren(el('option', { value: '' }, t('All groups')), ...every().map((g) => el('option', { value: g.no }, g.name + ' (' + num(size(g.no)) + ')')));
    only.value = [...only.options].some((o) => o.value === was) ? was : '';
    to.replaceChildren(el('option', { value: '' }, t('Move to group') + '…'), ...choose(every()));
    for (const r of rows) { r.group.replaceChildren(...choose(every())); r.group.value = r.h.group; }
    filter();
  };

  for (const h of d.hosts) {
    const name = el('input', { type: 'text', value: h.name || '', placeholder: h.hostname || h.ip, maxLength: 60, disabled: !edit, 'aria-label': h.ip + ', ' + t('Name') });
    const app = el('input', { type: 'text', value: h.app || '', placeholder: t('Not set'), maxLength: 60, spellcheck: false, disabled: !edit, 'aria-label': h.ip + ', ' + t('Application') });
    const silent = el('select', { disabled: !edit, 'aria-label': h.ip + ', ' + t('Alert when silent') },
      el('option', { value: '' }, t('Auto: {0}', h.patience > 0 ? span60(h.patience) : h.patience ? t('not yet') : t('never'))),
      el('option', { value: 'off' }, t('Never')), WAITS.map((n) => el('option', { value: n }, span60(n))));
    if (h.silent && h.silent !== 'off' && !WAITS.includes(+h.silent)) silent.append(el('option', { value: h.silent }, span60(+h.silent)));
    silent.value = h.silent || '';
    const save = async () => {
      try { await api('PUT', 'hosts', { ip: h.ip, name: name.value.trim(), app: app.value.trim(), silent: silent.value }); h.name = name.value.trim(); tree.setNames(d); toast(t('Saved')); } catch (e) { toast(e.message); }
    };
    for (const x of [name, app, silent]) x.addEventListener('change', save);
    const group = el('select', { disabled: !edit, 'aria-label': h.ip + ', ' + t('Group'), onchange: async () => { await move([h], +group.value); paint(); } });
    const box = el('input', { type: 'checkbox', 'aria-label': h.ip, onchange: ticked }), sends = h.apps.map((a) => a || t('Unnamed')).join(', ');
    const tr = el('tr', {}, edit ? el('td', {}, box) : '', el('td', { class: 'who-cell' }, el('b', {}, h.ip), el('span', { title: sends }, sends)),
      el('td', {}, group), el('td', {}, name), el('td', {}, app), el('td', {}, silent), el('td', {}, h.last ? t('{0} ago', ago(Date.now() - h.last)) : ''));
    rows.push({ h, tr, box, group });
  }
  body.append(el('h1', {}, t('Servers')),
    el('p', { class: 'lead' }, t('Groups bring order into the list on the left side. A server that is in none is under Other. The name is shown instead of the IP address. Set the application for a switch, a firewall or another device that sends no program name. An alert comes when a server is silent for much longer than it usually is.')),
    el('div', { class: 'tools' }, d.hosts.length ? [find, only] : '', edit ? [moving, change] : ''),
    d.hosts.length ? el('table', { class: 'names' }, el('thead', {}, el('tr', {}, edit ? el('th', {}, all) : '', el('th', {}, t('Server')), el('th', {}, t('Group')), el('th', {}, t('Name')), el('th', {}, t('Application, if it sends none')), el('th', {}, t('Alert when silent')), el('th', {}, t('Last log')))),
      el('tbody', {}, rows.map((r) => r.tr))) : el('p', {}, t('No server has sent logs yet.')), nothing);
  paint();
}

// names, order, new groups and those that are not needed any more; all of it is saved at once
function groupsBox(d, size, done) {
  let list = d.groups.map((g) => ({ ...g }));
  const ul = el('ul', { class: 'group-list' });
  const draw = () => ul.replaceChildren(...list.map((g, i) => {
    const swap = (k) => () => { [list[i], list[k]] = [list[k], list[i]]; draw(); };
    return el('li', {}, el('input', { type: 'text', value: g.name, required: true, maxLength: 40, spellcheck: false, autocomplete: 'off', 'aria-label': t('Name'), oninput: (e) => { g.name = e.target.value; } }),
      el('span', { class: 'n' }, g.no ? tn(size(g.no), '{0} server', '{0} servers') : ''),
      el('button', { type: 'button', class: 'plain', disabled: !i, 'aria-label': t('Move up'), title: t('Move up'), onclick: swap(i - 1) }, '↑'),
      el('button', { type: 'button', class: 'plain', disabled: i === list.length - 1, 'aria-label': t('Move down'), title: t('Move down'), onclick: swap(i + 1) }, '↓'),
      el('button', { type: 'button', class: 'plain', onclick: () => { list = list.filter((x) => x !== g); draw(); } }, t('Delete')));
  }), el('li', {}, el('b', {}, t('Other')), el('span', { class: 'n' }, tn(size(0), '{0} server', '{0} servers'))));
  draw();
  formBox(t('Groups'), [ul, el('button', { type: 'button', class: 'add', onclick: () => { list.push({ no: 0, name: '' }); draw(); ul.querySelectorAll('input')[list.length - 1].focus(); } }, t('Add group')),
    el('p', {}, t('The servers of a deleted group go to Other.'))], t('Save'), async () => {
    d.groups = (await api('PUT', 'groups', { groups: list })).groups;
    for (const h of d.hosts) if (!d.groups.some((g) => g.no === h.group)) h.group = 0;
    toast(t('Saved'));
    done();
  });
}

/* ---------- users ---------- */

async function users(body) {
  const d = await api('GET', 'users');
  const tb = el('tbody');
  for (const u of d.users) {
    const role = el('select', { disabled: u.name === me.user, 'aria-label': u.name + ', ' + t('Role'), onchange: async (e) => { try { await api('PUT', 'users', { name: u.name, role: e.target.value }); toast(t('Role changed')); } catch (x) { toast(x.message); openSettings('users'); } } }, Object.entries(ROLES).map(([k, v]) => el('option', { value: k }, v)));
    role.value = u.role;
    tb.append(el('tr', {}, el('td', {}, el('b', {}, u.name)), el('td', {}, role), el('td', {}, u.last ? t('{0} ago', ago(Date.now() - u.last)) : t('Never')),
      el('td', { class: 'n' }, el('button', { type: 'button', class: 'plain', onclick: () => passwordBox(u.name) }, t('Change password')),
        u.name === me.user ? '' : el('button', { type: 'button', class: 'plain', onclick: async () => {
          if (!(await confirmBox(t('Delete user?'), t('{0} will not be able to log in any more.', u.name), t('Delete'), true))) return;
          try { await api('DELETE', 'users', { name: u.name }); openSettings('users'); } catch (e) { toast(e.message); }
        } }, t('Delete')))));
  }
  const people = d.people.map((p) => el('tr', {}, el('td', { class: 'who-cell' }, el('b', {}, p.display || p.name), el('span', {}, p.name)),
    el('td', { class: 'who-cell' }, p.role ? ROLES[p.role] : el('span', {}, d.domain ? t('Cannot come in any more') : t('Active Directory is off')), el('span', {}, p.groups.join(', '))), el('td', {}, t('{0} ago', ago(Date.now() - p.last))),
    el('td', { class: 'n' }, p.name === me.user ? '' : el('button', { type: 'button', class: 'plain', onclick: async () => {
      if (!(await confirmBox(t('Delete this person?'), p.role ? t('{0} is logged out and loses the saved searches, but can come in again. To prevent that, take the person out of the group in the domain.', p.display || p.name) : t('{0} loses the saved searches.', p.display || p.name), t('Delete'), true))) return;
      try { await api('DELETE', 'people', { name: p.name }); openSettings('users'); } catch (e) { toast(e.message); }
    } }, t('Delete')))));
  body.append(el('h1', {}, t('Users')),
    el('p', { class: 'lead' }, t('An administrator can do everything. An editor changes retention, server names, alerts and exceptions. A viewer only reads.')),
    el('table', {}, el('thead', {}, el('tr', {}, el('th', {}, t('Name')), el('th', {}, t('Role')), el('th', {}, t('Last login')), el('th', {}))), tb),
    el('div', { class: 'after-table' }, el('button', { type: 'button', class: 'primary', onclick: () => userBox() }, t('Add user'))),
    el('h2', {}, t('From Active Directory')),
    people.length ? el('table', {}, el('thead', {}, el('tr', {}, el('th', {}, t('Name')), el('th', {}, t('Role and groups')), el('th', {}, t('Last login')), el('th', {}))), el('tbody', {}, people))
      : el('p', { class: 'lead' }, d.domain ? t('Nobody from the domain has logged in yet. Everybody who does appears here.') : [t('People can also log in with their name and password of Windows.'), ' ', el('a', { href: '#/settings/domain' }, t('Switch on Active Directory'))]));
}
export function formBox(title, fields, yes, submit) {
  const dl = $('dialog'), err = el('p', { class: 'error', role: 'alert' });
  dl.replaceChildren(el('h2', {}, title), el('form', { method: 'dialog', onsubmit: async (e) => {
    e.preventDefault();
    err.textContent = '';
    try { await submit(); dl.close(); } catch (x) { err.textContent = x.message; }
  } }, fields, err, el('div', { class: 'btns' }, el('button', { type: 'button', onclick: () => dl.close() }, t('Cancel')), el('button', { type: 'submit', class: 'primary' }, yes))));
  dl.oncancel = null;
  dl.showModal();
}
function userBox() {
  const name = el('input', { type: 'text', required: true, autocomplete: 'off', autocapitalize: 'none', spellcheck: false, maxLength: 40 });
  const pass = el('input', { type: 'password', required: true, autocomplete: 'new-password', minLength: 10 });
  const role = el('select', {}, Object.entries(ROLES).reverse().map(([k, v]) => el('option', { value: k }, v)));
  formBox(t('Add user'), [el('label', {}, t('Name'), name), el('label', {}, t('Password, at least 10 characters'), pass), el('label', {}, t('Role'), role)], t('Add'), async () => {
    await api('POST', 'users', { name: name.value.trim(), password: pass.value, role: role.value });
    openSettings('users');
  });
}
export function passwordBox(name) {
  const own = me && name === me.user;
  const old = el('input', { type: 'password', required: true, autocomplete: 'current-password' });
  const pass = el('input', { type: 'password', required: true, autocomplete: 'new-password', minLength: 10 });
  formBox(t('Change password: {0}', name), [own ? el('label', {}, t('Current password'), old) : null, el('label', {}, t('New password, at least 10 characters'), pass)].filter(Boolean), t('Change'), async () => {
    await api('PUT', 'password', { name, old: own ? old.value : '', password: pass.value });
    toast(t('Password changed'));
  });
}

/* ---------- state of the system ---------- */

async function status(body) {
  const list = el('dl', { class: 'kv' }), rest = el('div');
  body.append(el('h1', {}, t('Status')), el('p', { class: 'lead' }, t('Updates by itself every 2 seconds.')), list, rest);
  const draw = async () => {
    const s = await api('GET', 'status');
    const row = (k, v, bad) => [el('dt', {}, k), el('dd', { class: bad ? 'bad' : '' }, v)];
    const lost = s.dropped + s.udp_dropped, waiting = tn(s.queue_files, '{0} file', '{0} files') + ', ' + bytes(s.queue_bytes);
    list.replaceChildren(...[
      row(t('Database'), s.db_ok ? t('Running, ClickHouse {0}', s.db_version)
        : s.db_alive ? t('Does not accept new logs ({0}). They wait on disk and are stored later.', tr(s.db_error)) : t('Off ({0}). Logs wait on disk and are stored later.', tr(s.db_error)), !s.db_ok),
      row(t('Waiting to be stored'), !s.queue_files ? t('Nothing') : s.queue_full ? t('{0}. The queue is full!', waiting) : waiting, s.queue_full),
      s.queue_error ? row(t('Disk of the queue'), t('Cannot write: {0}. New logs are only in memory.', tr(s.queue_error)), true) : [],
      row(t('Arriving'), tn(s.rate, '{0} line/s', '{0} lines/s')),
      row(t('Received since the start'), tn(s.lines, '{0} line', '{0} lines')),
      row(t('Stored in the database'), records(s.stored)),
      row(t('Lost'), lost ? t('{0} (UDP, the stream is too fast)', num(lost)) : t('Nothing'), lost > 0),
      s.cut ? row(t('Shortened'), tn(s.cut, '{0} very long line', '{0} very long lines')) : [],
      row(t('Connected senders'), t('{0} over TCP', num(s.conns))),
      row(t('Open pages'), tn(s.watchers, '{0} browser window', '{0} browser windows')),
      s.db_ok && s.indexed < 1 ? row(t('Fast search'), t('Logs from before the update are being prepared: {0}% done', Math.floor(s.indexed * 100))) : [],
      s.archiving ? row(t('Archive'), t('Moving now: {0}', s.archiving)) : [],
      s.retention_error ? row(t('Retention'), tr(s.retention_error), true) : [],
      s.early ? row(t('Deleted early'), tr(s.early), true) : [],
      s.domain && s.domain.error ? row('Active Directory', tr(s.domain.error), true) : [],
      Object.entries(s.channels || {}).filter(([, c]) => c.error).flatMap(([name, c]) => row(t('Notifications'), CHANNELS[name] + ': ' + tr(c.error), true)),
      row(t('Running for'), t('{0}, version {1}', ago(s.uptime_ms), s.version)),
    ].flat());
    rest.replaceChildren(...disks(s.disks));
  };
  await draw();
  timer = setInterval(() => draw().catch(() => {}), 2000);
}
