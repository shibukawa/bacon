// Generates content/docs from the Markdown of the repository (README.md,
// DESIGN.md, docs/*.md), so that those files stay the only copy of the text.
//
// README.md is split at its level-2 headings into several pages. Links between
// the files become links between the pages (anchors included); links to other
// files of the repository go to GitHub.

import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import GithubSlugger from 'github-slugger';

const here = path.dirname(fileURLToPath(import.meta.url));
const root = path.resolve(here, '../..');
const out = path.resolve(here, '../content/docs');
const repoUrl = 'https://github.com/shibukawa/bacon';
const branch = 'main';

// README.md sections (by heading) -> page. The text before the first section,
// and sections not listed, go to the page of the section before them.
const readmePages = [
  { heading: null, slug: 'index', title: 'Introduction', description: 'A Docker-compatible container runtime that runs Linux programs without a Linux kernel.' },
  { heading: 'Install', slug: 'install' },
  { heading: 'Build', slug: 'build' },
  { heading: 'Usage', slug: 'usage' },
  { heading: 'Users and capabilities', slug: 'users-and-capabilities' },
  { heading: 'Layout', slug: 'layout', title: 'Source layout' },
];

// Other files -> page.
const files = [
  { src: 'DESIGN.md', slug: 'design/index', title: 'Design' },
  { src: 'docs/audio.md', slug: 'guides/audio' },
  { src: 'docs/video.md', slug: 'guides/video' },
  { src: 'docs/gpu.md', slug: 'guides/gpu' },
  { src: 'docs/x64-testing.md', slug: 'guides/x64-testing' },
  { src: 'docs/linux-without-kvm.md', slug: 'design/linux-without-kvm' },
  { src: 'docs/local-dns.md', slug: 'design/local-dns' },
  { src: 'docs/monitor.md', slug: 'design/monitor' },
  { src: 'docs/fork-performance.md', slug: 'design/fork-performance' },
];

const metas = {
  '.': { title: 'bacon', pages: ['index', 'install', 'build', 'usage', 'users-and-capabilities', 'layout', '---Guides---', '...guides', '---Design---', '...design'] },
  guides: { title: 'Guides', pages: ['gpu', 'video', 'audio', 'x64-testing'] },
  design: { title: 'Design', pages: ['index', 'linux-without-kvm', 'monitor', 'local-dns', 'fork-performance'] },
};

/** Splits Markdown into lines, marking those inside fenced code blocks. */
function scan(text) {
  let fence = null;
  return text.split('\n').map((line) => {
    const m = /^\s*(`{3,}|~{3,})/.exec(line);
    if (fence) {
      if (m && m[1][0] === fence[0] && m[1].length >= fence.length && line.trim() === m[1]) fence = null;
      return { line, code: true };
    }
    if (m) {
      fence = m[1];
      return { line, code: true };
    }
    return { line, code: false };
  });
}

const heading = (l) => (l.code ? null : /^(#{1,6})\s+(.*?)\s*#*\s*$/.exec(l.line));

function urlOf(slug) {
  const s = slug.replace(/(^|\/)index$/, '');
  return s ? `/docs/${s}` : '/docs';
}

// Pages: { slug, title, description, src, lines }
const pages = [];
// Anchors: `${src}#${id}` -> page url, and src -> page url (for links without anchor).
const anchors = new Map();
const fileUrl = new Map();

/** Reads a file, giving each heading the anchor GitHub gives it (`id`). */
function read(src) {
  const slugger = new GithubSlugger();
  const lines = scan(fs.readFileSync(path.join(root, src), 'utf8'));
  for (const l of lines) {
    const h = heading(l);
    if (h) l.id = slugger.slug(plain(h[2]));
  }
  return lines;
}

/** Maps the anchors of the headings in the file to those on the page. */
function addAnchors(page) {
  const s = new GithubSlugger();
  for (const l of page.lines) {
    const h = heading(l);
    if (h) anchors.set(`${page.src}#${l.id}`, `${urlOf(page.slug)}#${s.slug(plain(h[2]))}`);
  }
}

/** Heading text as the slugger sees it (no Markdown). */
function plain(text) {
  return text.replace(/`([^`]*)`/g, '$1').replace(/\[([^\]]*)\]\([^)]*\)/g, '$1').replace(/[*_]/g, '');
}

// README.md
{
  const lines = read('README.md');
  let current = { ...readmePages[0], src: 'README.md', lines: [] };
  pages.push(current);
  for (const l of lines) {
    const h = heading(l);
    if (h && h[1].length === 1) continue; // the title of the README
    if (h && h[1].length === 2) {
      const p = readmePages.find((p) => p.heading === h[2]);
      if (p) {
        // The heading becomes the title of the page; it keeps its anchor in the file.
        anchors.set(`README.md#${l.id}`, urlOf(p.slug));
        current = { title: p.heading, ...p, src: 'README.md', lines: [] };
        pages.push(current);
        continue;
      }
    }
    current.lines.push(l);
  }
  fileUrl.set('README.md', '/docs');
}

// The other files.
for (const f of files) {
  const lines = read(f.src);
  let title = f.title;
  const i = lines.findIndex((l) => heading(l)?.[1].length === 1);
  if (i >= 0) {
    title ??= plain(heading(lines[i])[2]);
    lines.splice(i, 1);
  }
  pages.push({ ...f, title, lines });
  fileUrl.set(f.src, urlOf(f.slug));
}

for (const p of pages) {
  // Pages from README.md sections lose a level: ### becomes ##.
  if (p.src === 'README.md') {
    for (const l of p.lines) {
      const h = heading(l);
      if (h && h[1].length > 2) l.line = l.line.replace(/^#/, '');
    }
  }
  addAnchors(p);
}

function rewriteLink(target, src) {
  if (/^[a-z][a-z0-9+.-]*:/i.test(target) || target.startsWith('//')) return target;
  const [p, hash] = target.split('#');
  const file = p ? path.posix.normalize(path.posix.join(path.posix.dirname(src), p)).replace(/\/$/, '') : src;
  if (hash !== undefined) {
    const a = anchors.get(`${file}#${hash}`);
    if (a) return a;
  }
  const u = fileUrl.get(file);
  if (u) return hash ? `${u}#${hash}` : u;
  const isDir = fs.existsSync(path.join(root, file)) && fs.statSync(path.join(root, file)).isDirectory();
  return `${repoUrl}/${isDir ? 'tree' : 'blob'}/${branch}/${file}${hash ? `#${hash}` : ''}`;
}

/** Rewrites inline links outside code spans. */
function rewriteLine(line, src) {
  return line
    .split(/(`+[^`]*`+)/)
    .map((part, i) =>
      i % 2 ? part : part.replace(/(\]\()([^)\s]+)((?:\s+"[^"]*")?\))/g, (_, a, t, b) => a + rewriteLink(t, src) + b),
    )
    .join('');
}

const yaml = (s) => JSON.stringify(s);

fs.rmSync(out, { recursive: true, force: true });
for (const p of pages) {
  const body = p.lines
    .map((l) => (l.code ? l.line : rewriteLine(l.line, p.src)))
    .join('\n')
    .replace(/^\s+/, '')
    .trimEnd();
  const fm = ['---', `title: ${yaml(p.title)}`];
  if (p.description) fm.push(`description: ${yaml(p.description)}`);
  fm.push(`source: ${yaml(p.src)}`, '---', '');
  const file = path.join(out, `${p.slug}.md`);
  fs.mkdirSync(path.dirname(file), { recursive: true });
  fs.writeFileSync(file, `${fm.join('\n')}\n${body}\n`);
}
for (const [dir, meta] of Object.entries(metas)) {
  fs.mkdirSync(path.join(out, dir), { recursive: true });
  fs.writeFileSync(path.join(out, dir, 'meta.json'), `${JSON.stringify(meta, null, 2)}\n`);
}
console.log(`sync-docs: ${pages.length} pages in ${path.relative(process.cwd(), out) || '.'}`);
