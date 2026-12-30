# bacon website

The documentation site of bacon, built with [Fumadocs](https://fumadocs.dev) (Next.js, static
export) and published on GitHub Pages by `.github/workflows/docs.yml`.

```
npm ci
npm run dev                                       # http://localhost:3000
NEXT_PUBLIC_BASE_PATH=/bacon npm run build        # as on GitHub Pages, into out/
node scripts/check-links.mjs /bacon               # links and anchors of out/
```

## Pages

`content/docs` has three sections, each a folder with a `meta.json` that orders its pages:
`guide` (User Guide), `advanced` and `build`. Pages are MDX. Besides the Markdown of Fumadocs
(`Callout`, `Tabs`, `Steps`, `Accordions`), they can use the components of `components/mdx.tsx`:
the diagrams of the introduction, `BenchTable`, `Media` and `Screens` (Android's screenshots, side by side). Headings inside `Tabs` are not in
the page until the tab is chosen, so keep sections that others link to outside tabs.

`node scripts/check-mdx.mjs FILE...` finds MDX syntax errors without a build.

## Languages

URLs carry the language: `/en/docs/...`, `/ja/docs/...`, and `/` sends the browser to one of them.
English is written first. A Japanese page is `page.ja.mdx` next to `page.mdx` (and `meta.ja.json`
for the titles of the sections); until it exists, `/ja` shows the English page. Text of the site
itself (navigation) is in `lib/translations.ts`.

## Measurements

`BenchTable` shows each JSON file of `content/bench`, written by
[`tools/bench`](../tools/bench/main.go):

```
go run ./tools/bench -cli bacon  -out website/content/bench/OS-ARCH-bacon.json
go run ./tools/bench -cli docker -out website/content/bench/OS-ARCH-docker.json
```

## Recordings of the monitor

`public/media` has the map of `bacon ui` as video and GIF, and screenshots, in light and dark.
`scripts/record-monitor.mjs` makes them from a running bacon with Chrome:

```
cd examples/share && bacon compose --profile traffic up -d --build
cd website && node scripts/record-monitor.mjs
```

## Screenshots of Android

`public/media/android` has screenshots of Android in bacon, for `Screens`: taken in the device with
`screencap`, halved to 540×1200 and made WebP:

```
bacon exec android /system/bin/sh -c 'screencap -p' > home.png
sips -Z 1200 home.png --out home.png && cwebp -q 88 home.png -o public/media/android/home.webp
```

## Open source software

The build page lists the Go modules in what bacon ships, with their licenses, from
`content/licenses.json`. After a change of `go.mod`, or of the docker CLI of bacon-contrib, make
it again (it reads the docker CLI that `bacon install docker-cli` put in `BACON_HOME`):

```
python3 tools/licenses.py
```
