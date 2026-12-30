// Start of the interface: login, navigation, theme.
import { $, tn, setZone, toast } from './util.js';
import { t, translatePage, languageButtons } from './lang.js';
import { api, onLoginNeeded } from './api.js';
import { initLive, startLive, startSources, stopLive, liveAddress, pickSources as pickLive } from './live.js';
import { initSearch, openSearch, leaveSearch, forgetSearch, searchAddress, pickSources as pickSearch } from './search.js';
import { initNear, openNear, leaveNear } from './near.js';
import { initErrors, openErrors, leaveErrors, errorsAddress, pickSources as pickErrors } from './errors.js';
import { initAlerts, openAlerts, leaveAlerts, pickSources as pickAlerts } from './alerts.js';
import { f } from './filter.js';
import { openSettings, closeSettings, setMe, passwordBox, can } from './settings.js';
import * as tree from './tree.js';

translatePage();
languageButtons();

let me = null, page = '';

/* theme: the one of the system until the person picks another */
const THEMES = { auto: t('Theme: system'), light: t('Theme: light'), dark: t('Theme: dark') };
const store = { get(k) { try { return localStorage.getItem(k); } catch { return null; } }, set(k, v) { try { localStorage.setItem(k, v); } catch { /* private window */ } } };
const sysDark = matchMedia('(prefers-color-scheme: dark)');
let theme = store.get('logd-theme') in THEMES ? store.get('logd-theme') : 'auto';
function applyTheme() {
  document.documentElement.dataset.theme = theme === 'auto' ? (sysDark.matches ? 'dark' : 'light') : theme;
  $('theme').textContent = THEMES[theme];
}
sysDark.addEventListener('change', applyTheme);
$('theme').addEventListener('click', () => { const k = Object.keys(THEMES); theme = k[(k.indexOf(theme) + 1) % k.length]; store.set('logd-theme', theme); applyTheme(); });
applyTheme();

async function loadNames() { try { tree.setNames(await api('GET', 'hosts')); } catch { /* shown as IP */ } }

const PAGES = ['live', 'search', 'near', 'errors', 'alerts', 'settings'];
function route() {
  if (!me) return;
  const [path, query] = (location.hash.slice(2) || 'live').split('?');
  const [p, sub] = path.split('/');
  const next = PAGES.includes(p) ? p : 'live', before = page, shown = next === 'near' ? 'search' : next;
  $('cab').classList.remove('open');
  for (const a of $('nav').querySelectorAll('a')) a.dataset.page === shown ? a.setAttribute('aria-current', 'page') : a.removeAttribute('aria-current');
  $('nav').querySelector('[aria-current]')?.scrollIntoView({ block: 'nearest', inline: 'nearest' }); // on a small screen
  for (const n of PAGES) $('page-' + n).hidden = n !== next;
  if (before === 'settings' && next !== 'settings') closeSettings();
  if (before === 'search' && next !== 'search') leaveSearch(next === 'near');
  if (before === 'near' && next !== 'near') { leaveNear(); if (next !== 'search') leaveSearch(); }
  if (before === 'errors' && next !== 'errors') leaveErrors();
  if (before === 'alerts' && next !== 'alerts') leaveAlerts();
  if (next !== 'live' && (before === 'live' || !before)) startSources(); // the list of servers needs the stream on every page
  page = next;
  if (next === 'live') startLive(query || ''); else if (next === 'search') openSearch(query || ''); else if (next === 'near') openNear(query || '', !!before); else if (next === 'errors') openErrors(query || ''); else if (next === 'alerts') openAlerts(query || ''); else openSettings(sub || 'retention');
}
addEventListener('hashchange', route);

// The links to the pages take the filter along.
function links() {
  $('nav').querySelector('[data-page=live]').href = liveAddress();
  $('nav').querySelector('[data-page=search]').href = searchAddress();
  $('nav').querySelector('[data-page=errors]').href = errorsAddress();
}

function showLogin(d) {
  me = null; page = '';
  if (d) $('login-domain').hidden = !d.domain;
  stopLive(); closeSettings(); leaveNear(); leaveErrors(true); leaveAlerts(); forgetSearch();
  $('app').hidden = true;
  $('login').hidden = false;
  $('login-user').focus();
}
onLoginNeeded(showLogin);

async function enter() {
  try { me = await api('GET', 'me'); } catch (e) {
    showLogin(e.data);
    if (e.status !== 401) $('login-error').textContent = e.message;
    else if (e.data && e.data.setup) $('login-error').textContent = t('There is no user yet. Run this on the server: logd passwd NAME admin');
    return;
  }
  setMe(me); setZone(me.zone);
  $('who').textContent = me.display || me.user;
  $('who').title = me.domain ? me.user : t('Change password');
  $('login').hidden = true;
  $('app').hidden = false;
  await loadNames();
  route();
}

$('login-form').addEventListener('submit', async (e) => {
  e.preventDefault();
  $('login-error').textContent = '';
  const b = e.target.querySelector('button');
  b.disabled = true;
  try {
    await api('POST', 'login', { user: $('login-user').value.trim(), password: $('login-pass').value });
    $('login-pass').value = '';
    await enter();
  } catch (x) { $('login-error').textContent = x.message; $('login-pass').select(); }
  b.disabled = false;
});
$('logout').addEventListener('click', async () => { try { await api('POST', 'logout', {}); } catch { /* leaves anyway */ } showLogin(); enter(); });
$('who').addEventListener('click', () => { if (me.domain) toast(t('You are here with the domain {0}. The password is changed in Windows.', me.domain)); else passwordBox(me.user); });
$('cab-open').addEventListener('click', () => $('cab').classList.add('open'));
$('cab-close').addEventListener('click', () => $('cab').classList.remove('open'));

document.addEventListener('logd-tick', (e) => {
  const d = e.detail, parts = [];
  if (d.db === false) parts.push(Object.assign(document.createElement('span'), { className: 'bad', textContent: t('Cannot write to the database, logs wait on disk') }));
  parts.push(Object.assign(document.createElement('span'), { textContent: tn(d.r, '{0} line/s', '{0} lines/s') }));
  $('top-state').replaceChildren(...parts);
  $('badge').hidden = !d.a;
  $('badge').textContent = d.a || '';
  if (tree.isOld(d.look)) loadNames(); // somebody has changed a name or a group
});
document.addEventListener('logd-check', () => api('GET', 'me').then(() => { if (page === 'live') { page = ''; route(); } }).catch(() => {}));

let namesTimer;
tree.initTree((set) => {
  if (page === 'live') pickLive([...set]);
  else if (page === 'search') pickSearch([...set]);
  else if (page === 'errors') pickErrors([...set]);
  else if (page === 'alerts') pickAlerts([...set]);
  else { f.src = [...set]; location.hash = page === 'near' ? searchAddress() : liveAddress(); }
}, () => can('editor'));
initLive(() => { clearTimeout(namesTimer); namesTimer = setTimeout(loadNames, 1500); }, links);
initSearch(links);
initNear();
initErrors(links);
initAlerts();
links();
enter();
