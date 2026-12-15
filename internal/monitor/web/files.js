import { h, setText, bytes, count, span } from "./util.js";
import { data, remove } from "./api.js";
import { json, markdown, hex } from "./text.js";

// The HTTP requests of the services, with their answers, are kept while
// "http" is on in some page, and with "files" also the files in them. They
// stay when the page is loaded again in this tab, but a new one starts
// without.
const keys = { http: "bacon-http", files: "bacon-files" };
export const keeping = what => sessionStorage.getItem(keys[what]) === "1" && (what === "http" || keeping("http"));
function keep(what, on) {
  sessionStorage.setItem(keys[what], on ? "1" : "");
  dispatchEvent(new Event("keepfiles"));
}

// KeepBox turns keeping on and off. Files can be kept only with the requests.
export class KeepBox {
  constructor(onchange) {
    const box = (what, text, title) => {
      const input = h("input", { type: "checkbox", onchange: e => { keep(what, e.target.checked); this.show(); onchange?.(); } });
      return [input, h("label", { title }, input, " " + text)];
    };
    let http, files;
    [this.http, http] = box("http", "Keep HTTP", "Keep the requests between services and from this machine, and their answers: headers and the start of the bodies");
    [this.files, files] = box("files", "Keep files", "Also keep the files that the requests send and get, such as uploads and downloads");
    const clear = h("button", { className: "small", title: "Delete the requests and files that were kept", onclick: async () => {
      if (!confirm("Delete all requests and files that were kept? The containers do not notice.")) return;
      try { await remove("files"); setText(clear, "Deleted"); } catch (e) { setText(clear, "Cannot delete: " + e.message); }
      setTimeout(() => setText(clear, "Delete kept"), 2000);
    } }, "Delete kept");
    this.el = h("span", { className: "keep" }, http, files, clear);
    this.show();
  }

  show() {
    this.http.checked = keeping("http");
    this.files.checked = keeping("files");
    this.files.disabled = !this.http.checked;
    this.files.parentElement.classList.toggle("off", this.files.disabled);
  }
}

const names = {
  pdf: "PDF", word: "Word", excel: "Excel", powerpoint: "PowerPoint", csv: "CSV", parquet: "Parquet", markdown: "Markdown",
  json: "JSON", html: "HTML", css: "CSS", text: "Text", image: "Image", other: "Other",
};
const documents = ["pdf", "word", "excel", "powerpoint", "csv", "parquet"];
const why = {
  large: "The file has more than 100 MB, so its content was not kept.",
  broken: "The file did not arrive completely.",
  busy: "Too much was sent at once, so bacon could not keep the content.",
  encoded: "The file was sent with a compression that bacon does not know.",
};
const title = f => f.Name || "(no name)";
const way = f => f.Upload ? `${f.From || "outside"} → ${f.To}` : `${f.To} → ${f.From || "outside"}`;
// fileTable lists the files of a request; each opens over the page.
const fileTable = files => h("table", { className: "files" },
  h("thead", {}, h("tr", {}, ["File", "Kind", "Between", "Size"].map((t, i) => h("th", { scope: "col", className: i === 3 ? "num" : "" }, t)))),
  h("tbody", {}, files.map(f => h("tr", {},
    h("td", {}, f.Why && h("span", { className: "state warn", title: why[f.Why] }, "▲ "), h("button", { className: "link", onclick: () => openKept("file", f.ID) }, title(f))),
    h("td", {}, names[f.Kind] || f.Kind),
    h("td", {}, h("span", { className: "muted" }, f.Upload ? "Upload " : "Download "), way(f)),
    h("td", { className: "num" }, bytes(f.Size))))));

// What was kept of a request, or a file in it, is shown over the page, which
// stays as it was. Those that were shown before in it can be gone back to.
const dialog = h("dialog", { className: "kept-dialog", ariaLabel: "HTTP request or file",
  onclose: () => { view?.close(); view = shown = null; stack = []; },
  onclick: e => { if (e.target === dialog) dialog.close(); } });
const back = h("button", { className: "small", hidden: true, onclick: () => { const to = stack.pop(); if (to) openKept(...to, false); } }, "← Back");
const inside = h("div");
dialog.append(h("div", { className: "dialog-bar" }, back, h("button", { className: "small", ariaLabel: "Close", title: "Close (Esc)", onclick: () => dialog.close() }, "✕")), inside);
document.body.append(dialog);
let view = null, shown = null, stack = [];

// openKept shows a request ("request") or a file ("file") by its ID.
export function openKept(kind, id, after = true) {
  if (after && shown) stack.push(shown);
  view?.close();
  shown = [kind, id];
  view = kind === "file" ? new FileView(id) : new RequestView(id);
  back.hidden = !stack.length;
  inside.replaceChildren(view.el);
  if (!dialog.open) dialog.showModal();
}

// closeKept closes what openKept showed, as another page comes.
export const closeKept = () => { if (dialog.open) dialog.close(); };

const TEXT = 2 << 20; // bytes of text to show

export class FileView {
  constructor(id) {
    this.id = id;
    this.abort = new AbortController();
    this.name = h("h1");
    this.info = h("span", { className: "muted" });
    this.tools = h("div", { className: "bar" });
    this.box = h("div", { className: "file" });
    this.el = h("div", {}, h("div", { className: "title" }, this.name, this.info), this.tools, this.box);
    this.load();
  }

  update() {}

  close() {
    this.abort.abort();
    this.viewer?.destroy();
    if (this.url) URL.revokeObjectURL(this.url);
  }

  say(...text) { this.box.replaceChildren(h("p", { className: "empty" }, ...text)); }

  async load() {
    this.say("Loading…");
    try {
      const f = (await data("files?" + new URLSearchParams({ id: this.id }), this.abort.signal, "json")).Files[0];
      if (!f) return this.say("This file does not exist any more. Files are deleted with the log from their time.");
      setText(this.name, title(f));
      setText(this.info, `${names[f.Kind] || f.Kind} · ${bytes(f.Size)} · ${way(f)} · ${f.Method} ${f.Path} · ${new Date(f.At).toLocaleString()}`);
      this.tools.append(f.Request ? h("button", { className: "small", onclick: () => openKept("request", f.Request) }, "🌏 HTTP") : "",
        h("a", { href: `#/c/${f.Log.slice(0, 12)}/logs` }, "Logs of " + f.To));
      if (f.Why) return this.say(why[f.Why]);
      this.tools.prepend(h("button", { onclick: () => this.save(f) }, "Save"));
      if (documents.includes(f.Kind)) return await this.document(f);
      const b = await this.content();
      if (f.Kind === "image") return this.image(f, b);
      this.text(f, b);
    } catch (e) {
      if (!this.abort.signal.aborted) this.say(e.message);
    }
  }

  async content() { return this.bytes ??= await data("files/" + this.id, this.abort.signal, "arrayBuffer"); }

  async save(f) {
    const url = URL.createObjectURL(new Blob([await this.content()], { type: "application/octet-stream" }));
    h("a", { href: url, download: f.Name || "file" }).click();
    setTimeout(() => URL.revokeObjectURL(url), 60000);
  }

  image(f, b) {
    // Scripts in an SVG do not run in an <img>.
    const type = /^image\//.test(f.Type) ? f.Type : /\.svg$/i.test(f.Name) ? "image/svg+xml" : "";
    this.url = URL.createObjectURL(new Blob([b], { type }));
    this.box.replaceChildren(h("div", { className: "card picture" }, h("img", { src: this.url, alt: title(f), onerror: () => this.say("The browser cannot show this image.") })));
  }

  text(f, b) {
    if (f.Kind === "other") {
      this.box.replaceChildren(h("p", { className: "muted" }, "bacon cannot show this kind of file. " + (b.byteLength > 4096 ? "Its first 4 KB:" : "Its content:")), h("pre", { className: "card source" }, hex(new Uint8Array(b, 0, Math.min(b.byteLength, 4096)))));
      return;
    }
    const s = new TextDecoder().decode(new Uint8Array(b, 0, Math.min(b.byteLength, TEXT)));
    const source = t => h("pre", { className: "card source" }, t), cut = b.byteLength > TEXT && h("p", { className: "muted" }, `Only the first ${bytes(TEXT)} are shown. Save the file to see the rest.`);
    const nice = cut ? null : f.Kind === "json" ? () => source(json(s)) : f.Kind === "markdown" ? () => h("div", { className: "card markdown" }, markdown(s)) : null;
    const show = on => this.box.replaceChildren(...[cut, on ? nice() : source(s)].filter(Boolean));
    if (nice) this.tools.append(h("label", {}, h("input", { type: "checkbox", checked: true, onchange: e => show(e.target.checked) }), " Formatted"));
    show(!!nice);
  }

  async document(f) {
    this.say("Converting…");
    const [{ Viewer }, b] = await Promise.all([import("./bdf/viewer/index.js"), data(`files/${this.id}/bdf`, this.abort.signal, "arrayBuffer")]);
    if (this.abort.signal.aborted) return;
    const host = h("div", { className: "document" });
    this.box.replaceChildren(host);
    this.viewer = new Viewer(host, { layout: "single" });
    this.viewer.addEventListener("error", e => console.warn(e));
    const doc = await this.viewer.open({ kind: "buffer", buffer: b });
    let zoom = 1;
    const by = k => { zoom = Math.min(4, Math.max(.25, zoom * k)); this.viewer.setZoom(zoom); };
    if (doc.views.length > 1) {
      // A Word document comes with its pages and as one long text.
      const label = (v, i) => (v.title || "Part " + (i + 1)) + (doc.views.some(o => o !== v && o.title === v.title) ? v.kind === "scroll" ? " (without pages)" : " (pages)" : "");
      this.tools.append(h("select", { ariaLabel: "Part", onchange: e => this.viewer.setView(e.target.value) },
        doc.views.map((v, i) => h("option", { value: v.id, selected: v.id === this.viewer.view?.id }, label(v, i)))));
    }
    this.tools.append(h("button", { ariaLabel: "Smaller", onclick: () => by(1 / 1.25) }, "−"), h("button", { ariaLabel: "Larger", onclick: () => by(1.25) }, "+"),
      h("button", { onclick: () => this.viewer.openFind() }, "Find"));
    const pages = this.viewer.view?.pages?.length;
    if (pages) this.tools.append(h("span", { className: "muted" }, count(pages, "page")));
  }
}

// Values of these headers let others act as the user. They are shown on a
// click, so that they are not seen by chance, as on a shared screen.
const SECRET = /^(authorization|proxy-authorization|cookie|set-cookie|x-api-key)$/i;

const hidden = value => {
  const b = h("button", { className: "small", title: "Show the value", onclick: () => b.replaceWith(value) }, "••••••");
  return b;
};

// table shows names and values, or nothing if there are none.
const table = (title, rows, ...more) => rows.length || more.some(Boolean) ? h("section", { className: "card" }, h("h2", {}, title), ...more.filter(Boolean),
  rows.length ? h("table", { className: "kv" }, h("tbody", {}, rows.map(([k, v]) => h("tr", {}, h("th", { scope: "row" }, k), h("td", {}, v))))) : null) : null;

const headerRows = hs => Object.keys(hs || {}).sort().flatMap(k => hs[k].map(v => [k, SECRET.test(k) ? hidden(v) : v]));

// body shows the start of a body that was kept, or why there is none.
function body(title, text, size, type) {
  if (!size) return null;
  if (!text) return table(title, [], h("p", { className: "muted" }, `${bytes(size)}, not text, or compressed in a way that bacon does not read.`));
  const cut = text.endsWith("…") && size > text.length;
  let shown = text;
  if (!cut && /json/i.test(type || "")) try { shown = json(text); } catch { /* as it is */ }
  return table(title, [], cut && h("p", { className: "muted" }, `The first ${bytes(16384)} of ${bytes(size)}.`), h("pre", { className: "source" }, shown));
}

// RequestView shows an HTTP request and its answer.
export class RequestView {
  constructor(id) {
    this.id = id;
    this.abort = new AbortController();
    this.name = h("h1", {}, "HTTP");
    this.info = h("span", { className: "muted" });
    this.tools = h("div", { className: "bar" });
    this.box = h("div");
    this.el = h("div", {}, h("div", { className: "title" }, this.name, this.info), this.tools, this.box);
    this.load();
  }

  update() {}
  close() { this.abort.abort(); }

  async load() {
    this.box.replaceChildren(h("p", { className: "empty" }, "Loading…"));
    let v;
    try { v = await data("requests/" + this.id, this.abort.signal, "json"); } catch (e) {
      if (!this.abort.signal.aborted) this.box.replaceChildren(h("p", { className: "empty" }, e.message));
      return;
    }
    const line = `${v.Method} ${v.Path}${v.Query ? "?" + v.Query : ""}`;
    setText(this.name, line);
    setText(this.info, `${v.Status || "no answer"} · ${span(v.Ms)} · ${way(v)} · ${new Date(v.At).toLocaleString()}`);
    const here = location.hash.includes(v.Trace); // the trace is on the page
    this.tools.replaceChildren(h("a", { href: `#/c/${v.Log.slice(0, 12)}/logs` }, "Logs of " + v.To), v.Trace && !here ? h("a", { href: "#/traces/" + v.Trace }, "Open the trace") : "");
    const type = hs => (hs?.["Content-Type"] || [""])[0];
    const query = [...new URLSearchParams(v.Query || "")];
    this.box.replaceChildren(...[
      table("Parameters of the path", (v.Params || []).map(([k, x]) => [k, x]), v.Route && h("p", { className: "muted" }, "Route ", h("code", {}, v.Route))),
      table("Query", query),
      table("Request headers", headerRows(v.Header)),
      table("Form fields", (v.Fields || []).map(f => [f.Name, f.Value])),
      body("Request body", v.Body, v.BodySize, type(v.Header)),
      table("Answer headers", headerRows(v.AnswerHeader), h("p", {}, "Status ", h("strong", {}, String(v.Status || "–")), ` · ${bytes(v.AnswerSize)}`)),
      body("Answer body", v.AnswerBody, v.AnswerSize, type(v.AnswerHeader)),
      v.Files.length ? h("section", { className: "card scroll" }, h("h2", {}, "📎 Files"), fileTable(v.Files)) : null,
    ].filter(Boolean));
  }
}
