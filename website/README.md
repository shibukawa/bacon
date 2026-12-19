# bacon website

The documentation site of bacon, built with [Fumadocs](https://fumadocs.dev) (Next.js, static
export) and published on GitHub Pages by `.github/workflows/docs.yml`.

The pages are not kept here: `scripts/sync-docs.mjs` makes `content/docs` from `../README.md`
(one page per level-2 section), `../DESIGN.md` and `../docs/*.md`, and turns links between those
files into links between the pages. `npm run dev` and `npm run build` run it first. To add a
document, list it in `files` (and in `metas`) in that script.

```
npm ci
npm run dev                                 # http://localhost:3000
NEXT_PUBLIC_BASE_PATH=/bacon npm run build  # as on GitHub Pages, into out/
```
