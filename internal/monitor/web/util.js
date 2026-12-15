// Everything shown here may come from a container, so text is only ever added
// as text nodes and never parsed as HTML.

// h makes an element. Properties starting with "on" are event handlers.
export function h(tag, props, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else if (k in el) el[k] = v;
    else el.setAttribute(k, v);
  }
  el.append(...children.flat().filter(c => c !== null && c !== undefined && c !== false));
  return el;
}

// go shows the page for an address of this page, such as "#/map". The address
// changes by history.pushState, not by following a link: Safari loads the
// whole page again for a link that only changes the fragment.
export function go(address) {
  if (address !== location.hash) history.pushState(null, "", address);
  dispatchEvent(new Event("go"));
}

// setText avoids touching unchanged text, so that a selection survives.
export function setText(el, s) {
  if (el.textContent !== s) el.textContent = s;
}

const units = ["B", "KB", "MB", "GB", "TB"];

export function bytes(n) {
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return (i === 0 || n >= 100 ? Math.round(n) : n.toFixed(1).replace(/\.0$/, "")) + " " + units[i];
}

export const rate = n => bytes(n) + "/s";

// percent formats CPU use like docker stats: 100% is one CPU.
export function percent(cpus) {
  const p = cpus * 100;
  return (p >= 100 ? Math.round(p) : p.toFixed(1)) + "%";
}

export function duration(sec) {
  if (sec < 60) return sec.toFixed(2) + " s";
  const m = Math.floor(sec / 60);
  if (m < 60) return m + " min " + Math.floor(sec % 60) + " s";
  return Math.floor(m / 60) + " h " + (m % 60) + " min";
}

export const count = (n, what) => `${n} ${what}${n === 1 ? "" : "s"}`;

// span formats a time in milliseconds that may be very short.
export function span(ms) {
  if (ms === 0) return "0 ms";
  if (Math.abs(ms) < 1) return Math.round(ms * 1000) + " µs";
  if (Math.abs(ms) < 1000) return +ms.toPrecision(3) + " ms";
  return ms < 60000 ? +(ms / 1000).toPrecision(3) + " s" : duration(ms / 1000);
}

const two = n => String(n).padStart(2, "0");

export function clock(ms, withMs) {
  const d = new Date(ms);
  const s = two(d.getHours()) + ":" + two(d.getMinutes()) + ":" + two(d.getSeconds());
  return withMs ? s + "." + String(d.getMilliseconds()).padStart(3, "0") : s;
}

export const dateTime = v => new Date(v).toLocaleString();
