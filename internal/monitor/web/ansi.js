// The colours of terminal output.

// Escape sequences, also one that is cut off at the end of the text.
const escapes = /\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\|$)|[PX^_][^\x1b]*(?:\x1b\\|$)|\[[0-?]*[ -/]*$|[ -/]*[0-~]|$)/g;

// cube returns one of the 256 colours after the first 16.
function cube(n) {
  if (n >= 232) { const v = 8 + (n - 232) * 10; return `rgb(${v},${v},${v})`; }
  n -= 16;
  const c = x => x ? 55 + x * 40 : 0;
  return `rgb(${c(Math.floor(n / 36))},${c(Math.floor(n / 6) % 6)},${c(n % 6)})`;
}

const flags = { 1: { bold: true }, 2: { dim: true }, 3: { italic: true }, 4: { underline: true }, 7: { inverse: true },
  22: { bold: false, dim: false }, 23: { italic: false }, 24: { underline: false }, 27: { inverse: false }, 39: { fg: undefined }, 49: { bg: undefined } };

const colour = x => x >= 0 && x < 256;

// style returns st changed by the codes of a "select graphic rendition".
function style(st, codes) {
  st = { ...st };
  const a = codes.split(/[;:]/).map(Number);
  for (let i = 0; i < a.length; i++) {
    const c = a[i];
    if (c === 0) st = {};
    else if (flags[c]) Object.assign(st, flags[c]);
    else if (c >= 30 && c <= 37) st.fg = c - 30;
    else if (c >= 90 && c <= 97) st.fg = c - 82;
    else if (c >= 40 && c <= 47) st.bg = c - 40;
    else if (c >= 100 && c <= 107) st.bg = c - 92;
    else if (c === 38 || c === 48) {
      let v;
      if (a[i + 1] === 5 && colour(a[i + 2])) { v = a[i + 2] < 16 ? a[i + 2] : cube(a[i + 2]); i += 2; }
      else if (a[i + 1] === 2 && i + 4 < a.length && a.slice(i + 2, i + 5).every(colour)) { v = `rgb(${a[i + 2]},${a[i + 3]},${a[i + 4]})`; i += 4; }
      else break;
      st[c === 38 ? "fg" : "bg"] = v;
    }
  }
  return st;
}

// parse splits text into [{text, style}] and returns the style at the end.
export function parse(text, st) {
  const parts = [];
  let at = 0;
  for (const m of text.matchAll(escapes)) {
    if (m.index > at) parts.push({ text: text.slice(at, m.index), style: st });
    at = m.index + m[0].length;
    const sgr = /^\x1b\[([0-9;:]*)m$/.exec(m[0]);
    if (sgr) st = style(st, sgr[1]);
  }
  if (at < text.length) parts.push({ text: text.slice(at), style: st });
  return [parts, st];
}

export function render({ text, style: st }) {
  if (!Object.values(st).some(v => v !== undefined && v !== false)) return document.createTextNode(text);
  const el = document.createElement("span");
  el.textContent = text;
  for (const k of ["bold", "dim", "italic", "underline"]) if (st[k]) el.classList.add("a-" + k);
  let { fg, bg } = st;
  if (st.inverse) [fg, bg] = [bg ?? "var(--log-bg)", fg ?? "var(--log-text)"];
  const css = c => typeof c === "number" ? `var(--ansi-${c})` : c;
  if (fg !== undefined) el.style.color = css(fg);
  if (bg !== undefined) el.style.backgroundColor = css(bg);
  return el;
}
