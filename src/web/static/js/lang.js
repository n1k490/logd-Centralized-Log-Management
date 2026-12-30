// Two languages. The texts in the program are English, ka.js has the Georgian ones.
import ka from './ka.js';

function saved() { try { return localStorage.getItem('logd-lang'); } catch { return null; } }
export const lang = saved() === 'ka' ? 'ka' : 'en';
const dict = lang === 'ka' ? ka : {};
document.documentElement.lang = lang;

// the text in the language of the page, with its values in the places {0}, {1} ...
export function t(text, ...values) {
  return (dict[text] || text).replace(/\{(\d)\}/g, (all, i) => (i in values ? values[i] : all));
}
// a text from the server: {f: 'text with {0}', a: [values]}, or a plain string
export function tr(x) { return !x ? '' : typeof x === 'string' ? x : t(x.f, ...(x.a || []).map((v) => (v && v.f ? tr(v) : typeof v === 'number' && v >= 10000 ? String(v).replace(/\B(?=(\d{3})+$)/g, lang === 'ka' ? '\u00a0' : ',') : v))); }

// translates what is written in index.html
export function translatePage() {
  if (lang === 'en') return;
  const walk = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
  while (walk.nextNode()) {
    const n = walk.currentNode, s = n.data.trim();
    if (dict[s]) n.data = n.data.replace(s, dict[s]);
  }
  for (const e of document.body.querySelectorAll('[title], [placeholder], [aria-label]')) {
    for (const a of ['title', 'placeholder', 'aria-label']) { const s = e.getAttribute(a); if (dict[s]) e.setAttribute(a, dict[s]); }
  }
}

// the buttons that lead to the other language, each written in that language
export function languageButtons() {
  const other = lang === 'ka' ? 'en' : 'ka';
  for (const b of document.querySelectorAll('.lang')) {
    b.textContent = other === 'ka' ? 'ქართული' : 'English';
    b.lang = other;
    b.addEventListener('click', () => {
      try { localStorage.setItem('logd-lang', other); } catch { return; }
      location.reload();
    });
  }
}
