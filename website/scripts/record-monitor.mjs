// Records the monitor of a running bacon for the site (public/media):
// the service map as a looping video (and a GIF), and screenshots of the
// containers, traces and an HTTP request, in light and dark.
//
// Start something to watch first, for example examples/share:
//   cd examples/share && bacon compose --profile traffic up -d --build
// then, with Chrome installed:
//   node scripts/record-monitor.mjs [http://127.0.0.1:2370]
import fs from 'node:fs';
import path from 'node:path';
import puppeteer from 'puppeteer-core';
import gifenc from 'gifenc';

const { GIFEncoder, quantize, applyPalette } = gifenc;

const ui = process.argv[2] ?? 'http://127.0.0.1:2370';
const media = path.resolve('public/media');
const chrome = process.env.CHROME ?? '/usr/bin/google-chrome';
const seconds = Number(process.env.SECONDS_OF_VIDEO ?? 12);
fs.mkdirSync(media, { recursive: true });

const browser = await puppeteer.launch({ executablePath: chrome, headless: true, args: ['--hide-scrollbars'] });
try {
  for (const theme of ['light', 'dark']) {
    const page = await browser.newPage();
    await page.setViewport({ width: 1280, height: 720, deviceScaleFactor: 2 });
    await page.emulateMediaFeatures([{ name: 'prefers-color-scheme', value: theme }]);
    const shot = async (name, el) => {
      const file = path.join(media, `${name}-${theme}.png`);
      await (el ?? page).screenshot({ path: file });
      console.log(file);
    };

    // The map: let requests start moving, then record the canvas itself.
    // "Keep HTTP" and "Keep files" (kept per tab), for the request shown below.
    await page.goto(`${ui}/#/map`, { waitUntil: 'networkidle2' });
    await page.evaluate(() => {
      sessionStorage.setItem('bacon-http', '1');
      sessionStorage.setItem('bacon-files', '1');
    });
    await page.reload({ waitUntil: 'networkidle2' });
    const canvas = await page.waitForSelector('.map-stage canvas');
    await page.evaluate(() => document.querySelectorAll('.map-zoom').forEach((e) => (e.style.display = 'none')));
    await new Promise((r) => setTimeout(r, 8000));
    await shot('map', canvas);
    const webm = await page.evaluate(async (ms) => {
      const c = document.querySelector('.map-stage canvas');
      const rec = new MediaRecorder(c.captureStream(30), { mimeType: 'video/webm;codecs=vp9', videoBitsPerSecond: 2_500_000 });
      const parts = [];
      rec.ondataavailable = (e) => parts.push(e.data);
      const done = new Promise((r) => (rec.onstop = r));
      rec.start();
      await new Promise((r) => setTimeout(r, ms));
      rec.stop();
      await done;
      const b = new Uint8Array(await new Blob(parts).arrayBuffer());
      let s = '';
      for (let i = 0; i < b.length; i += 0x8000) s += String.fromCharCode(...b.subarray(i, i + 0x8000));
      return btoa(s);
    }, seconds * 1000);
    fs.writeFileSync(path.join(media, `map-${theme}.webm`), Buffer.from(webm, 'base64'));
    console.log(path.join(media, `map-${theme}.webm`));

    // A GIF of the same, smaller, for places that cannot play video (README).
    const width = 800;
    const frames = [];
    let height = 0;
    for (let i = 0; i < 80; i++) {
      const started = Date.now();
      const f = await page.evaluate((width) => {
        const c = document.querySelector('.map-stage canvas');
        const h = Math.round((c.height / c.width) * width);
        const small = new OffscreenCanvas(width, h).getContext('2d');
        small.drawImage(c, 0, 0, width, h);
        const b = new Uint8Array(small.getImageData(0, 0, width, h).data.buffer);
        let s = '';
        for (let i = 0; i < b.length; i += 0x8000) s += String.fromCharCode(...b.subarray(i, i + 0x8000));
        return { h, data: btoa(s) };
      }, width);
      height = f.h;
      frames.push(new Uint8ClampedArray(Buffer.from(f.data, 'base64')));
      await new Promise((r) => setTimeout(r, Math.max(0, 100 - (Date.now() - started))));
    }
    const gif = GIFEncoder();
    for (const rgba of frames) {
      const palette = quantize(rgba, 256);
      gif.writeFrame(applyPalette(rgba, palette), width, height, { palette, delay: 100 });
    }
    gif.finish();
    fs.writeFileSync(path.join(media, `map-${theme}.gif`), gif.bytes());
    console.log(path.join(media, `map-${theme}.gif`));

    // The settings.
    await page.goto(`${ui}/#/settings`, { waitUntil: 'networkidle2' });
    await new Promise((r) => setTimeout(r, 2000));
    // Not the paths of the machine that records: BACON_HOME as if it were ~/.bacon.
    await page.evaluate((home) => {
      const walk = document.createTreeWalker(document.body, NodeFilter.SHOW_TEXT);
      for (let n; (n = walk.nextNode()); ) if (n.nodeValue.includes(home)) n.nodeValue = n.nodeValue.replaceAll(home, '/home/me/.bacon');
    }, process.env.BACON_HOME || path.join(process.env.HOME ?? '', '.bacon'));
    await shot('settings');

    // The containers.
    await page.goto(`${ui}/#/`, { waitUntil: 'networkidle2' });
    await new Promise((r) => setTimeout(r, 4000));
    await shot('containers');

    // A trace with several services: the one with the most spans in the list.
    await page.goto(`${ui}/#/traces`, { waitUntil: 'networkidle2' });
    await new Promise((r) => setTimeout(r, 3000));
    const trace = await page.evaluate(() => {
      const links = [...document.querySelectorAll('a[href^="#/traces/"]')];
      return (links.find((a) => /upload|files|share/i.test(a.textContent)) ?? links[0])?.getAttribute('href');
    });
    if (trace) {
      await page.goto(`${ui}/${trace}`, { waitUntil: 'networkidle2' });
      await new Promise((r) => setTimeout(r, 2000));
      await shot('traces');
    }

    // A request that was kept: the first trace whose spans have one.
    await page.goto(`${ui}/#/traces`, { waitUntil: 'networkidle2' });
    await new Promise((r) => setTimeout(r, 2000));
    const links = await page.evaluate(() =>
      [...new Set([...document.querySelectorAll('a[href^="#/traces/"]')].map((a) => a.getAttribute('href')))].slice(0, 15),
    );
    for (const href of links) {
      await page.goto(`${ui}/${href}`, { waitUntil: 'networkidle2' });
      await new Promise((r) => setTimeout(r, 1500));
      const kept = await page.$('button.kept');
      if (!kept) continue;
      await kept.click();
      await new Promise((r) => setTimeout(r, 2000));
      await shot('http');
      break;
    }
    await page.close();
  }
} finally {
  await browser.close();
}
