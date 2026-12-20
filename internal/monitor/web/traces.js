import { h, setText, clock, count, span, bytes, percent } from "./util.js";
import { KeepBox, openKept } from "./files.js";
import { get } from "./api.js";
import { HealthBox, healthQuery } from "./health.js";

// use says in short what a container did during a span, if that is much.
function use(s) {
  const u = s.Used, part = v => v / (s.Ms || 1), out = [];
  if (!u) return "";
  if (part(u.CPU) >= .2) out.push("CPU " + percent(part(u.CPU)));
  if (part(u.File) >= .1) out.push("files " + (u.Read + u.Written ? bytes(u.Read + u.Written) : span(u.File)));
  return out.join(" · ");
}

const ROWS = 1000; // shown at first, as every span is several elements

const filter = { q: "", service: "", min_ms: "", error: false }; // stays when the page is left

// Loader reads the data again when spans arrived, one request at a time.
export class Loader {
  constructor(path, show) {
    Object.assign(this, { path, show, abort: new AbortController() });
  }

  update(version) {
    if (version !== undefined && version === this.version) return;
    this.version = version;
    this.load();
  }

  async load() {
    this.again = true;
    if (this.busy) return;
    this.busy = true;
    while (this.again && !this.abort.signal.aborted) {
      this.again = false;
      let v, err;
      try { v = await get(this.path(), this.abort.signal); } catch (e) { err = e; }
      if (!this.abort.signal.aborted) this.show(v, err);
    }
    this.busy = false;
  }

  close() { this.abort.abort(); }
}

export const help = () => h("div", { className: "empty" }, h("h1", {}, "No traces yet"),
  h("p", {}, "Programs with OpenTelemetry appear here if they send to its default address in their container: ",
    h("code", {}, "localhost:4318"), " (HTTP) or ", h("code", {}, "localhost:4317"), " (gRPC)."),
  h("p", {}, "The connection is plain text. Go programs need ", h("code", {}, "WithInsecure()"), " or ", h("code", {}, "OTEL_EXPORTER_OTLP_INSECURE=true"), "."),
  h("p", {}, "bacon sets ", h("code", {}, "OTEL_EXPORTER_OTLP_ENDPOINT"), " to that address unless the image or you set it; if it names another address, the traces go there. SDKs send them a second or more after the end of a request."));

export class Traces {
  constructor() {
    const change = () => this.loader.load();
    const set = (k, v) => { filter[k] = v; change(); };
    this.service = h("select", { ariaLabel: "Service", onchange: e => set("service", e.target.value) });
    this.health = new HealthBox("traces", change);
    this.sum = h("span", { className: "muted" });
    this.body = h("tbody");
    this.table = h("section", { className: "card scroll", hidden: true }, h("table", { className: "traces" },
      h("thead", {}, h("tr", {}, ["Time", "Request", "Services", "Spans", "Duration"].map((t, i) => h("th", { scope: "col", className: i > 2 ? "num" : "" }, t)))), this.body));
    this.none = h("div", { hidden: true });
    this.el = h("div", {}, h("div", { className: "bar" },
      h("input", { type: "search", placeholder: "Name or trace ID", ariaLabel: "Name or trace ID", value: filter.q, oninput: e => set("q", e.target.value) }),
      this.service,
      h("label", {}, "At least ", h("input", { type: "number", className: "short", min: 0, step: "any", value: filter.min_ms, oninput: e => set("min_ms", e.target.value) }), " ms"),
      h("label", {}, h("input", { type: "checkbox", checked: filter.error, onchange: e => set("error", e.target.checked) }), " Only with errors"),
      this.health.el, new KeepBox().el, this.sum), this.table, this.none);
    document.title = "Traces – bacon monitor";
    this.loader = new Loader(() => "traces?" + new URLSearchParams({ ...filter, error: filter.error ? 1 : 0, health: healthQuery() }), (v, err) => this.show(v, err));
  }

  update(v) { this.loader.update(v.Traces); }
  close() { this.loader.close(); }

  show(v, err) {
    if (err) return setText(this.sum, "Cannot load the traces: " + err.message);
    const names = v.Services.includes(filter.service) || !filter.service ? v.Services : [filter.service, ...v.Services];
    if (JSON.stringify(names) !== this.names) {
      this.names = JSON.stringify(names);
      this.service.replaceChildren(h("option", { value: "" }, "All services"), ...names.map(n => h("option", { value: n }, n)));
      this.service.value = filter.service;
    }
    setText(this.sum, (v.Traces.length < v.Found ? `latest ${v.Traces.length} of ${v.Found}` : `${v.Found} of ${v.Total}`) + " traces"
      + (v.Dropped ? ` · ${count(v.Dropped, "span")} over the limits left out` : ""));
    this.health.show(v.Left);
    const max = Math.max(...v.Traces.map(t => t.Ms));
    this.table.hidden = !v.Traces.length;
    this.none.hidden = !!v.Traces.length;
    this.none.replaceChildren(!v.Total ? help() : h("p", { className: "empty" }, v.Left.Count ? "Only health checks match. They are left out." : "No trace matches."));
    const focus = document.activeElement?.getAttribute("href"); // the rows are new
    this.body.replaceChildren(...v.Traces.map(t => h("tr", {},
      h("td", { className: "time", title: new Date(t.Start).toLocaleString() }, clock(t.Start, true)),
      h("td", { className: "request" }, (t.Errors > 0 || t.Failed) && h("span", { className: "state bad", title: t.Errors ? count(t.Errors, "span") + " with errors" : "Failed" }, "✕"),
        h("a", { href: "#/traces/" + t.ID }, t.Name || "(no name)"), " ", h("span", { className: "muted" }, t.Service, t.Health && " · health check", t.Untraced && " · without a trace")),
      h("td", { className: "services" }, t.Services.join(", ")),
      h("td", { className: "num" }, t.Spans),
      h("td", { className: "num" }, h("span", { className: "track" }, bar(0, max ? t.Ms / max : 0)), span(t.Ms)))));
    if (focus?.startsWith("#/traces/")) this.body.querySelector(`a[href="${CSS.escape(focus)}"]`)?.focus();
  }
}

// bar is a piece of a track; from and size are parts of its width.
function bar(from, size, cls) {
  const el = h("i", { className: "span " + (cls || "") });
  el.style.left = from * 100 + "%";
  el.style.width = size * 100 + "%";
  return el;
}

// ticks returns round numbers from 0 to max.
function ticks(max) {
  if (!(max > 0)) return [0];
  const raw = max / 5, p = 10 ** Math.floor(Math.log10(raw)), step = p * [1, 2, 5, 10].find(m => m * p >= raw);
  const out = [];
  for (let i = 0; i * step <= max * 1.0001; i++) out.push(i * step);
  return out;
}

// Waterfall shows the spans of a trace, and details of the selected one in
// detail. With onseek a moment can be chosen on the axis, see head.
// kept shows what was kept of the request that a span handled, see KeepBox:
// the request itself, and its files. They open over the page.
const kept = k => {
  if (!k) return [];
  const open = (kind, id) => e => { e.stopPropagation(); openKept(kind, id); };
  return [
    h("button", { className: "kept", title: "The HTTP request and its answer", ariaLabel: "HTTP request", onclick: open("request", k.Request) }, "🌏"),
    k.Files?.length && h("button", {
      className: "kept", title: k.Files.map(f => f.Name || "(no name)").join(", "), ariaLabel: "Files",
      onclick: k.Files.length === 1 ? open("file", k.Files[0].ID) : open("request", k.Request),
    }, "📎" + (k.Files.length > 1 ? k.Files.length : "")),
  ];
};

export class Waterfall {
  constructor({ onshow, onseek } = {}) {
    Object.assign(this, { onshow, onseek });
    this.note = h("p", { className: "muted", hidden: true });
    this.tree = h("div", { className: "tree", role: "listbox", ariaLabel: "Spans", onkeydown: e => this.key(e) });
    this.detail = h("section", { className: "card detail", hidden: true });
    this.line = h("i", { className: "playhead", hidden: true });
    this.el = h("div", {}, this.note, h("div", { className: "scroll" }, this.tree));
  }

  // open shows another trace, or none. An early one has no spans yet.
  open(id, early) {
    if (id === this.id) return;
    this.close();
    Object.assign(this, { id, early, trace: null, selected: null, rows: ROWS });
    this.tree.replaceChildren();
    this.note.hidden = this.detail.hidden = true;
    if (!id) return;
    this.loader = new Loader(() => "traces/" + id, (v, err) => this.show(v, err));
    this.loader.load();
  }

  update(version) { this.loader?.update(version); }
  close() { this.loader?.close(); this.loader = null; }

  show(v, err) {
    if (err) {
      this.note.hidden = false;
      setText(this.note, this.trace ? "This trace is no longer kept by bacon serve." : this.early ? "The spans have not arrived yet. SDKs send them some seconds after the end of a request." : "Cannot show this trace: " + err.message);
      return;
    }
    // Spans do not change, but what was kept of their requests may come later.
    const kept = JSON.stringify(v.Tree.map(s => s.Kept || 0));
    if (this.trace && this.trace.Spans === v.Spans && this.kept === kept) return;
    this.kept = kept;
    this.trace = v;
    this.note.hidden = !v.Missing && !v.Untraced;
    setText(this.note, v.Untraced
      ? "The program sends no traces: bacon saw this request arrive, from whom, and when the answer went out. What the request caused further is not known; requests that it made appear on their own."
      : `Spans marked with “?” belong to others that have not arrived (${v.Missing}). Those may still be under way, or their program does not send here.`);
    this.draw();
    this.onshow?.(v);
  }

  // head marks a moment, in ms of the trace, or none for null.
  head(t) {
    this.line.hidden = t === null || !this.trace;
    if (!this.line.hidden) this.line.style.left = Math.min(1, t / (this.trace.Ms || 1)) * 100 + "%";
  }

  draw() {
    const v = this.trace, all = v.Ms || 1, focus = this.tree.contains(document.activeElement);
    const track = h("span", { className: "track" }, ticks(v.Ms).map(t => {
      const el = h("span", { className: "tick" }, span(t));
      el.style.left = t / all * 100 + "%";
      return el;
    }), this.line);
    const axis = h("div", { className: "span-row axis-row", ariaHidden: "true" }, h("span"), track);
    if (this.onseek) {
      const seek = e => { const b = track.getBoundingClientRect(); this.onseek((e.clientX - b.left) / b.width * all); };
      track.classList.add("seek");
      track.onpointerdown = e => { track.setPointerCapture(e.pointerId); seek(e); };
      track.onpointermove = e => { if (e.buttons) seek(e); };
    }
    this.tree.replaceChildren(axis, ...v.Tree.slice(0, this.rows).map((s, i) => {
      const from = s.At / all, size = s.Ms / all, did = use(s), value = h("span", { className: "value" }, span(s.Ms), did && h("span", { className: "use", title: "The whole container during this span" }, did));
      // The value stands where there is room for it.
      const room = did ? .4 : .15;
      if (from + size < 1 - room) value.style.left = `calc(${(from + size) * 100}% + 6px)`;
      else if (from > room) value.style.right = `calc(${(1 - from) * 100}% + 6px)`;
      else { value.style.right = "4px"; value.classList.add("inside"); }
      const label = h("span", { className: "span-name", title: `${s.Service}  ${s.Name}` },
        s.Orphan && h("span", { className: "muted", title: "The span it belongs to has not arrived" }, "? "),
        s.Error && h("span", { className: "state bad" }, "✕"), h("strong", {}, s.Service), " " + s.Name, ...kept(s.Kept));
      label.style.paddingLeft = Math.min(s.Depth, 20) * 14 + "px";
      const row = h("div", { className: "span-row", role: "option", tabIndex: -1, onclick: () => this.select(i) }, label,
        h("span", { className: "track" }, bar(from, size, s.Error ? "err" : ""), value));
      row.dataset.id = s.ID;
      return row;
    }));
    if (v.Tree.length > this.rows) {
      this.tree.append(h("p", {}, h("button", { onclick: () => { this.rows = Infinity; this.draw(); } }, `Show all ${v.Tree.length} spans`)));
    }
    const i = Math.max(0, v.Tree.findIndex(s => s.ID === this.selected));
    this.mark(i, focus);
    if (this.selected) this.describe(v.Tree[i]);
  }

  row(i) { return this.tree.querySelectorAll("[role=option]")[i]; }

  // mark makes row i the one that the Tab key reaches.
  mark(i, focus) {
    for (const r of this.tree.querySelectorAll("[tabindex='0']")) { r.tabIndex = -1; r.ariaSelected = "false"; }
    const r = this.row(i);
    if (!r) return;
    r.tabIndex = 0;
    r.ariaSelected = String(!!this.selected);
    if (focus) r.focus();
  }

  select(i) {
    const s = this.trace.Tree[i];
    if (!s || !this.row(i)) return;
    this.selected = s.ID;
    this.mark(i, true);
    this.describe(s);
  }

  key(e) {
    const rows = [...this.tree.querySelectorAll("[role=option]")], i = rows.indexOf(document.activeElement);
    const to = { ArrowDown: i + 1, ArrowUp: i - 1, Home: 0, End: rows.length - 1, Enter: i, " ": i }[e.key];
    if (i < 0 || to === undefined) return;
    e.preventDefault();
    this.select(Math.max(0, Math.min(rows.length - 1, to)));
  }

  describe(s) {
    const pairs = list => h("dl", {}, (list || []).flatMap(a => [h("dt", {}, a.K), h("dd", {}, h("code", {}, a.V))]));
    this.detail.hidden = false;
    this.detail.replaceChildren(h("div", {},
      h("div", { className: "title" }, h("h2", {}, s.Service, " ", s.Name), s.Container && h("a", { href: `#/c/${s.Container.slice(0, 12)}/logs` }, "Logs of " + s.ContainerName)),
      s.Error && h("p", {}, h("span", { className: "state bad" }, "✕"), " Error", s.Message && ": " + s.Message),
      h("dl", {}, [["Start", "+" + span(s.At)], ["Duration", span(s.Ms)], ["Kind", s.Kind || "internal"], ["Container", s.Container ? s.ContainerName : "– (outside)"], ["Library", s.Scope || "–"], ["Span ID", s.ID]]
        .flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v)])),
      s.Used && h("h3", {}, "The whole container meanwhile"),
      s.Used && h("dl", {}, [["CPU", `${span(s.Used.CPU)} (${percent(s.Used.CPU / (s.Ms || 1))} of one CPU)`],
        ["File I/O", `${span(s.Used.File)}, ${bytes(s.Used.Read)} read, ${bytes(s.Used.Written)} written`],
        ["Other requests", s.Used.Others ? `${s.Used.Others} ran at the same time and have a part in this` : "none with traces"]]
        .flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v)])),
      s.Attrs?.length > 0 && h("h3", {}, "Attributes"), s.Attrs?.length > 0 && pairs(s.Attrs),
      ...(s.Events || []).flatMap(e => [h("h3", {}, `${e.Name || "Event"} at +${span(e.At)}`), pairs(e.Attrs)]),
      s.Links?.length > 0 && h("h3", {}, "Linked to"),
      ...(s.Links || []).map(l => h("p", {}, h("a", { href: "#/traces/" + l.Trace }, l.Trace))),
      s.Cut && h("p", { className: "muted" }, "Parts of this span were left out because it is very large.")));
  }
}

export class Trace {
  constructor(id) {
    this.name = h("h1", {}, "Trace");
    this.sum = h("span", { className: "muted" });
    this.falls = new Waterfall({ onshow: v => this.show(v) });
    this.falls.el.className = "card";
    this.el = h("div", {}, h("div", { className: "title" }, h("a", { href: "#/traces" }, "← Traces"), this.name, this.sum, h("a", { href: "#/map/" + id }, "Show on the map")),
      this.falls.el, this.falls.detail);
    document.title = "Trace – bacon monitor";
    this.falls.open(id);
  }

  update(v) { this.falls.update(v.Traces + ":" + v.Files); } // what was kept of requests may come later
  close() { this.falls.close(); }

  show(v) {
    document.title = v.Name + " – bacon monitor";
    setText(this.name, v.Name || "(no name)");
    setText(this.sum, `${span(v.Ms)} · ${count(v.Spans, "span")} · ${count(v.Services.length, "service")}${v.Errors ? ` · ${v.Errors} with errors` : ""} · ${new Date(v.Start).toLocaleString()} · ${v.ID}`);
  }
}
