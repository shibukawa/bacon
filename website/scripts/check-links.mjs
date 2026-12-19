// Checks the links of the exported site (out/): every link below the base
// path must reach a file, and every #anchor an id on that page.
//   NEXT_PUBLIC_BASE_PATH=/bacon npm run build && node scripts/check-links.mjs /bacon
import fs from 'node:fs';
import path from 'node:path';

const base = process.argv[2] ?? '';
const out = path.resolve('out');
const files = [];
(function walk(d) {
  for (const e of fs.readdirSync(d, { withFileTypes: true })) {
    const p = path.join(d, e.name);
    if (e.isDirectory()) walk(p);
    else if (e.name.endsWith('.html')) files.push(p);
  }
})(out);

const ids = new Map();
const idsOf = (file) => {
  if (!ids.has(file)) ids.set(file, new Set([...fs.readFileSync(file, 'utf8').matchAll(/\sid="([^"]+)"/g)].map((m) => m[1])));
  return ids.get(file);
};

function target(url) {
  let p = decodeURI(url.slice(base.length)) || '/';
  const f = path.join(out, p);
  for (const c of [f, path.join(f, 'index.html'), `${f}.html`]) if (fs.existsSync(c) && fs.statSync(c).isFile()) return c;
  return null;
}

let bad = 0;
for (const file of files) {
  const html = fs.readFileSync(file, 'utf8');
  const page = '/' + path.relative(out, file);
  for (const [, url] of html.matchAll(/\s(?:href|src|poster)="([^"]+)"/g)) {
    if (/^(https?:|mailto:|data:)/.test(url) || url === '#nd-page') continue;
    let [p, hash] = url.split('#');
    const t = p ? (p.startsWith(base + '/') || p === base ? target(p) : 'skip') : file;
    if (t === 'skip') { console.log(`outside base: ${page} -> ${url}`); bad++; continue; }
    if (!t) { console.log(`missing: ${page} -> ${url}`); bad++; continue; }
    if (hash && t.endsWith('.html') && !idsOf(t).has(decodeURIComponent(hash))) { console.log(`no anchor: ${page} -> ${url}`); bad++; }
  }
}
console.log(`${files.length} pages, ${bad} broken links`);
process.exit(bad ? 1 : 0);
