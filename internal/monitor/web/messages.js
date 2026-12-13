import { h, setText, bytes, clock, count, span } from "./util.js";
import { get, remove } from "./api.js";
import { Loader, bar, ticks } from "./traces.js";
import { json } from "./text.js";

// Like files, messages are kept while this is on in some page.
const key = "tct-messages";
export const listening = () => sessionStorage.getItem(key) === "1";

const way = t => `${t.From || "outside"} → ${t.To}`;
const title = t => t.Label || t.Method + " " + t.Path;
let query = ""; // stays when the page is left

// state says how a request goes or went.
function state(t) {
  if (t.Failed) return ["bad", "✕ " + t.Failed];
  if (t.Status >= 400) return ["bad", "✕ Status " + t.Status];
  if (!t.End) return ["busy", t.Answers ? "● Receiving" : "● Waiting"];
  if (t.End === "broken") return ["bad", "✕ Broken off"];
  return t.End === "left" ? ["", "Not followed to its end"] : ["", "Done"];
}

export class Messages {
  constructor() {
    this.keep = h("input", { type: "checkbox", checked: listening(), onchange: e => {
      sessionStorage.setItem(key, e.target.checked ? "1" : "");
      dispatchEvent(new Event("keeping"));
      this.explain();
    } });
    this.sum = h("span", { className: "muted" });
    this.clear = h("button", { className: "small", hidden: true, onclick: () => this.deleteAll() }, "Delete all");
    this.body = h("tbody");
    this.card = h("section", { className: "card scroll", hidden: true }, h("table", { className: "files" },
      h("thead", {}, h("tr", {}, ["Time", "Request", "Between", "State", "First answer", "Duration", "Messages", ""].map((t, i) => h("th", { scope: "col", className: i >= 4 && i <= 6 ? "num" : "" }, t)))), this.body));
    this.none = h("div", { className: "empty", hidden: true });
    this.el = h("div", {}, h("div", { className: "bar" }, h("label", {}, this.keep, " Keep messages of JSON-RPC and streams"),
      h("input", { type: "search", placeholder: "Method, path or service", ariaLabel: "Method, path or service", value: query, oninput: e => { query = e.target.value; this.loader.load(); } }),
      this.sum, this.clear), this.card, this.none);
    document.title = "Messages – tct monitor";
    this.loader = new Loader(() => "messages?" + new URLSearchParams({ q: query }), (v, err) => this.show(v, err));
  }

  update(v) { this.loader.update(v.Messages); }
  close() { this.loader.close(); }

  async deleteAll() {
    if (!confirm("Delete all messages that were kept? The containers do not notice.")) return;
    try { await remove("messages"); } catch (e) { setText(this.sum, "Cannot delete the messages: " + e.message); return; }
    this.loader.load();
  }

  show(v, err) {
    if (err) return setText(this.sum, "Cannot load the messages: " + err.message);
    this.total = v.Total;
    setText(this.sum, v.Total ? (v.Talks.length < v.Found ? `latest ${v.Talks.length} of ${v.Found}` : `${v.Found} of ${v.Total}`) + " requests" : "");
    this.clear.hidden = !v.Total;
    this.card.hidden = !v.Talks.length;
    this.none.hidden = !!v.Talks.length;
    const focus = document.activeElement?.getAttribute("href"); // the rows are new
    this.body.replaceChildren(...v.Talks.map(t => {
      const [kind, text] = state(t);
      return h("tr", {},
        h("td", { className: "time", title: new Date(t.At).toLocaleString() }, clock(t.At, true)),
        h("td", { className: "request" }, h("a", { href: "#/messages/" + t.ID }, title(t)), t.Label && h("div", { className: "muted path" }, t.Method + " " + t.Path)),
        h("td", {}, way(t)),
        h("td", {}, h("div", { className: "outcome " + kind, title: text }, text)),
        h("td", { className: "num" }, t.Answers ? span(t.First) : "–"),
        h("td", { className: "num" }, t.End ? span(t.Ms) : "–"),
        h("td", { className: "num" }, t.Answers),
        h("td", {}, t.Trace && h("a", { href: "#/traces/" + t.Trace }, "Trace")));
    }));
    if (focus?.startsWith("#/messages/")) this.body.querySelector(`a[href="${CSS.escape(focus)}"]`)?.focus();
    this.explain();
  }

  explain() {
    if (this.total) return this.none.replaceChildren(h("p", {}, "No request matches."));
    this.none.replaceChildren(h("h1", {}, listening() ? "No messages yet" : "Messages are not kept"),
      h("p", {}, listening() ? "Requests with JSON-RPC, and those that are answered with a stream of events or of JSON in lines, appear here from now on."
        : "Turn on “Keep messages” to see when each message of a stream arrives, like those of MCP servers and language models. They may have private data, so nothing is kept before."),
      h("p", {}, "The messages are in the memory of tct serve only, and are deleted with the log of their container from that time. Connections with TLS, HTTP/2 and WebSocket are not read."));
  }
}

// at formats a time since the request, always exact enough to compare.
const at = ms => ms < 1000 ? ms.toFixed(1) + " ms" : (ms / 1000).toFixed(3) + " s";

const parse = s => { try { return JSON.parse(s); } catch { return undefined; } };
const line = s => s.replace(/\s+/g, " ").slice(0, 300);

// piece returns the text that a message of a language model adds, or undefined
// for other messages: of the APIs of OpenAI, Anthropic and Ollama.
export function piece(v) {
  const c = v?.choices?.[0], found = [c?.delta?.content, c?.delta?.reasoning_content, c?.text, v?.delta?.text, v?.delta?.thinking, v?.delta?.partial_json,
    /\.delta$/.test(v?.type) ? v.delta : undefined, v?.message?.content, v?.response].find(x => typeof x === "string");
  return found;
}

// describe says in short what a message is: [name, text, whether it is an error].
export function describe(e) {
  const v = parse(e.Data);
  if (Array.isArray(v) && v.some(x => x?.jsonrpc)) {
    const l = v.map(x => describe({ Data: JSON.stringify(x) }));
    return [l.map(x => x[0]).join(", "), line(e.Data), l.some(x => x[2])];
  }
  if (v?.jsonrpc) {
    const id = v.id === undefined || v.id === null ? "" : ` #${v.id}`;
    if (v.method) {
      const p = v.params || {};
      return [v.method + (typeof p.name === "string" ? " " + p.name : "") + id, line(p.message ?? JSON.stringify(p.arguments ?? v.params) ?? ""), false];
    }
    if (v.error) return ["error" + id, line(v.error.message || JSON.stringify(v.error)), true];
    const text = v.result?.content?.find?.(x => x.type === "text")?.text;
    return ["result" + id, line(text ?? JSON.stringify(v.result) ?? ""), !!v.result?.isError];
  }
  return [e.Event || (e.Out ? "" : "request"), line(e.Data), !!v?.error];
}

const MAX = 500; // rows at first

// Conversation shows the messages of a request on a line of time, and in order
// with the pauses between them.
export class Conversation {
  constructor(id) {
    Object.assign(this, { id, entries: [], open: new Set(), rows: MAX, step: null, abort: new AbortController() });
    this.name = h("h1", {}, "Messages");
    this.sum = h("span", { className: "muted" });
    this.links = h("span");
    this.note = h("p", { hidden: true });
    this.strip = h("div", { className: "strip" });
    this.join = h("select", { ariaLabel: "Join text", onchange: e => { this.step = +e.target.value; this.open.clear(); this.draw(); } },
      [[0, "Each message by itself"], [50, "Join text within 50 ms"], [200, "Join text within 200 ms"], [1000, "Join text within 1 s"]].map(([v, t]) => h("option", { value: v }, t)));
    this.body = h("tbody");
    this.more = h("p", { hidden: true }, h("button", { onclick: () => { this.rows = Infinity; this.draw(); } }, "Show all"));
    this.text = h("pre", { className: "source" });
    this.whole = h("details", { className: "card", hidden: true }, h("summary", {}, "The whole text"), this.text);
    this.el = h("div", {}, h("div", { className: "title" }, h("a", { href: "#/messages" }, "← Messages"), this.name, this.sum, this.links), this.note,
      h("section", { className: "card" }, this.strip), h("section", { className: "card scroll" }, h("div", { className: "bar" }, this.join),
        h("table", { className: "messages" }, h("thead", {}, h("tr", {}, ["Time", "Pause before", "", "Message", "Content"].map((t, i) => h("th", { scope: "col", className: i < 1 ? "num" : "" }, t)))), this.body), this.more), this.whole);
    document.title = "Messages – tct monitor";
    this.load();
  }

  update(v) {
    if (v.Messages === this.version) return;
    this.version = v.Messages;
    this.load();
  }

  close() { this.abort.abort(); }

  async load() {
    if (this.busy) { this.again = true; return; }
    if (this.talk?.End) return; // it does not change any more
    this.busy = true;
    try {
      const v = await get(`messages/${this.id}?from=${this.entries.length}`, this.abort.signal);
      this.entries.push(...v.Entries);
      this.talk = v;
      this.draw();
    } catch (e) {
      if (!this.abort.signal.aborted) { this.note.hidden = false; setText(this.note, e.message); }
    }
    this.busy = false;
    if (this.again && !this.abort.signal.aborted) { this.again = false; this.load(); }
  }

  // groups joins the messages that only add text, if they follow each other
  // within the step.
  groups() {
    const out = [];
    for (const [i, e] of this.entries.entries()) {
      if (!("text" in e)) e.text = e.Out ? piece(parse(e.Data)) : undefined;
      const text = e.text, last = out.at(-1);
      if (text !== undefined && last?.text !== undefined && this.step && e.At - last.from < this.step) {
        last.text += text;
        last.to = e.At;
        last.list.push(e);
      } else {
        out.push({ i, from: e.At, to: e.At, text, list: [e] });
      }
    }
    return out;
  }

  draw() {
    const t = this.talk, [kind, text] = state(t);
    document.title = title(t) + " – tct monitor";
    setText(this.name, title(t));
    setText(this.sum, `${t.Method} ${t.Path} · ${way(t)} · ${new Date(t.At).toLocaleString()}`);
    if (!this.links.firstChild) this.links.append(h("a", { href: `#/c/${t.Log.slice(0, 12)}/logs` }, "Logs of " + t.To));
    if (t.Trace && this.links.childNodes.length === 1) this.links.append(" ", h("a", { href: "#/traces/" + t.Trace }, "Trace"));
    if (this.step === null) { this.step = this.entries.length > 300 && t.End ? 200 : 0; this.join.value = this.step; }
    const out = this.entries.filter(e => e.Out);
    let pause = [0, 0];
    out.forEach((e, i) => { if (i && e.At - out[i - 1].At > pause[0]) pause = [e.At - out[i - 1].At, out[i - 1].At]; });
    this.note.hidden = false;
    this.note.replaceChildren(h("span", { className: "outcome " + kind }, text), [
      t.Status && `status ${t.Status}`, t.Answers && `first answer after ${span(t.First)}`, `${span(t.Ms)} ${t.End ? "in all" : "so far"}`, `${count(t.Answers, "message")} from ${t.To}`, bytes(t.Bytes),
      pause[0] > 0 && `longest pause ${span(pause[0])} at ${at(pause[1])}`, t.Dropped && `${count(t.Dropped, "message")} over the limits not kept`].filter(Boolean).map(s => " · " + s).join(""));

    // All messages as lines on the time axis.
    const all = t.Ms || 1, x = e => (e.At / all * 1000).toFixed(1);
    const path = (list, from, to, cls) => {
      const p = document.createElementNS("http://www.w3.org/2000/svg", "path");
      p.setAttribute("d", list.map(e => `M${x(e)} ${from}V${to}`).join(""));
      p.setAttribute("class", cls);
      return p;
    };
    const svg = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    svg.setAttribute("viewBox", "0 0 1000 40");
    svg.setAttribute("preserveAspectRatio", "none");
    svg.append(path(this.entries.filter(e => !e.Out), 0, 18, "s2"), path(out, 22, 40, "s1"));
    this.strip.replaceChildren(h("div", { className: "strip-ticks", ariaHidden: "true" }, ticks(t.Ms).map(v => {
      const el = h("span", { className: "tick" }, span(v));
      el.style.left = v / all * 100 + "%";
      return el;
    })), svg, h("div", { className: "legend" }, h("span", { className: "s2" }, h("i", { className: "key" }), h("span", {}, "to " + t.To)), h("span", { className: "s1" }, h("i", { className: "key" }), h("span", {}, "from " + t.To))));

    const groups = this.groups(), texts = groups.filter(g => g.text !== undefined), longest = Math.max(1, ...groups.map((g, i) => i ? g.from - groups[i - 1].to : 0));
    const focus = [...this.body.querySelectorAll("button")].indexOf(document.activeElement);
    this.body.replaceChildren(...groups.slice(0, this.rows).flatMap((g, i) => {
      const e = g.list[0], gap = i ? g.from - groups[i - 1].to : 0, joined = g.list.length > 1, [name, short, bad] = describe(e), open = this.open.has(g.i);
      const toggle = () => { open ? this.open.delete(g.i) : this.open.add(g.i); this.draw(); };
      const row = h("tr", {},
        h("td", { className: "num time" }, at(g.from)),
        h("td", {}, i > 0 && h("span", { className: "track" }, bar(0, gap / longest)), i > 0 && span(+gap.toFixed(3))),
        h("td", { title: e.Out ? "from " + t.To : "to " + t.To, className: e.Out ? "s1" : "s2" }, e.Out ? "←" : "→"),
        h("td", {}, h("button", { className: "link", ariaExpanded: String(open), onclick: toggle }, bad && h("span", { className: "state bad" }, "✕ "), joined ? `${g.list.length} messages` : name || "message"), e.ID && h("span", { className: "muted" }, " id " + e.ID)),
        h("td", { className: "content" + (g.text !== undefined ? " said" : "") }, g.text !== undefined ? g.text : short));
      return open ? [row, h("tr", {}, h("td", { colSpan: 5 }, g.list.map(x => h("pre", { className: "source" }, joined && h("span", { className: "muted" }, at(x.At) + "  "), parse(x.Data) === undefined ? x.Data : joined ? x.Data : json(x.Data), x.Cut > 0 && `\n… ${bytes(x.Cut)} more were not kept`))))] : [row];
    }));
    if (focus >= 0) this.body.querySelectorAll("button")[focus]?.focus();
    this.more.hidden = groups.length <= this.rows;
    setText(this.more.firstChild, `Show all ${groups.length} rows`);
    this.whole.hidden = texts.length < 2;
    setText(this.text, texts.map(g => g.text).join(""));
  }
}
