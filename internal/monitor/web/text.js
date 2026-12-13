import { h } from "./util.js";

// json lays JSON out in lines. It works on the text, so that large numbers,
// repeated names and what follows a mistake stay as they were sent.
export function json(s) {
  const tokens = s.match(/"(?:[^"\\]|\\[^])*"?|[{}[\],:]|[^\s{}[\],:"]+/g) || [], out = [];
  let depth = 0;
  const line = () => out.push("\n" + "  ".repeat(Math.max(0, depth)));
  tokens.forEach((t, i) => {
    const before = tokens[i - 1];
    if (t === "}" || t === "]") {
      depth--;
      if (before !== "{" && before !== "[") line();
      out.push(t);
    } else if (t === ",") {
      out.push(t);
      line();
    } else if (t === ":") {
      out.push(": ");
    } else {
      if (before === "{" || before === "[") line();
      else if (before && before !== "," && before !== ":") line(); // the next value, as in JSON lines
      out.push(t);
      if (t === "{" || t === "[") depth++;
    }
  });
  return out.join("");
}

// graphql lays out a document that is in one line. Others are as the program
// has them, without a common indent.
export function graphql(s) {
  if (s.trim().includes("\n")) {
    const lines = s.replaceAll("\r\n", "\n").replace(/^\s*\n/, "").trimEnd().split("\n");
    const indents = lines.filter(l => l.trim()).map(l => l.search(/\S/));
    if (indents[0] === 0) indents.shift(); // the first line starts at the quote
    const indent = lines[0].search(/\S/) ? Math.min(...indents) : indents.at(-1) || 0;
    return lines.map(l => l.slice(Math.min(indent, Math.max(0, l.search(/\S/))))).join("\n");
  }
  let out = "", depth = 0, round = 0, before = "";
  const line = () => { out = out.trimEnd() + "\n" + "  ".repeat(Math.max(0, depth)); };
  for (const t of s.match(/"""[^]*?(?:"""|$)|"(?:[^"\\]|\\[^])*"?|\.\.\.|[\w.+-]+|[^\s,]/g) || []) {
    if (round > 0) { // arguments and variables stay in the line
      if (/^[)\]}]$/.test(t)) round--;
      else if (/^[\w"+\-$[{]/.test(t) && /^[\w")\]}!*]/.test(before)) out += ", ";
      if (/^[([{]$/.test(t)) round++;
      out += t === ":" ? ": " : t === "=" ? " = " : t;
    } else if (t === "{") {
      out = out.trimEnd() + (out.trim() ? " {" : "{");
      depth++;
      line();
    } else if (t === "}") {
      depth--;
      line();
      out += t;
      line();
    } else if (t === "(") {
      round++;
      out += t;
    } else if (t === ":" || t === "@") {
      out += t === ":" ? ": " : " @";
    } else if (/^(:|@|\.\.\.)$/.test(before)) {
      out += (t === "on" ? " " : "") + t;
    } else if (before === "on" || !depth) {
      out += (out && !/\s$/.test(out) ? " " : "") + t;
    } else {
      line();
      out += t;
    }
    before = t;
  }
  return out.trim();
}

export function hex(b) {
  const out = [];
  for (let i = 0; i < b.length; i += 16) {
    const part = [...b.subarray(i, i + 16)];
    out.push(i.toString(16).padStart(6, "0") + "  " + part.map(x => x.toString(16).padStart(2, "0")).join(" ").padEnd(49)
      + part.map(x => x >= 32 && x < 127 ? String.fromCharCode(x) : ".").join(""));
  }
  return out.join("\n");
}

// inline returns the nodes of a line of Markdown. Images and other addresses
// than those of web pages stay text: nothing is loaded from elsewhere.
function inline(s) {
  const out = [], re = /(`+)([^]*?[^`])\1(?!`)|\*\*([^*]+)\*\*|__([^_]+)__|\*([^*\s][^*]*)\*|\b_([^_]+)_\b|~~([^~]+)~~|!?\[([^\]]*)\]\(((?:[^()\s]|\([^()\s]*\))*)[^)]*\)|<(https?:[^>\s]+)>/g;
  let at = 0;
  for (const m of s.matchAll(re)) {
    if (m.index > at) out.push(s.slice(at, m.index));
    at = m.index + m[0].length;
    const address = m[10] || m[9];
    if (m[2] !== undefined) out.push(h("code", {}, m[2].trim()));
    else if (m[3] ?? m[4]) out.push(h("strong", {}, inline(m[3] ?? m[4])));
    else if (m[5] ?? m[6]) out.push(h("em", {}, inline(m[5] ?? m[6])));
    else if (m[7]) out.push(h("del", {}, inline(m[7])));
    else if (m[0][0] !== "!" && /^https?:\/\//.test(address)) out.push(h("a", { href: address, target: "_blank", rel: "noopener noreferrer" }, m[8] || address));
    else if (m[0][0] === "!") out.push(h("span", { className: "muted" }, `[image: ${m[8] || address}]`));
    else out.push(m[8] || address);
  }
  out.push(s.slice(at));
  return out.filter(x => x !== "");
}

const cells = l => l.trim().replace(/^\||\|$/g, "").split(/(?<!\\)\|/).map(c => c.trim().replaceAll("\\|", "|"));
const item = /^(\s*)([-*+]|\d+[.)])\s+(.*)$/;
const block = /^(#{1,6}\s|\s*(```|~~~)|\s*>|\s*([-*+]|\d+[.)])\s|\s*([-*_])(\s*\4){2,}\s*$)/;

// markdown returns the nodes for the common parts of Markdown. HTML in it is
// shown as text.
export function markdown(s, depth = 0) {
  const lines = s.replaceAll("\r\n", "\n").split("\n"), out = [];
  for (let i = 0; i < lines.length;) {
    const l = lines[i];
    let m;
    if (!l.trim()) {
      i++;
    } else if ((m = /^\s*(```+|~~~+)/.exec(l))) {
      const code = [];
      for (i++; i < lines.length && !lines[i].trim().startsWith(m[1]); i++) code.push(lines[i]);
      i++;
      out.push(h("pre", {}, h("code", {}, code.join("\n"))));
    } else if ((m = /^(#{1,6})\s+(.*?)\s*#*$/.exec(l))) {
      out.push(h("h" + m[1].length, {}, inline(m[2])));
      i++;
    } else if (/^\s*([-*_])(\s*\1){2,}\s*$/.test(l)) {
      out.push(h("hr"));
      i++;
    } else if (/^\s*>/.test(l) && depth < 10) {
      const inner = [];
      for (; i < lines.length && /^\s*>/.test(lines[i]); i++) inner.push(lines[i].replace(/^\s*> ?/, ""));
      out.push(h("blockquote", {}, markdown(inner.join("\n"), depth + 1)));
    } else if ((m = item.exec(l)) && depth < 10) {
      const list = h(/\d/.test(m[2]) ? "ol" : "ul", /\d/.test(m[2]) ? { start: parseInt(m[2]) } : {}), indent = m[1].length;
      while (i < lines.length && (m = item.exec(lines[i])) && m[1].length <= indent + 1 && m[1].length >= indent) {
        const inner = [m[3]], at = m[0].length - m[3].length;
        for (i++; i < lines.length && (/^\s/.test(lines[i]) && lines[i].search(/\S/) > indent || !lines[i].trim() && /^\s{2,}\S/.test(lines[i + 1] || "")); i++) {
          inner.push(lines[i].slice(Math.min(at, Math.max(0, lines[i].search(/\S/)))));
        }
        const task = /^\[([ xX])\]\s+/.exec(inner[0]);
        if (task) inner[0] = inner[0].slice(task[0].length);
        const nodes = markdown(inner.join("\n"), depth + 1);
        if (nodes[0]?.tagName === "P") nodes.splice(0, 1, ...nodes[0].childNodes);
        list.append(h("li", {}, task && h("input", { type: "checkbox", disabled: true, checked: task[1] !== " " }), task && " ", nodes));
      }
      out.push(list);
    } else if (l.includes("|") && /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/.test(lines[i + 1] || "")) {
      const head = cells(l), rows = [];
      for (i += 2; i < lines.length && lines[i].includes("|"); i++) rows.push(cells(lines[i]));
      out.push(h("div", { className: "scroll" }, h("table", {}, h("thead", {}, h("tr", {}, head.map(c => h("th", {}, inline(c))))),
        h("tbody", {}, rows.map(r => h("tr", {}, head.map((_, k) => h("td", {}, inline(r[k] || "")))))))));
    } else {
      const text = [l.trim()];
      for (i++; i < lines.length && lines[i].trim() && !block.test(lines[i]); i++) text.push(lines[i].trim());
      out.push(h("p", {}, inline(text.join("\n"))));
    }
  }
  return out;
}
