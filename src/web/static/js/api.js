// Calls to the server. Every error becomes an Error with a text that can be shown as it is.
import { t, tr } from './lang.js';

let onLogin = () => {};
export function onLoginNeeded(f) { onLogin = f; }
export function needLogin() { onLogin(); }

export async function api(method, path, body) {
  let r;
  try {
    r = await fetch('api/' + path, {
      method,
      headers: body === undefined ? {} : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
      credentials: 'same-origin',
    });
  } catch {
    throw new Error(t('Cannot reach the server'));
  }
  const text = await r.text();
  let d = null;
  try { d = text ? JSON.parse(text) : null; } catch { /* not JSON */ }
  if (r.status === 401 && path !== 'login') onLogin(d);
  if (!r.ok) {
    const e = new Error((d && tr(d.say || d.error)) || t('Server error ({0})', r.status));
    e.status = r.status;
    e.data = d;
    throw e;
  }
  return d;
}
