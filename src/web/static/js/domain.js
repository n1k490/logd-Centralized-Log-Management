// Settings: login with Active Directory.
import { el, fill, ago, day, toast } from './util.js';
import { t, tr } from './lang.js';
import { api } from './api.js';
import { openSettings, whole, ROLES } from './settings.js';

const roleField = (value, label, change) => {
  const e = el('select', { 'aria-label': label, onchange: () => change(e.value) }, Object.entries(ROLES).map(([k, v]) => el('option', { value: k }, v)));
  e.value = value;
  return e;
};

export async function domain(body) {
  const { settings: s, state } = await api('GET', 'domain');
  const start = JSON.stringify(s), buttons = el('div', { class: 'after-table stay' });
  const changed = () => {
    const bad = body.querySelector('[aria-invalid=true]');
    buttons.replaceChildren(...(JSON.stringify(s) === start && !bad ? [] : [el('button', { type: 'button', onclick: () => openSettings('domain') }, t('Discard changes')), el('button', { type: 'button', class: 'primary', disabled: !!bad, onclick: save }, t('Save'))]));
  };
  const save = async () => { try { await api('PUT', 'domain', { ...s, groups: s.groups.filter((g) => g.name) }); toast(t('Saved')); openSettings('domain'); } catch (e) { toast(e.message); } };
  const row = (label, field, hint) => el('label', {}, el('span', {}, label), field, hint ? el('small', {}, hint) : '');

  /* the domain and the way to it */
  const name = el('input', { type: 'text', value: s.domain, placeholder: 'corp.example.ge', spellcheck: false, autocomplete: 'off', autocapitalize: 'none', oninput: () => { s.domain = name.value.trim(); changed(); } });
  const servers = el('input', { type: 'text', value: s.servers.join(', '), placeholder: 'dc1.corp.example.ge, dc2.corp.example.ge', spellcheck: false, autocomplete: 'off', autocapitalize: 'none', oninput: () => { s.servers = servers.value.split(/[\s,;]+/).filter(Boolean); changed(); } });
  const open = el('p', { class: 'under error' }, t('The passwords would go over the network without protection. Use this only for a short test.'));
  const security = el('select', { onchange: () => { s.security = security.value; shown(); changed(); } }, Object.entries({ tls: 'TLS (LDAPS, 636)', starttls: 'STARTTLS (389)', none: t('None') }).map(([v, n]) => el('option', { value: v }, n)));
  security.value = s.security;

  /* which certificate is good */
  const ca = el('textarea', { rows: 5, value: s.ca, placeholder: '-----BEGIN CERTIFICATE-----', spellcheck: false, autocomplete: 'off', oninput: () => { s.ca = ca.value.trim() ? ca.value : ''; changed(); } });
  const setCA = (text) => { s.ca = ca.value = text; changed(); };
  const file = el('input', { type: 'file', accept: '.pem,.crt,.cer,.der', hidden: true, onchange: async () => {
    const f = file.files[0];
    file.value = '';
    if (f) setCA(add(s.ca, pem(new Uint8Array(await f.slice(0, 150000).arrayBuffer()))));
  } });
  const trust = el('input', { type: 'checkbox', checked: s.trust, onchange: () => { s.trust = trust.checked; shown(); changed(); } });
  const cert = [
    row(t('Certificate of the CA'), ca, t('Empty if this server already trusts it. After a test you can also take it over from there.')),
    el('p', { class: 'under' }, el('button', { type: 'button', onclick: () => file.click() }, t('Choose a file')), file),
    el('label', { class: 'check' }, trust, el('span', {}, t('Accept any certificate'))),
  ];
  const any = el('p', { class: 'under error' }, t('Somebody else could then pretend to be the domain controller and collect the passwords. Use this only for a short test.'));
  const shown = () => {
    open.hidden = s.security !== 'none';
    for (const x of cert) x.hidden = s.security === 'none';
    any.hidden = !s.trust || s.security === 'none';
    ca.disabled = s.trust;
  };
  shown();
  const hours = el('input', { type: 'number', min: 1, max: 720, value: s.hours, oninput: () => { const v = whole(hours, 720); if (v) s.hours = v; changed(); } });

  /* groups */
  const list = el('tbody'), table = el('table', { class: 'own groups' }, el('thead', {}, el('tr', {}, el('th', {}, t('Group in the domain')), el('th', {}, t('Role')), el('th', {}))), list);
  const groups = () => { table.hidden = !s.groups.length; list.replaceChildren(...s.groups.map((g) => {
    const field = el('input', { type: 'text', value: g.name, placeholder: 'logd-admins', spellcheck: false, autocomplete: 'off', 'aria-label': t('Group in the domain'), oninput: () => { g.name = field.value.trim(); changed(); } });
    return el('tr', {}, el('td', {}, field), el('td', {}, roleField(g.role, (g.name || t('Group in the domain')) + ', ' + t('Role'), (v) => { g.role = v; changed(); })),
      el('td', { class: 'n' }, el('button', { type: 'button', class: 'plain', onclick: () => { s.groups = s.groups.filter((x) => x !== g); groups(); changed(); } }, t('Delete'))));
  })); };
  const addGroup = (text) => {
    if (text && s.groups.some((g) => g.name.toLowerCase() === text.toLowerCase())) { toast(t('This group is already in the table')); return; }
    s.groups.push({ name: text, role: 'viewer' });
    groups(); changed();
    const last = list.lastElementChild;
    last.scrollIntoView({ block: 'nearest' });
    last.querySelector(text ? 'select' : 'input').focus();
  };
  groups();

  /* the test */
  const user = el('input', { type: 'text', spellcheck: false, autocomplete: 'off', autocapitalize: 'none' }), pass = el('input', { type: 'password', autocomplete: 'new-password' });
  const result = el('div', { class: 'result', role: 'status' });
  const go = el('button', { type: 'submit' }, t('Test'));
  const test = async () => {
    go.disabled = true;
    fill(result, el('p', {}, t('Asking the domain')));
    try { report(await api('POST', 'domain/test', { settings: { ...s, groups: s.groups.filter((g) => g.name) }, user: user.value.trim(), password: pass.value })); } catch (e) { fill(result, el('p', { class: 'error' }, e.message)); }
    go.disabled = false;
  };
  const take = (c) => { trust.checked = s.trust = false; shown(); setCA(add(s.ca, c.ca || c.pem)); test(); };
  const report = (r) => {
    let found = '';
    for (const x of r.servers) { // somebody has trusted one certificate, and now the CA behind it is known
      const c = x.cert;
      if (c && c.ca && s.ca.includes(c.pem.trim())) { setCA(add(s.ca.replace(c.pem.trim(), ''), c.ca)); found = c.issuer; }
    }
    fill(result,
      r.servers.map((x) => {
        const c = x.cert, offer = c && c.helps && (s.trust ? c.ca : !c.good);
        return el('div', { class: x.error ? 'dc bad' : 'dc' }, el('b', {}, x.name),
          el('span', {}, x.error ? tr(x.error) : !x.tls ? t('Answers, without encryption') : c && c.good ? t('Answers, {0}. The certificate is from {1} and good until {2}.', x.tls, c.issuer, day(c.until)) : t('Answers, {0}. The certificate is not checked.', x.tls)),
          offer ? el('dl', {}, el('dt', {}, t('Certificate for')), el('dd', {}, c.names.join(', ')), el('dt', {}, t('Signed by')), el('dd', {}, c.issuer), el('dt', {}, t('Good until')), el('dd', {}, day(c.until)), el('dt', {}, 'SHA-256'), el('dd', { class: 'mono' }, c.print.replace(/..(?=.)/g, '$&:'))) : '',
          offer ? el('div', { class: 'btns' }, el('button', { type: 'button', onclick: () => take(c) }, c.ca ? t('Trust the CA {0}', c.issuer) : t('Trust this certificate'))) : '');
      }),
      found ? el('p', {}, t('The CA {0} was found in the domain, so its certificate is taken. It is good for all controllers, also after they get new certificates.', found)) : '',
      r.error ? el('p', { class: 'error' }, tr(r.error)) : '',
      r.person ? person(r) : '');
  };
  const person = (r) => [
    el('p', { class: 'who-is' }, el('b', {}, r.display), ' ', el('span', {}, r.person)),
    r.role ? el('p', {}, t('Role: {0}, through the group {1}', ROLES[r.role], r.because.join(', '))) : el('p', { class: 'error' }, t('Cannot come in, because none of the groups in the table fits')),
    r.missing.length ? el('p', { class: 'error' }, t('The domain does not have these groups: {0}', r.missing.join(', '))) : '',
    r.groups.length ? [el('p', {}, t('All groups of this person. A click adds one to the table:')), el('div', { class: 'chips groups' }, r.groups.map((g) => el('button', { type: 'button', onclick: () => addGroup(g) }, g)))] : '',
    r.lock ? el('p', {}, r.lock.after ? t('The domain locks an account after {0} wrong passwords in a row. logd does not let it come to that and stops after {1}.', r.lock.after, r.lock.allowed) : t('The domain does not lock accounts after wrong passwords. logd stops after {0} for a while.', r.lock.allowed)) : '',
  ];

  const box = el('div', { hidden: !s.on },
    el('div', { class: 'fields' }, row(t('Domain'), name, t('The full name, like corp.example.ge')), row(t('Domain controllers'), servers, t('Empty: logd finds them through DNS')), row(t('Encryption'), security), open, cert, any,
      row(t('Log in again after'), el('div', { class: 'with' }, hours, t('hours')), t('Who has left a group or the company is out after this time at the latest'))),
    el('h2', {}, t('Groups')), el('p', { class: 'lead' }, t('Who is in none of these groups cannot come in. Who is in several has the highest role. A group inside a group also counts.')),
    table,
    el('div', { class: 'after-table' }, el('button', { type: 'button', onclick: () => addGroup('') }, t('Add group'))),
    el('h2', {}, t('Test')), el('p', { class: 'lead' }, t('Tries what is written above, also if it is not saved yet. The password is only used for this test. Without a name only the connection is tested.')),
    el('form', { class: 'inline-form', onsubmit: (e) => { e.preventDefault(); test(); } }, el('label', {}, t('User name'), user), el('label', {}, t('Password'), pass), go), result);

  const problem = state.error && s.on ? el('div', { class: 'notice red' }, el('b', {}, t('The domain could not be asked {0} ago', ago(Date.now() - state.bad))), el('span', {}, tr(state.error))) : '';
  body.append(el('h1', {}, 'Active Directory'),
    el('p', { class: 'lead' }, t('People log in with their name and password of Windows, and their groups in the domain decide what they may do here. The users of logd itself stay, so that somebody can come in when the domain is off.')),
    problem,
    el('section', { class: 'channel domain' }, el('label', { class: 'check' }, el('input', { type: 'checkbox', checked: s.on, onchange: (e) => { s.on = e.target.checked; box.hidden = !s.on; changed(); } }), el('b', {}, t('Login with Active Directory'))), box),
    buttons);
}

// adds a certificate to the text, unless it is already there
function add(text, more) {
  text = text.trim(); more = more.trim();
  return (text.includes(more) ? text : (text + '\n' + more).trim()) + '\n';
}

// Windows exports certificates in two ways: as text, or as the plain bytes.
function pem(b) {
  if (b[0] !== 0x30) return new TextDecoder().decode(b);
  let s = '';
  for (const c of b) s += String.fromCharCode(c);
  return '-----BEGIN CERTIFICATE-----\n' + btoa(s).replace(/.{64}(?=.)/g, '$&\n') + '\n-----END CERTIFICATE-----\n';
}
