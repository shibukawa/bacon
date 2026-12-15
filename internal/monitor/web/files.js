import { h, setText, bytes, clock, count } from "./util.js";
import { data, remove, viewOnly } from "./api.js";
import { Loader } from "./traces.js";
import { json, markdown, hex } from "./text.js";

// Files are kept while this is on in some page. It stays when the page is
// loaded again in this tab, but a new one starts without.
const key = "bacon-files";
export const keeping = () => sessionStorage.getItem(key) === "1";
function keep(on) {
  sessionStorage.setItem(key, on ? "1" : "");
  dispatchEvent(new Event("keepfiles"));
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
const filter = { q: "", kind: "" }; // stays when the page is left

export function fileRows(files) {
  return files.map(f => h("tr", {},
    h("td", { className: "time", title: new Date(f.At).toLocaleString() }, clock(f.At, true)),
    h("td", { className: "request" }, f.Why && h("span", { className: "state warn", title: why[f.Why] }, "▲"),
      h("a", { href: "#/files/" + f.ID }, title(f)), h("div", { className: "muted path", title: f.Method + " " + f.Path }, f.Method + " " + f.Path)),
    h("td", {}, names[f.Kind] || f.Kind),
    h("td", {}, h("span", { className: "muted" }, f.Upload ? "Upload " : "Download "), way(f)),
    h("td", { className: "num" }, f.Status || "–"),
    h("td", { className: "num" }, bytes(f.Size)),
    h("td", {}, f.Trace && h("a", { href: "#/traces/" + f.Trace }, "Trace"))));
}

export const fileTable = body => h("table", { className: "files" },
  h("thead", {}, h("tr", {}, ["Time", "File", "Kind", "Between", "Status", "Size", ""].map((t, i) => h("th", { scope: "col", className: i === 4 || i === 5 ? "num" : "" }, t)))), body);

export class Files {
  constructor() {
    const set = (k, v) => { filter[k] = v; this.loader.load(); };
    this.keep = h("input", { type: "checkbox", checked: keeping(), onchange: e => { keep(e.target.checked); this.explain(); } });
    this.sum = h("span", { className: "muted" });
    this.clear = h("button", { className: "small", hidden: true, onclick: () => this.deleteAll() }, "Delete all");
    this.body = h("tbody");
    this.card = h("section", { className: "card scroll", hidden: true }, fileTable(this.body));
    this.none = h("div", { className: "empty", hidden: true });
    this.el = h("div", {}, h("div", { className: "bar" }, h("label", {}, this.keep, " Keep files that services send and receive"),
      h("input", { type: "search", placeholder: "Name, path or service", ariaLabel: "Name, path or service", value: filter.q, oninput: e => set("q", e.target.value) }),
      h("select", { ariaLabel: "Kind", onchange: e => set("kind", e.target.value) }, h("option", { value: "" }, "All kinds"),
        Object.entries(names).map(([k, n]) => h("option", { value: k, selected: k === filter.kind }, n))),
      this.sum, this.clear), this.card, this.none);
    document.title = "Files – bacon monitor";
    viewOnly().then(only => {
      this.only = only;
      if (only) { this.keep.parentElement.hidden = true; this.clear.remove(); this.explain(); }
    });
    this.loader = new Loader(() => "files?" + new URLSearchParams(filter), (v, err) => this.show(v, err));
  }

  update(v) { this.loader.update(v.Files); }
  close() { this.loader.close(); }

  async deleteAll() {
    if (!confirm("Delete all files that were kept? The containers do not notice.")) return;
    try { await remove("files"); } catch (e) { setText(this.sum, "Cannot delete the files: " + e.message); return; }
    this.loader.load();
  }

  show(v, err) {
    if (err) return setText(this.sum, "Cannot load the files: " + err.message);
    this.total = v.Total;
    setText(this.sum, v.Total ? (v.Files.length < v.Found ? `latest ${v.Files.length} of ${v.Found}` : `${v.Found} of ${v.Total}`) + ` files · ${bytes(v.Bytes)} in all` : "");
    this.clear.hidden = !v.Total || this.only;
    this.card.hidden = !v.Files.length;
    this.none.hidden = !!v.Files.length;
    const focus = document.activeElement?.getAttribute("href"); // the rows are new
    this.body.replaceChildren(...fileRows(v.Files));
    if (focus?.startsWith("#/files/")) this.body.querySelector(`a[href="${CSS.escape(focus)}"]`)?.focus();
    this.explain();
  }

  explain() {
    if (this.total) return this.none.replaceChildren(h("p", {}, "No file matches."));
    if (this.only) return this.none.replaceChildren(h("h1", {}, "No files"),
      h("p", {}, "This page is for looking from other machines. Files are kept only while the monitor on the machine of bacon serve asks for them, and their contents are shown only there."));
    this.none.replaceChildren(h("h1", {}, keeping() ? "No files yet" : "Files are not kept"),
      h("p", {}, keeping() ? "Files that go through HTTP between services, or from and to this machine, appear here from now on."
        : "Turn on “Keep files” to look at the uploads and downloads of services. They may have private data, so nothing is kept before."),
      h("p", {}, "The files are on this machine only, in memory and then in a temporary directory. Each is deleted together with the log of its container from that time. Connections with TLS cannot be read."));
  }
}

const TEXT = 2 << 20; // bytes of text to show

export class FileView {
  constructor(id) {
    this.id = id;
    this.abort = new AbortController();
    this.name = h("h1");
    this.info = h("span", { className: "muted" });
    this.tools = h("div", { className: "bar" });
    this.box = h("div", { className: "file" });
    this.el = h("div", {}, h("div", { className: "title" }, h("a", { href: "#/files" }, "← Files"), this.name, this.info), this.tools, this.box);
    document.title = "File – bacon monitor";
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
      document.title = title(f) + " – bacon monitor";
      this.tools.append(h("a", { href: `#/c/${f.Log.slice(0, 12)}/logs` }, "Logs of " + f.To), f.Trace ? h("a", { href: "#/traces/" + f.Trace }, "Trace") : "");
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
